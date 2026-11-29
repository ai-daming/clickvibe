"""Durable in-flight steering notes (#190).

Two kinds of notes can be appended to a task:

- ``steering`` (soft): an append-only durable row that the next Wave/hotfix
  can read, claim and mark applied. It never touches the task revision or the
  current run, and it is validated against the active runner inside the same
  ``BEGIN IMMEDIATE`` transaction that writes the row — no stale checks.
- ``scope_change``: allowed while a runner is active, or while the task is
  still queued / review-approved (legacy ``waiting``). Winning scope changes
  are applied in one transaction: the note is inserted, the authoritative
  revision is bumped, obsolete contract/readiness is cleared (Spec re-runs),
  retry timing is reset and superseded queued jobs are invalidated through the
  existing job state primitives. A running/reconcile job keeps its slot and
  the old revision can no longer merge (``merge_if_current`` requires
  ``jobs.revision == tasks.revision``).

Refused scope: when ``jobs.merge_in_progress=1`` or a durable
``issue_watches.merged=1`` is present, the request is an explicit 409 and is
NOT recorded or applied later — there is no deferred mechanism.
"""
from datetime import datetime, timezone


class SteeringError(Exception):
    """Local, dependency-free refusal signal (status, code, message).

    Deliberately does NOT import pipeline.api.* so that
    ``from pipeline.steering import SteeringStore`` works standalone (#197)
    without pulling the HTTP service package (import cycle).
    """

    def __init__(self, status, code, message):
        super().__init__(message)
        self.status = status
        self.code = code
        self.message = message


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


SCOPE_ELIGIBLE_STATES = ('running', 'queued', 'waiting')


class SteeringStore:
    def __init__(self, store):
        self.store = store
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS steering_notes (
                id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, kind TEXT NOT NULL,
                sender TEXT NOT NULL, text TEXT NOT NULL,
                state TEXT NOT NULL DEFAULT 'pending', applied_wave INTEGER,
                created_at TEXT NOT NULL)''')

    def append(self, task_id, kind, sender, text):
        """Validate and persist inside one write transaction.

        Raises ActionError 409 (conflict/invalid_state) for refused requests;
        nothing is written in that case.
        """
        if kind not in ('steering', 'scope_change'):
            raise SteeringError(400, 'bad_request', "kind must be 'steering' or 'scope_change'")
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                task = db.execute('SELECT * FROM tasks WHERE id=?', (task_id,)).fetchone()
                if not task:
                    db.execute('ROLLBACK')
                    raise SteeringError(404, 'not_found', 'unknown task')
                job = db.execute("SELECT * FROM jobs WHERE task_id=? "
                                 "AND state IN ('running','reconcile') "
                                 'ORDER BY id DESC LIMIT 1', (task_id,)).fetchone()
                claim = db.execute("SELECT 1 FROM spec_claims WHERE task_id=? AND state='running'",
                                   (task_id,)).fetchone()
                merging = bool(job and job['merge_in_progress'])
                if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' "
                              "AND name='issue_watches'").fetchone():
                    if db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND merged=1',
                                  (task_id,)).fetchone():
                        merging = True
                if kind == 'steering':
                    active_runner = bool(claim) or bool(job and job['state'] == 'running')
                    if not active_runner:
                        db.execute('ROLLBACK')
                        raise SteeringError(409, 'invalid_state',
                                            'task has no active runner; steering applies to running work')
                else:
                    if merging:
                        # Explicit refusal; never stored, never applied later.
                        db.execute('ROLLBACK')
                        raise SteeringError(409, 'conflict',
                                            'merge is in progress for the current revision; '
                                            'scope change refused')
                    eligible = task['state'] in SCOPE_ELIGIBLE_STATES or bool(claim)
                    if not eligible:
                        db.execute('ROLLBACK')
                        raise SteeringError(409, 'invalid_state',
                                            f"task state {task['state']} does not accept a scope change")
                    # Winning scope change: authoritative contract revision move.
                    db.execute('''UPDATE tasks SET revision=revision+1, state='spec',
                                  contract=NULL, analyzed_revision=0,
                                  retry_after=0, retry_error=NULL WHERE id=?''', (task_id,))
                    db.execute("UPDATE jobs SET state='superseded' WHERE task_id=? AND state='queued'",
                               (task_id,))
                db.execute('''INSERT INTO steering_notes(task_id,kind,sender,text,state,created_at)
                              VALUES(?,?,?,?, 'pending',?)''',
                           (task_id, kind, sender, text, utc_now()))
                db.execute('COMMIT')
            except Exception:
                try:
                    db.execute('ROLLBACK')
                except Exception:
                    pass
                raise

    def pending(self, task_id, kind=None, db=None):
        """Notes the next Wave/hotfix may read and claim (oldest first).
        ``db`` (optional): an existing connection/transaction to run in so a
        caller can compose this with its own writes atomically."""
        query = "SELECT * FROM steering_notes WHERE task_id=? AND state='pending'"
        params = [task_id]
        if kind:
            query += ' AND kind=?'
            params.append(kind)
        query += ' ORDER BY id'
        if db is not None:
            return [dict(row) for row in db.execute(query, params)]
        with self.store.connection() as conn:
            return [dict(row) for row in conn.execute(query, params)]

    def claim(self, note_id, db=None):
        """Wave/hotfix runner claims a pending note for injection."""
        statement = ("UPDATE steering_notes SET state='in_wave' "
                     'WHERE id=? AND state=\'pending\'')
        if db is not None:
            return db.execute(statement, (note_id,)).rowcount == 1
        with self.store.connection() as conn:
            return conn.execute(statement, (note_id,)).rowcount == 1

    def mark_applied(self, note_id, wave, db=None, task_id=None):
        """Runner confirms the note was injected into the executed wave.
        ``task_id`` (optional) scopes the update so a note is never applied
        on behalf of the wrong job; ``db`` composes into the caller's txn."""
        if type(wave) is not int or wave < 0:
            raise ValueError('invalid wave')
        statement = ("UPDATE steering_notes SET state='applied',applied_wave=? "
                     'WHERE id=? AND state=\'in_wave\'')
        params = [wave, note_id]
        if task_id is not None:
            statement += ' AND task_id=?'
            params.append(task_id)
        if db is not None:
            return db.execute(statement, params).rowcount == 1
        with self.store.connection() as conn:
            return conn.execute(statement, params).rowcount == 1

    def notes(self, task_id):
        with self.store.connection() as db:
            return [dict(row) for row in db.execute(
                'SELECT * FROM steering_notes WHERE task_id=? ORDER BY id', (task_id,))]
