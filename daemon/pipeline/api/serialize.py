"""Map SQLite-backed task/job/spec/discovery rows to the contract schemas.

Statuses are translated truthfully from the legacy store states into the
contract ``TaskStatus`` enum (creating→queued, closed→cancelled, waiting→
blocked with a human_decision wait). Public task revisions and update times
come from the durable observations table (see observations.py) so every
status/progress change is visible even when the legacy Spec revision does not
bump. Paths, log files and internal identifiers are never exposed. PR
projection and the #198 review history carry sanitized evidence only and are
included exclusively in the real task detail (reports=True); list/SSE
snapshots keep the compact shape plus the observation review stamp.
"""
import base64
import json
from pipeline.api.events import utc_now
from pipeline.api.observations import TaskObservations, task_signature
from pipeline.api.reviews import TaskReviews

API_VERSION = '0.2.0'

ATTENTION_STATUSES = ('awaiting_reply', 'blocked', 'reconcile', 'unknown')


def local_id(task_id):
    return f't-{task_id}'


def global_id(node_id, task_id):
    return f'{node_id}:{local_id(task_id)}'


def parse_issue(ref):
    """'owner/repo#123' -> dict or None."""
    if not ref or '#' not in ref:
        return None
    repo, _, number = ref.rpartition('#')
    if '/' not in repo or not number.isdigit():
        return None
    owner, _, name = repo.partition('/')
    url = f'https://github.com/{repo}/issues/{number}'
    return {'owner': owner, 'repo': name, 'number': int(number), 'url': url}


def parse_task_gid(node_id, raw):
    """'node:t-42' (percent-decoded) -> task id int, or None when foreign/malformed."""
    prefix = f'{node_id}:t-'
    if not raw.startswith(prefix):
        return None
    number = raw[len(prefix):]
    return int(number) if number.isdigit() else None


def page_cursor(offset):
    return base64.urlsafe_b64encode(json.dumps({'o': offset}).encode()).decode()


def parse_page_cursor(cursor):
    if not cursor:
        return 0
    try:
        data = json.loads(base64.urlsafe_b64decode(cursor.encode()))
        offset = data['o']
        if type(offset) is not int or offset < 0:
            raise ValueError
        return offset
    except Exception:
        raise ValueError('invalid page cursor')


def ts_from_epoch(epoch):
    if not epoch:
        return None
    from datetime import datetime, timezone
    return datetime.fromtimestamp(epoch, timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


STATUS_FOR_STATE = {'creating': 'queued', 'closed': 'cancelled', 'waiting': 'blocked'}


class TaskView:
    """Read-only projection of tasks/jobs/spec_claims/observations onto the contract."""

    def __init__(self, store, node_id, capacity, dsh=None):
        self.store = store
        self.node_id = node_id
        self.capacity = capacity
        self.dsh = dsh
        self.observations = TaskObservations(store)
        self.reviews = TaskReviews(store)

    # -- snapshot ----------------------------------------------------------

    def snapshot(self, repo=None, status=None, page_cursor_value=None, limit=50,
                 intake_id=None):
        """Task list + intakes + snapshot/stream cursors, read in one explicit
        transaction (Store connections are autocommit).

        ``intake_id`` is a narrow exact lookup for ownership authorization: it
        restricts ``intakes[]`` to that one record (including frozen/final
        states) under the same canonical repo filter; tasks, attention and the
        default collecting-only snapshot stay unchanged. Other repositories
        are never leaked."""
        offset = parse_page_cursor(page_cursor_value)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                filters, params = ['1=1'], []
                if repo:
                    filters.append('lower(coalesce(repository, substr(issue,1,instr(issue,"#")-1)))=lower(?)')
                    params.append(repo)
                rows = db.execute(f'SELECT * FROM tasks WHERE {" AND ".join(filters)} ORDER BY id',
                                  params).fetchall()
                stream_hi = db.execute('SELECT max(id) AS hi FROM api_events').fetchone()['hi'] or 0
                entries = []
                for row in rows:
                    entry = self._project(db, dict(row))
                    if entry is None:
                        continue
                    entries.append(entry)
                if status:
                    entries = [entry for entry in entries if entry['status'] == status]
                total = len(entries)
                page = entries[offset:offset + limit]
                has_more = offset + limit < total
                intakes = self._intake_summaries(db, repo, intake_id=intake_id)
                snapshot_revision = self.observations.next_snapshot_revision(db)
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
        return {
            'tasks': page,
            'intakes': intakes,
            'attention': self._attention_summary(page),
            'next_cursor': page_cursor(offset + limit) if has_more else None,
            'snapshot_revision': snapshot_revision,
            'stream_cursor': str(stream_hi),
        }

    def detail(self, ident, full=True, *, reports=True):
        """Full contract Task for HTTP task_get. ``full=False`` (tree views,
        #199) omits heavy fields; ``reports`` includes the sanitized
        structured report and archive Markdown — used only by the real task
        detail route; SSE event snapshots project without it so the durable
        event log never carries the heavy full report."""
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                row = db.execute('SELECT * FROM tasks WHERE id=?', (ident,)).fetchone()
                if not row:
                    db.execute('ROLLBACK')
                    return None
                entry = self._project(db, dict(row), full=full, reports=full and reports)
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
        return entry

    # -- projection ----------------------------------------------------------

    def _project(self, db, row, full=False, reports=False):
        ident = row['id']
        claim = db.execute("SELECT * FROM spec_claims WHERE task_id=? AND state IN ('running','reconcile')",
                           (ident,)).fetchone()
        job = db.execute("SELECT * FROM jobs WHERE task_id=? AND state IN ('queued','running','reconcile') ORDER BY id",
                         (ident,)).fetchone()
        question = None
        if row['state'] == 'spec' and db.execute(
                "SELECT 1 FROM sqlite_master WHERE type='table' AND name='dsh_spec_outcomes'").fetchone():
            question = db.execute('''
                SELECT * FROM dsh_spec_outcomes WHERE task_id=? AND kind='question'
                  AND revision=? ORDER BY id DESC LIMIT 1''', (ident, row['revision'])).fetchone()
        progress = db.execute('SELECT id,phase,finished FROM progress_runs WHERE task_id=? ORDER BY rowid',
                              (ident,)).fetchall()
        candidate = None
        if row['state'] == 'waiting':
            cand = db.execute('SELECT * FROM manual_candidates WHERE task_id=?', (ident,)).fetchone()
            if cand:
                candidate = dict(cand)
        claim_d = dict(claim) if claim else None
        job_d = dict(job) if job else None
        question_d = dict(question) if question else None
        settled_parent = None
        promotion_pending = False
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='dsh_promotions'").fetchone():
            promo = db.execute('SELECT phase,parent FROM dsh_promotions WHERE task_id=? '
                               'ORDER BY updated_at DESC LIMIT 1', (ident,)).fetchone()
            if promo:
                promotion_pending = promo['phase'] != 'done'
                if promo['phase'] == 'done' and promo['parent']:
                    settled_parent = parse_issue(promo['parent'])
        # #199：批次发布后保留已验证的原生父链（本地批次元数据）。
        if settled_parent is None and row['issue'] and db.execute(
                "SELECT 1 FROM sqlite_master WHERE type='table' AND name='sub_issue_batches'").fetchone():
            batch_parent = db.execute('''SELECT b.parent FROM sub_issue_items i
                JOIN sub_issue_batches b ON b.id=i.batch_id
                WHERE lower(i.issue)=lower(?) AND i.phase='published' LIMIT 1''',
                (row['issue'],)).fetchone()
            if batch_parent:
                settled_parent = parse_issue(batch_parent['parent'])
        # #199：durable dependency gate —— 活动門使本已 eligible 的 spec/queued
        # 任务投影为 waiting_dependency（不改动任务自身状态）。
        gate = None
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='dependency_gates'").fetchone():
            gate = db.execute('SELECT deps,error,woken FROM dependency_gates WHERE task_id=?',
                              (ident,)).fetchone()
        revision, observed_at = self.observations.observe(
            db, ident, task_signature(row, claim_d, job_d, question_d,
                                      [dict(item) for item in progress],
                                      session=row.get('dsh_session_id'),
                                      parent=settled_parent,
                                      candidate=candidate,
                                      gate=dict(gate) if gate is not None else None,
                                      review=self.reviews.stamp(db, ident)))
        fallback = parse_issue(row['issue'])
        repo = row['repository'] or (f"{fallback['owner']}/{fallback['repo']}" if fallback else None)
        if not repo:
            # Repository undecided: never invent ownership.
            return None
        status = self._status(row, question_d, claim_d, job_d)
        if row['state'] == 'creating' and promotion_pending:
            # WIP pending promotion: projected reconcile, never claimed ready.
            status = 'reconcile'
        elif candidate and candidate['state'] == 'ready_to_merge':
            # Manual policy (#191): same reviewed PR/head/base with verified
            # required CI. Legacy 'waiting'/'blocked' behavior is unchanged
            # for candidates that are not ready.
            status = 'ready_to_merge'
        if gate is not None and not gate['woken'] and status in ('spec', 'queued') \
                and not claim_d and not job_d:
            status = 'waiting_dependency'
        task = {
            'node_id': self.node_id,
            'local_id': local_id(ident),
            'global_task_id': global_id(self.node_id, ident),
            'repo': repo,
            'channel': row['channel'],
            'status': status,
            'attention': status in ATTENTION_STATUSES or status == 'ready_to_merge',
            'available_actions': self._actions(row, status, claim_d, job_d),
            'revision': revision,
            'updated_at': observed_at,
        }
        if status == 'ready_to_merge' and candidate:
            # Exact contract wait reason; full PR evidence from the reviewed
            # candidate (never a partial object).
            task['wait'] = {'reason': 'human_decision', 'since': candidate['updated_at']}
            task['pr'] = {'number': int(candidate['pr']),
                          'url': f'https://github.com/{repo}/pull/{int(candidate["pr"])}',
                          'head_sha': candidate['head'],
                          'merged': False}
        issue = parse_issue(row['issue'])
        if issue:
            task['issue'] = issue
        if row.get('dsh_session_id'):
            task['dsh_session_id'] = row['dsh_session_id']
        if settled_parent:
            task['parent_issue'] = settled_parent
        if status in ('spec', 'awaiting_reply'):
            task['spec'] = {'revision': row['revision']}
        if row['request_text']:
            task['request_summary'] = row['request_text'][:300]
        if claim_d and claim_d['state'] == 'running':
            task['phase'] = 'orchestrator'
        elif job_d and job_d['state'] == 'running':
            task['phase'] = 'worker'
        if status == 'awaiting_reply':
            task['question'] = {'question_id': str(question_d['id']), 'question': question_d['text']}
            task['wait'] = {'reason': 'spec_question', 'since': question_d['created_at']}
        elif status == 'blocked':
            task['wait'] = {'reason': 'human_decision', 'since': observed_at}
            task['block_reason'] = row.get('retry_error') or 'execution blocked; awaiting human decision'
        elif status == 'reconcile':
            task['wait'] = {'reason': 'reconcile', 'since': observed_at}
            task['block_reason'] = row.get('retry_error')
        elif status == 'unknown':
            task['wait'] = {'reason': 'reconcile', 'since': observed_at}
        elif status == 'waiting_dependency':
            task['wait'] = {'reason': 'dependency', 'since': observed_at}
            if gate is not None:
                refs = []
                for number in json.loads(gate['deps'] or '[]'):
                    dep_row = db.execute('SELECT id FROM tasks WHERE lower(issue)=lower(?) '
                                         'ORDER BY id LIMIT 1',
                                         (f'{repo}#{number}',)).fetchone()
                    if dep_row is not None:
                        refs.append(global_id(self.node_id, dep_row['id']))
                if refs:
                    task['dependency'] = {'depends_on': refs}
                if gate['error']:
                    task['dependency_error'] = gate['error']
        if full:
            if reports:
                # #198: full review history + PR metadata only in the real
                # task detail; the frequent SSE/list path (reports=False)
                # carries only the observation stamp set above, never the
                # unbounded history payload. A new review row still changes
                # the public stamp, so SSE keeps prompting detail refetch.
                current_pr = self.reviews.current_pr(db, row, candidate)
                history = self.reviews.history(db, ident, reports=True,
                                               current_pr=current_pr,
                                               revision=row['revision'])
                if history:
                    # Task-level review history: Wave scope before any PR; the
                    # final PR history stays queryable and marked historical.
                    task['review'] = {'history': history}
                if current_pr is not None:
                    # Recreate PR details from the exact validated current
                    # number/head and the canonical repo URL; ``merged`` is
                    # only true from the authoritative merged task state (the
                    # exact #191 candidate stays authoritative over historical
                    # records; history never grants an action and gate logic
                    # is untouched).
                    if task.get('pr') is None and current_pr.get('head'):
                        task['pr'] = {'number': current_pr['number'],
                                      'url': f'https://github.com/{repo}/pull/{current_pr["number"]}',
                                      'head_sha': current_pr['head'],
                                      'merged': row['state'] == 'merged'}
                    review_meta = self.reviews.pr_review(db, ident, current_pr,
                                                         row['revision'])
                    if review_meta and task.get('pr') is not None:
                        task['pr']['review'] = review_meta
            task['timeline'] = self._timeline(db, ident, observed_at)
            wave = self._wave_detail(db, ident, job_d)
            if wave:
                task['wave_progress'] = wave
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='discoveries'").fetchone():
                discovery = db.execute('SELECT state,error FROM discoveries WHERE task_id=? LIMIT 1',
                                       (ident,)).fetchone()
                if discovery and (discovery['state'] == 'unknown'
                                  or (discovery['state'] in ('task', 'root_sent')
                                      and discovery['error'] == 'DeliveryError')):
                    task['available_actions'].append('retry_discovery')
        return task

    def _wave_detail(self, db, ident, job_d):
        """Optional WaveProgressData from the latest durable wave progress row
        of the task's latest wave run (wave_runs via job_id, indexed
        wave_progress via run_id/id). Legacy/no-Wave databases project nothing;
        only ACTUALLY reported values are returned — no local paths and no
        private session data (absolute file paths are omitted)."""
        if not db.execute("SELECT 1 FROM sqlite_master WHERE type='table' "
                          "AND name='wave_runs'").fetchone():
            return None
        job_id = job_d['id'] if job_d else None
        run = None
        if job_id is not None:
            run = db.execute('SELECT id FROM wave_runs WHERE job_id=? '
                             'ORDER BY id DESC LIMIT 1', (job_id,)).fetchone()
        if run is None:
            run = db.execute('SELECT id FROM wave_runs WHERE job_id IN '
                             '(SELECT id FROM jobs WHERE task_id=?) '
                             'ORDER BY id DESC LIMIT 1', (ident,)).fetchone()
        if run is None or not db.execute("SELECT 1 FROM sqlite_master WHERE "
                                         "type='table' AND name='wave_progress'").fetchone():
            return None
        # The newest row may be a bare text_done marker with no fields; the
        # contract WaveProgressData needs actual evidence, so take the newest
        # row that carries any (within a small recent window; a marker row is
        # never fabricated into usage).
        rows = db.execute('SELECT wave,turn,file,bash,tokens FROM wave_progress '
                          'WHERE run_id=? ORDER BY id DESC LIMIT 8',
                          (run['id'],)).fetchall()
        row = next((item for item in rows
                    if item['turn'] is not None or item['file'] or item['bash']
                    or item['tokens']), None)
        if row is None:
            return None
        wave = {'wave': int(row['wave'])}
        if row['turn'] is not None:
            wave['turn'] = int(row['turn'])
        for key in ('file', 'bash'):
            value = row[key]
            if isinstance(value, str) and value and not value.startswith('/'):
                wave[key] = value
        if row['tokens']:
            try:
                tokens = json.loads(row['tokens'])
            except ValueError:
                tokens = None
            if isinstance(tokens, dict):
                wave['tokens'] = tokens
        return wave

    def _timeline(self, db, ident, observed_at):
        """DSH outcomes plus real progress_runs lifecycle (no paths, no waves)."""
        entries = []
        for item in db.execute('SELECT kind,text,created_at FROM dsh_spec_outcomes WHERE task_id=? ORDER BY id',
                               (ident,)):
            phase = 'orchestrator' if item['kind'] == 'question' else 'worker'
            entries.append({'phase': phase, 'event': item['kind'],
                            'ts': item['created_at'], 'detail': item['text'][:200]})
        for item in db.execute('SELECT id,phase,finished FROM progress_runs WHERE task_id=? ORDER BY rowid',
                               (ident,)):
            phase = 'orchestrator' if item['phase'] == 'Spec' else 'worker'
            entries.append({'phase': phase,
                            'event': 'progress_finished' if item['finished'] else 'progress_started',
                            'ts': observed_at, 'detail': item['phase']})
        return entries

    @staticmethod
    def _status(row, question, claim, job):
        state = row['state']
        if state == 'spec':
            if question:
                return 'awaiting_reply'
            if claim:
                return 'running'
            return 'spec'
        if state == 'creating':
            return 'queued'
        if state == 'closed':
            return 'cancelled'
        if state == 'waiting':
            return 'blocked'
        return STATUS_FOR_STATE.get(state, state)

    def _actions(self, row, status, claim, job):
        actions = []
        binding_ok = row['binding_state'] == 'bound' and (row['channel'] == 'dsh' or row['thread'])
        if status == 'awaiting_reply':
            actions.append('reply')
        if status == 'ready_to_merge':
            actions.append('approve_merge')
        if status in ('unknown', 'reconcile', 'blocked'):
            actions.append('resume')
            if job and job.get('state') == 'reconcile' and job.get('merge_in_progress'):
                actions.append('resolve_unmerged')
        # cancel only while a pending, never-launched unit exists with a usable binding
        if status == 'queued' and binding_ok and (not job or (job['state'] == 'queued'
                and not job.get('pid') and not job.get('merge_in_progress'))):
            actions.append('cancel')
        if status in ('spec', 'awaiting_reply', 'waiting_dependency') and not claim and binding_ok:
            # waiting_dependency is only projected for never-started work
            # (no active claim/job), so cancel stays safe there.
            actions.append('cancel')
        if status == 'running':
            actions.append('steer')
        return actions

    ATTENTION_LEVELS = {'awaiting_reply': 'awaiting_reply', 'blocked': 'blocked',
                        'reconcile': 'reconcile', 'unknown': 'reconcile',
                        'ready_to_merge': 'ready_to_merge'}

    @classmethod
    def _attention_summary(cls, entries):
        summary = []
        for entry in entries:
            if not entry.get('attention'):
                continue
            level = cls.ATTENTION_LEVELS.get(entry['status'])
            if not level:
                continue
            summary.append({'task': entry['global_task_id'], 'level': level,
                            'reason': cls._attention_reason(entry),
                            'since': entry['updated_at']})
        return summary

    @staticmethod
    def _attention_reason(entry):
        if entry['status'] == 'awaiting_reply':
            return 'spec_question'
        if entry['status'] == 'blocked':
            return 'human_decision'
        if entry['status'] == 'ready_to_merge':
            return 'manual_approval'
        return 'reconcile'

    INTAKE_SUMMARY_STATUS = {
        'collecting': 'collecting', 'ready': 'collecting',
        'select_repository': 'collecting', 'promotion_unknown': 'collecting',
        'promoting': 'promoting', 'promoted': 'promoted',
        'manual_upload': 'promoted', 'cancelled': 'closed',
    }

    def _intake_summaries(self, db, repo, intake_id=None):
        """Contract IntakeSummary entries. Default: actually collecting intakes
        with a known repo. With an explicit ``intake_id``: an exact lookup of
        that single record with its real status (collecting / promoting /
        promoted / closed), same repo filter — used for ownership checks, so
        frozen and historical final records can be fetched explicitly without
        crowding the default list."""
        exists = db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='intakes'").fetchone()
        if not exists:
            return []
        columns = {item['name'] for item in db.execute('PRAGMA table_info(intakes)')}
        session = ',dsh_session_id' if 'dsh_session_id' in columns else ''
        created = (',coalesce(created_at,last_input) AS created_src' if 'created_at' in columns
                   else ',last_input AS created_src')
        if intake_id is None:
            filters, params = "state='collecting' AND repository IS NOT NULL", []
        else:
            filters, params = 'id=? AND repository IS NOT NULL', [intake_id]
        if repo:
            filters += ' AND lower(repository)=lower(?)'
            params.append(repo)
        rows = db.execute(f'SELECT id,channel,repository,state{created}{session} FROM intakes '
                          f'WHERE {filters} ORDER BY id LIMIT 200', params).fetchall()
        entries = []
        for row in rows:
            status = 'collecting' if intake_id is None \
                else self.INTAKE_SUMMARY_STATUS.get(row['state'])
            if status is None:
                continue  # unmapped internal state: never invent a contract one
            entry = {'id': str(row['id']), 'channel': row['channel'],
                     'repo': row['repository'], 'status': status,
                     'created_at': ts_from_epoch(row['created_src']) or utc_now(),
                     'message_count': db.execute('SELECT count(*) AS n FROM intake_messages '
                                                 'WHERE intake_id=?', (row['id'],)).fetchone()['n']}
            if 'dsh_session_id' in columns and row['dsh_session_id']:
                entry['dsh_session_id'] = row['dsh_session_id']
            entries.append(entry)
        return entries
