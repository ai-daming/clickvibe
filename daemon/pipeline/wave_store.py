"""Durable Wave run/subtask/progress state (#197).

Lives in the daemon SQLite database (same file as tasks/jobs) so crash
recovery and deterministic resume survive restarts:

- ``wave_runs``     — one orchestrator plan per (issue, delivery base head,
  contract fingerprint). Re-running with the same identity resumes; a moved
  base or changed contract marks the old run ``stale`` (evidence kept).
- ``wave_subtasks`` — per-chunk persisted state, stable ``--session-id``,
  chunk worktree path and base head, and the worker process identity
  (pid + process marker) so a resume can refuse a known-live worker instead
  of racing it.
- ``wave_applies``  — all-or-nothing wave assembly record: parent head, the
  tested proposal commit head and adoption flag, written BEFORE the parent
  worktree is fast-forwarded, so a crash between commit and bookkeeping is
  recoverable without duplicating work.
- ``wave_steering`` — which steering note IDs a Wave claimed, so a resume
  re-reads exactly the same notes and only those are marked applied.
- ``wave_sessions`` — persisted session metadata (cwd, backend, prompt/
  evidence paths) backing ``resume_subtask(session_id, ...)``.
- ``wave_progress`` — compact turn/file/bash/token evidence rows with a
  stable source id and ``published`` flag so the SSE sink can dedupe across
  restarts (no double emission, no unknown tokens).

Gate seam for #198: the executor consults ``PIPELINE_WAVE_GATE_CMD`` between
waves (see wave_exec); nothing here encodes review policy.
"""
import json
import sqlite3
from contextlib import closing
from datetime import datetime, timezone


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def contract_fingerprint(text):
    import hashlib
    return hashlib.sha256(text.encode('utf-8')).hexdigest()


class WaveStore:
    def __init__(self, db_path, busy_timeout_ms=2000):
        self.path = str(db_path)
        self.busy_timeout_ms = busy_timeout_ms
        with closing(self._connect()) as db:
            db.executescript('''
                CREATE TABLE IF NOT EXISTS wave_runs (
                    id INTEGER PRIMARY KEY, issue TEXT NOT NULL, job_id INTEGER,
                    base_head TEXT NOT NULL, contract_fp TEXT NOT NULL,
                    plan TEXT, state TEXT NOT NULL DEFAULT 'planned',
                    result TEXT, created_at TEXT NOT NULL,
                    updated_at TEXT NOT NULL);
                CREATE TABLE IF NOT EXISTS wave_subtasks (
                    id INTEGER PRIMARY KEY, run_id INTEGER NOT NULL,
                    wave INTEGER NOT NULL, chunk_id TEXT NOT NULL,
                    title TEXT NOT NULL, files TEXT NOT NULL,
                    thinking TEXT NOT NULL, barrier INTEGER NOT NULL DEFAULT 0,
                    session_id TEXT NOT NULL, worktree TEXT NOT NULL,
                    base_head TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending',
                    evidence_path TEXT, patch_path TEXT, error TEXT,
                    pid INTEGER, process_marker TEXT, max_lines INTEGER,
                    updated_at TEXT NOT NULL,
                    UNIQUE(run_id, chunk_id));
                CREATE TABLE IF NOT EXISTS wave_applies (
                    run_id INTEGER NOT NULL, wave INTEGER NOT NULL,
                    parent_head TEXT NOT NULL, proposal_head TEXT,
                    adopted INTEGER NOT NULL DEFAULT 0,
                    updated_at TEXT NOT NULL, PRIMARY KEY(run_id, wave));
                CREATE TABLE IF NOT EXISTS wave_steering (
                    run_id INTEGER NOT NULL, wave INTEGER NOT NULL,
                    note_id INTEGER NOT NULL, state TEXT NOT NULL DEFAULT 'claimed',
                    PRIMARY KEY(run_id, wave, note_id));
                CREATE TABLE IF NOT EXISTS wave_sessions (
                    session_id TEXT PRIMARY KEY, cwd TEXT NOT NULL, backend TEXT,
                    model TEXT, prompt_path TEXT, evidence_path TEXT,
                    session_dir TEXT, created_at TEXT NOT NULL, resumed_at TEXT);
                CREATE TABLE IF NOT EXISTS wave_progress (
                    id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER NOT NULL,
                    wave INTEGER NOT NULL, chunk_id TEXT NOT NULL, ts TEXT NOT NULL,
                    turn INTEGER, file TEXT, bash TEXT, tokens TEXT,
                    published INTEGER NOT NULL DEFAULT 0);
                CREATE TABLE IF NOT EXISTS wave_gates (
                    run_id INTEGER NOT NULL, wave INTEGER NOT NULL,
                    head TEXT NOT NULL, evidence TEXT, updated_at TEXT NOT NULL,
                    PRIMARY KEY(run_id, wave));
                CREATE TABLE IF NOT EXISTS wave_repairs (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    run_id INTEGER NOT NULL, wave INTEGER NOT NULL,
                    round INTEGER NOT NULL, expected_old_head TEXT NOT NULL,
                    proposed_head TEXT, state TEXT NOT NULL DEFAULT 'prepared',
                    created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
                CREATE INDEX IF NOT EXISTS idx_wave_runs_job ON wave_runs(job_id, id);
                CREATE INDEX IF NOT EXISTS idx_wave_progress_run ON wave_progress(run_id, id);
            ''')
            columns = lambda table: {row['name'] for row in
                                     db.execute(f'PRAGMA table_info({table})')}
            if 'max_lines' not in columns('wave_subtasks'):
                db.execute('ALTER TABLE wave_subtasks ADD COLUMN max_lines INTEGER')
            if 'model' not in columns('wave_sessions'):
                db.execute('ALTER TABLE wave_sessions ADD COLUMN model TEXT')
            if 'worktree_scope' not in columns('wave_runs'):
                db.execute('ALTER TABLE wave_runs ADD COLUMN worktree_scope TEXT')

    def _connect(self):
        db = sqlite3.connect(self.path, timeout=self.busy_timeout_ms / 1000,
                             isolation_level=None)
        db.row_factory = sqlite3.Row
        db.execute(f'PRAGMA busy_timeout={self.busy_timeout_ms}')
        return db

    # -- runs ---------------------------------------------------------------

    def _job_identity(self, db, job_id):
        """(task_id, revision) of this job from the shared jobs table, or
        None when there is no jobs table / no such row (direct fixtures)."""
        if not job_id:
            return None
        try:
            row = db.execute('SELECT task_id, revision FROM jobs WHERE id=?',
                             (job_id,)).fetchone()
        except sqlite3.OperationalError:
            return None
        return (row['task_id'], row['revision']) if row else None

    def open_run(self, issue, job_id, base_head, contract_fp, plan=None,
                 worktree_scope=None):
        """Resume the run with the exact same identity, else create one.
        Older unfinished runs for this issue are marked stale (evidence kept,
        never deleted) and never reused. When a real job exists, selection is
        narrowed to the same task+revision and the same resolved local
        worktree scope: a run of another task/revision on the same GitHub
        issue (even the same base) is never reused."""
        with closing(self._connect()) as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                identity = self._job_identity(db, job_id)
                tail_sql, tail_params = '', []
                if worktree_scope is not None:
                    tail_sql += ' AND (worktree_scope IS NULL OR worktree_scope=?)'
                    tail_params.append(worktree_scope)
                if identity:
                    tail_sql += (' AND job_id IN '
                                 '(SELECT id FROM jobs WHERE task_id=? AND revision=?)')
                    tail_params.extend(identity)
                db.execute("UPDATE wave_runs SET state='stale',updated_at=? "
                           "WHERE issue=? AND state NOT IN ('stale','applied') AND "
                           "(base_head!=? OR contract_fp!=?)" + tail_sql,
                           [utc_now(), issue, base_head, contract_fp] + tail_params)
                row = db.execute(
                    "SELECT * FROM wave_runs WHERE issue=? AND base_head=? AND "
                    'contract_fp=? AND state!=?' + tail_sql +
                    ' ORDER BY id DESC LIMIT 1',
                    [issue, base_head, contract_fp, 'stale'] + tail_params).fetchone()
                if row and row['state'] != 'applied':
                    if plan is not None:
                        db.execute('UPDATE wave_runs SET plan=?,job_id=?,state=?,'
                                   'worktree_scope=COALESCE(worktree_scope,?),'
                                   'updated_at=? WHERE id=?',
                                   (plan, job_id, 'running', worktree_scope,
                                    utc_now(), row['id']))
                    run_id = row['id']
                else:
                    cur = db.execute(
                        '''INSERT INTO wave_runs(issue,job_id,base_head,contract_fp,
                           plan,state,worktree_scope,created_at,updated_at)
                           VALUES(?,?,?,?,?,?,?,?,?)''',
                        (issue, job_id, base_head, contract_fp, plan, 'running',
                         worktree_scope, utc_now(), utc_now()))
                    run_id = cur.lastrowid
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
        return run_id

    def find_resumable(self, issue, contract_fp, job_id=None,
                       worktree_scope=None):
        """An unfinished run for this issue+contract whose delivery base is
        still the recorded one (callers verify the intermediate history).
        With a real job, only runs of the same task+revision and the same
        resolved worktree scope are candidates (older rows with NULL scope
        stay compatible); another task/revision's run is never reused."""
        query = ("SELECT * FROM wave_runs WHERE issue=? AND contract_fp=? AND "
                 "state IN ('planned','running','failed')")
        params = [issue, contract_fp]
        if worktree_scope is not None:
            query += ' AND (worktree_scope IS NULL OR worktree_scope=?)'
            params.append(worktree_scope)
        with closing(self._connect()) as db:
            identity = self._job_identity(db, job_id)
            if identity:
                query += (' AND job_id IN '
                          '(SELECT id FROM jobs WHERE task_id=? AND revision=?)')
                params.extend(identity)
            query += ' ORDER BY id DESC LIMIT 1'
            row = db.execute(query, params).fetchone()
        return dict(row) if row else None

    def run(self, run_id):
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM wave_runs WHERE id=?', (run_id,)).fetchone()
        return dict(row) if row else None

    def finish_run(self, run_id, state, result=None):
        with closing(self._connect()) as db:
            db.execute('UPDATE wave_runs SET state=?,result=?,updated_at=? WHERE id=?',
                       (state, json.dumps(result, ensure_ascii=False) if result else None,
                        utc_now(), run_id))

    # -- subtasks -----------------------------------------------------------

    def add_subtask(self, run_id, wave, chunk, session_id, worktree, base_head):
        files = json.dumps(chunk['files'], ensure_ascii=False)
        with closing(self._connect()) as db:
            db.execute('''INSERT OR IGNORE INTO wave_subtasks
                (run_id,wave,chunk_id,title,files,thinking,barrier,session_id,worktree,base_head,max_lines,state,updated_at)
                VALUES(?,?,?,?,?,?,?,?,?,?,?, 'pending',?)''',
                       (run_id, wave, chunk['id'], chunk['title'], files,
                        chunk['thinking'], 1 if chunk['barrier'] else 0,
                        session_id, worktree, base_head, chunk['max_lines'], utc_now()))

    def subtasks(self, run_id, wave=None, state=None):
        query = 'SELECT * FROM wave_subtasks WHERE run_id=?'
        params = [run_id]
        if wave is not None:
            query += ' AND wave=?'
            params.append(wave)
        if state:
            query += ' AND state=?'
            params.append(state)
        query += ' ORDER BY wave, id'
        with closing(self._connect()) as db:
            return [dict(row) for row in db.execute(query, params)]

    def set_subtask(self, subtask_id, state, error=None, evidence_path=None,
                    patch_path=None, pid=None, process_marker=None):
        with closing(self._connect()) as db:
            sets, params = ['state=?', 'updated_at=?'], [state, utc_now()]
            if error is not None:
                sets.append('error=?'); params.append(error)
            if evidence_path is not None:
                sets.append('evidence_path=?'); params.append(evidence_path)
            if patch_path is not None:
                sets.append('patch_path=?'); params.append(patch_path)
            if pid is not None:
                sets.append('pid=?'); params.append(pid)
            if process_marker is not None:
                sets.append('process_marker=?'); params.append(process_marker)
            params.append(subtask_id)
            db.execute(f'UPDATE wave_subtasks SET {", ".join(sets)} WHERE id=?', params)

    def pending_subtasks(self, run_id, wave):
        """Subtasks that still need a worker run (pending or failed). Done
        and applied work is reused verbatim on resume."""
        rows = self.subtasks(run_id, wave)
        return [row for row in rows if row['state'] in ('pending', 'failed')]

    # -- wave assembly ------------------------------------------------------

    def applies(self, run_id):
        """The ordered assembly journal; the only resume truth for adopted
        waves (parent->proposal chain)."""
        with closing(self._connect()) as db:
            return [dict(row) for row in db.execute(
                'SELECT * FROM wave_applies WHERE run_id=? ORDER BY wave', (run_id,))]

    def applied_run_for_job(self, issue, job_id):
        """A fully-applied run for this issue+job (publishing may still be in
        flight); callers distinguish that from a fully published delivery."""
        if not job_id:
            return None
        with closing(self._connect()) as db:
            row = db.execute(
                "SELECT * FROM wave_runs WHERE issue=? AND job_id=? AND "
                "state='applied' ORDER BY id DESC LIMIT 1",
                (issue, job_id)).fetchone()
        return dict(row) if row else None

    def applied_run_for_identity(self, issue, contract_fp, job_id,
                                 worktree_scope):
        """A fully-applied run for the same canonical issue, contract
        fingerprint, resolved local worktree scope AND the same actual
        task+revision as ``job_id`` (via the shared jobs table) — regardless
        of job id. This lets a replacement job (same task/revision, new job
        id after re-enqueue) see the publish-only result instead of starting
        another wave run. The resolved worktree scope must match exactly;
        NULL-scope legacy rows are not accepted for this cross-job case."""
        with closing(self._connect()) as db:
            identity = self._job_identity(db, job_id)
            if not identity:
                return None
            row = db.execute(
                'SELECT r.* FROM wave_runs r JOIN jobs j ON r.job_id=j.id '
                'WHERE r.issue=? AND r.contract_fp=? AND r.state=? '
                'AND j.task_id=? AND j.revision=? '
                'AND r.worktree_scope=? '
                'ORDER BY r.id DESC LIMIT 1',
                (issue, contract_fp, 'applied', identity[0], identity[1],
                 worktree_scope)).fetchone()
        return dict(row) if row else None

    def get_apply(self, run_id, wave):
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM wave_applies WHERE run_id=? AND wave=?',
                             (run_id, wave)).fetchone()
        return dict(row) if row else None

    def save_apply(self, run_id, wave, parent_head, proposal_head=None, adopted=None):
        with closing(self._connect()) as db:
            row = self.get_apply(run_id, wave)
            if row is None:
                db.execute('''INSERT INTO wave_applies
                    (run_id,wave,parent_head,proposal_head,adopted,updated_at)
                    VALUES(?,?,?,?,?,?)''',
                           (run_id, wave, parent_head, proposal_head,
                            1 if adopted else 0, utc_now()))
            else:
                sets, params = ['updated_at=?'], [utc_now()]
                if proposal_head is not None:
                    sets.append('proposal_head=?'); params.append(proposal_head)
                if adopted is not None:
                    sets.append('adopted=?'); params.append(1 if adopted else 0)
                params.extend([run_id, wave])
                db.execute(f'UPDATE wave_applies SET {", ".join(sets)} '
                           'WHERE run_id=? AND wave=?', params)

    # -- gate journal (#198 seam) -------------------------------------------

    def gate_passed(self, run_id, wave):
        """Durable gate approval for this exact run wave, or None. Adopted
        git changes never imply gate approval; resume must recheck a
        held/unrun gate against the same bound evidence."""
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM wave_gates WHERE run_id=? AND wave=?',
                             (run_id, wave)).fetchone()
        return dict(row) if row else None

    def save_gate(self, run_id, wave, head, evidence=None):
        with closing(self._connect()) as db:
            db.execute('''INSERT OR REPLACE INTO wave_gates
                (run_id,wave,head,evidence,updated_at) VALUES(?,?,?,?,?)''',
                       (run_id, wave, head,
                        json.dumps(evidence, ensure_ascii=False) if evidence else None,
                        utc_now()))

    # -- review repair journal (#198) -----------------------------------------

    def save_repair(self, run_id, wave, round, expected_old_head,
                    proposed_head=None):
        """Persist the pending review repair BEFORE the fast-forward so a
        crash recognizes the exact old->new head transition."""
        with closing(self._connect()) as db:
            cur = db.execute('''INSERT INTO wave_repairs
                (run_id,wave,round,expected_old_head,proposed_head,state,
                 created_at,updated_at) VALUES(?,?,?,?,?,'prepared',?,?)''',
                            (run_id, wave, round, expected_old_head,
                             proposed_head, utc_now(), utc_now()))
            return cur.lastrowid

    def set_repair(self, repair_id, proposed_head=None, state=None):
        with closing(self._connect()) as db:
            sets, params = ['updated_at=?'], [utc_now()]
            if proposed_head is not None:
                sets.append('proposed_head=?'); params.append(proposed_head)
            if state is not None:
                sets.append('state=?'); params.append(state)
            params.append(repair_id)
            db.execute(f'UPDATE wave_repairs SET {", ".join(sets)} WHERE id=?',
                       params)

    def pending_repair(self, run_id):
        """The latest prepared (not yet applied) review repair of the run."""
        with closing(self._connect()) as db:
            row = db.execute("SELECT * FROM wave_repairs WHERE run_id=? AND "
                             "state='prepared' ORDER BY id DESC LIMIT 1",
                             (run_id,)).fetchone()
        return dict(row) if row else None

    def mark_repair_applied(self, repair_id):
        with closing(self._connect()) as db:
            db.execute("UPDATE wave_repairs SET state='applied',updated_at=? "
                       'WHERE id=?', (utc_now(), repair_id))

    # -- steering -----------------------------------------------------------

    def claim_steering(self, run_id, wave, note_ids):
        """Persist exactly which note IDs this Wave claims; a resume re-reads
        these same IDs instead of claiming whatever is pending now. A
        boundary marker (note_id 0) is always written, even for an empty set,
        so mid-wave additions belong to the next wave (including retries)."""
        with closing(self._connect()) as db:
            db.execute("INSERT OR IGNORE INTO wave_steering"
                       "(run_id,wave,note_id,state) VALUES(?,?,0,'claimed')",
                       (run_id, wave))
            for note_id in note_ids:
                db.execute('''INSERT OR IGNORE INTO wave_steering
                    (run_id,wave,note_id,state) VALUES(?,?,?, 'claimed')''',
                           (run_id, wave, note_id))

    def has_steering_claim(self, run_id, wave):
        with closing(self._connect()) as db:
            return bool(db.execute('SELECT 1 FROM wave_steering WHERE run_id=? '
                                   'AND wave=? LIMIT 1',
                                   (run_id, wave)).fetchone())

    def steering_ids(self, run_id, wave):
        with closing(self._connect()) as db:
            return [row['note_id'] for row in db.execute(
                'SELECT note_id FROM wave_steering WHERE run_id=? AND wave=? '
                'ORDER BY note_id', (run_id, wave))]

    def mark_steering_applied(self, run_id, wave, note_ids):
        with closing(self._connect()) as db:
            for note_id in note_ids:
                db.execute('UPDATE wave_steering SET state=? WHERE run_id=? AND '
                           'wave=? AND note_id=?', ('applied', run_id, wave, note_id))

    # -- sessions -----------------------------------------------------------

    def save_session(self, session_id, cwd, backend=None, model=None,
                     prompt_path=None, evidence_path=None, session_dir=None,
                     resumed=False):
        with closing(self._connect()) as db:
            row = db.execute('SELECT 1 FROM wave_sessions WHERE session_id=?',
                             (session_id,)).fetchone()
            if row:
                if resumed:
                    db.execute('UPDATE wave_sessions SET resumed_at=? WHERE session_id=?',
                               (utc_now(), session_id))
                return
            db.execute('''INSERT INTO wave_sessions
                (session_id,cwd,backend,model,prompt_path,evidence_path,session_dir,created_at)
                VALUES(?,?,?,?,?,?,?,?)''',
                       (session_id, str(cwd), backend, model, prompt_path,
                        evidence_path, session_dir, utc_now()))

    def session(self, session_id):
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM wave_sessions WHERE session_id=?',
                             (session_id,)).fetchone()
        return dict(row) if row else None

    # -- progress -----------------------------------------------------------

    def record_progress(self, run_id, wave, chunk_id, turn=None, file=None,
                        bash=None, tokens=None):
        """Compact timeline row; the autoincrement id is the stable SSE
        source id (dedupe across restarts, no double emission)."""
        with closing(self._connect()) as db:
            cur = db.execute('''INSERT INTO wave_progress
                (run_id,wave,chunk_id,ts,turn,file,bash,tokens)
                VALUES(?,?,?,?,?,?,?,?)''',
                             (run_id, wave, chunk_id, utc_now(), turn, file, bash,
                              json.dumps(tokens, ensure_ascii=False) if tokens else None))
            return cur.lastrowid

    def mark_progress_published(self, progress_id):
        with closing(self._connect()) as db:
            db.execute('UPDATE wave_progress SET published=1 WHERE id=? AND published=0',
                       (progress_id,))

    def progress_unpublished(self, progress_id):
        with closing(self._connect()) as db:
            row = db.execute('SELECT published FROM wave_progress WHERE id=?',
                             (progress_id,)).fetchone()
        return bool(row and not row['published'])

    def unpublished_progress(self, job_id):
        """Raw progress rows not yet published as SSE, across this job's runs
        (stable autoincrement id = source id; replayed at run start)."""
        if not job_id:
            return []
        with closing(self._connect()) as db:
            return [dict(row) for row in db.execute(
                'SELECT p.* FROM wave_progress p JOIN wave_runs r ON r.id=p.run_id '
                'WHERE r.job_id=? AND p.published=0 ORDER BY p.id', (job_id,))]
