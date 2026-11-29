"""Promotion persistence and read-only reconciliation for #190 DSH intakes.

Cohesive sibling of ``pipeline.dsh_control``: the durable ``dsh_promotions``
attempt record (single-writer gate), phase claims, parent-link settlement,
admission, marker-based read-only reconciliation and the settled/reconcile
result projections. ``DshIntakeControl`` mixes this in, so its public API and
``pipeline.dsh_control`` imports are unchanged.
"""
import re
import sqlite3
import time
from datetime import datetime, timezone

from pipeline.api.actions import ActionError
from pipeline.api.serialize import global_id, parse_issue
from pipeline.parent_link import ParentLinkError
from pipeline.references import issue_reference
from pipeline.sub_issues import refresh_gate


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def migrate(store):
    """Additive migrations shared by the API service and tests."""
    with store.connection() as db:
        intake_columns = {row['name'] for row in db.execute('PRAGMA table_info(intakes)')}
        if intake_columns:
            if 'dsh_session_id' not in intake_columns:
                db.execute('ALTER TABLE intakes ADD COLUMN dsh_session_id TEXT')
            if 'created_at' not in intake_columns:
                db.execute('ALTER TABLE intakes ADD COLUMN created_at REAL')
        task_columns = {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}
        if task_columns and 'dsh_session_id' not in task_columns:
            db.execute('ALTER TABLE tasks ADD COLUMN dsh_session_id TEXT')
        db.execute('''CREATE TABLE IF NOT EXISTS dsh_promotions (
            intake_id INTEGER PRIMARY KEY, request_key TEXT NOT NULL, marker TEXT NOT NULL,
            payload_hash TEXT NOT NULL, title TEXT NOT NULL, parent TEXT,
            assignee_node TEXT, phase TEXT NOT NULL, issue TEXT, task_id INTEGER,
            parent_state TEXT, started_at TEXT NOT NULL, updated_at REAL NOT NULL)''')
        # Additive restore for rows already rewritten by the legacy startup
        # recovery on an older rollout: a DSH intake is only ever 'promoting'
        # through its durable attempt, so an unfinished attempt unambiguously
        # restores the frozen state ('promotion_unknown' is not a writable
        # DSH content state and must never reopen the intake).
        db.execute('''UPDATE intakes SET state='promoting'
                      WHERE channel='dsh' AND state='promotion_unknown'
                        AND EXISTS (SELECT 1 FROM dsh_promotions p
                                    WHERE p.intake_id=intakes.id AND p.phase<>'done')''')


class DshPromotionMixin:
    """Promotion internals; expects the DshIntakeControl host attributes
    (store, intakes, github, parent_link, watch, node_id) and helpers
    (_project_repo)."""

    def _attempt(self, ident):
        with self.store.connection() as db:
            row = db.execute('SELECT * FROM dsh_promotions WHERE intake_id=?', (ident,)).fetchone()
            return dict(row) if row else None

    def _attempt_by_task(self, task_id):
        with self.store.connection() as db:
            row = db.execute('SELECT * FROM dsh_promotions WHERE task_id=? ORDER BY updated_at DESC '
                             'LIMIT 1', (task_id,)).fetchone()
            return dict(row) if row else None

    def _begin_attempt(self, ident, request_key, marker, digest, title, parent,
                       assignee_node, task_id):
        """Atomic single-writer gate: the intake-scoped primary key decides.
        Returns True when this caller INSERTed the attempt (winner), False when
        an existing attempt with the same digest is already driving the flow."""
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                db.execute('''INSERT INTO dsh_promotions
                    (intake_id,request_key,marker,payload_hash,title,parent,assignee_node,
                     phase,task_id,started_at,updated_at)
                    VALUES(?,?,?,?,?,?,?,?,?,?,?)''',
                           (ident, request_key, marker, digest, title, parent,
                            assignee_node, 'creating_issue', task_id, utc_now(), time.time()))
                # Freeze the collecting intake in the same transaction as the
                # successful INSERT, so content cannot change mid-promotion.
                # Covers both fresh creation and explicit adoption paths.
                db.execute("UPDATE intakes SET state='promoting' WHERE id=? AND state IN "
                           "('collecting','ready','select_repository')", (ident,))
                db.execute('COMMIT')
                return True
            except sqlite3.IntegrityError:
                existing = db.execute('SELECT payload_hash FROM dsh_promotions WHERE intake_id=?',
                                      (ident,)).fetchone()
                db.execute('COMMIT')
                if existing is None:
                    raise
                if existing['payload_hash'] != digest:
                    raise ActionError(409, 'idempotency_key_conflict',
                                      'promote payload differs from the recorded attempt')
                return False

    def _set_phase(self, ident, phase=None, issue=None, task_id=None, parent_state=None):
        with self.store.connection() as db:
            assignments, params = [], []
            if phase is not None:
                assignments += ['phase=?']
                params.append(phase)
            assignments += ['updated_at=?']
            params.append(time.time())
            if issue is not None:
                assignments.append('issue=?')
                params.append(issue)
            if task_id is not None:
                assignments.append('task_id=?')
                params.append(task_id)
            if parent_state is not None:
                assignments.append('parent_state=?')
                params.append(parent_state)
            params.append(ident)
            # A late parent request must never regress a settled terminal row.
            db.execute(f'UPDATE dsh_promotions SET {",".join(assignments)} '
                       "WHERE intake_id=? AND phase<>'done'", params)

    def _claim_link_phase(self, ident, from_phase):
        """Atomically claim the single parent-association write slot."""
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute("UPDATE dsh_promotions SET phase='linking_parent',"
                             'parent_state=NULL,updated_at=? WHERE intake_id=? AND phase=?',
                             (time.time(), ident, from_phase))
            db.execute('COMMIT')
            return cur.rowcount == 1

    def _claim_issue_created(self, ident, issue, task_id):
        """State-based transition creating_issue -> issue_created; returns False
        when a racing caller already progressed (done/linking) — one request's
        issue readback can never regress another caller's state."""
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('''UPDATE dsh_promotions SET issue=?,phase=?,task_id=?,updated_at=?
                                WHERE intake_id=? AND phase='creating_issue' ''',
                             (issue, 'issue_created', task_id, time.time(), ident))
            if cur.rowcount == 1:
                db.execute('UPDATE intakes SET issue=? WHERE id=?', (issue, ident))
                # The creating placeholder carries the Issue identity as soon as
                # it is settled, so projection always sees the canonical issue.
                db.execute('UPDATE tasks SET issue=? WHERE id=? AND issue IS NULL', (issue, task_id))
            db.execute('COMMIT')
            return cur.rowcount == 1

    def _explicit_issue(self, row, title, project, repo):
        """Deliberate leading owner/repo#n, URL or #n reference in the session
        text — adopted via the existing issue_reference parser; incidental
        links elsewhere in the text are ignored (only a leading ref counts)."""
        cfg = {**(getattr(self.github, 'projects', {}) or {}).get(project, {}),
               'default_repository': repo}
        for text in (title, row['request_text']):
            if not text:
                continue
            lines = [line.strip() for line in text.splitlines() if line.strip()]
            if not lines:
                continue
            head = lines[0]
            if not (head.startswith('#') or head.startswith('http://github.com/')
                    or head.startswith('https://github.com/')
                    or re.match(r'^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#\d+', head)):
                continue
            try:
                ref = issue_reference(cfg, head)
            except ValueError as exc:
                raise ActionError(400, 'bad_request', f'issue reference requires clarification: {exc}')
            if ref:
                issue = f'{ref[0]}#{ref[1]}'
                try:
                    self.github.verify_issue(project, issue)
                except Exception:
                    raise ActionError(409, 'invalid_state', f'issue {issue} not found')
                return issue
        return None

    def _issue_body(self, row, title):
        lines = [title]
        if row['request_text']:
            lines.append(row['request_text'])
        with self.intakes.connect() as db:
            attachments = db.execute('SELECT sender,name,asset_url FROM intake_attachments '
                                     'WHERE intake_id=? ORDER BY rowid', (row['id'],)).fetchall()
        for item in attachments:
            if item['asset_url']:
                lines.append(f"附件（{item['sender']}）：[{item['name']}]({item['asset_url']})")
        for item in self.intakes.messages(row['id']):
            if item['message_id'] == row['request_message']:
                continue
            lines.append(f"{item['sender']}：{item['text']}")
        return '\n\n'.join(lines)

    def _bind_placeholder(self, ident, task_id, issue, repo, session):
        """Link the placeholder task to the settled Issue. Eligibility
        (state='spec' + binding_state='bound') is NOT enabled here — _admit
        applies it atomically with the final promotion commit."""
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            db.execute('UPDATE tasks SET dsh_session_id=?,repository=? WHERE id=?',
                       (session, repo, task_id))
            db.execute('UPDATE intakes SET task_id=? WHERE id=?', (task_id, ident))
            db.execute('COMMIT')
        return self.store.task(task_id)

    def _adopt_discovered(self, ident, row, issue, repo, session, existing):
        """Adopt an existing canonical DSH task for a deliberately referenced
        Issue. One canonical task: precisely remove this session's own
        never-bound, never-claimed placeholder (if any earlier request created
        one) inside the same transaction. Eligibility is untouched — the task
        stays at its current state until snapshot/parent settle governs it.
        Never overwrites another DSH session or a different settled parent."""
        if existing.get('dsh_session_id') and session \
                and existing['dsh_session_id'] != session:
            raise ActionError(409, 'conflict',
                              'issue task already belongs to another DSH session')
        settled = self._settled_parent(existing['id'])
        attempt = self._attempt(ident)
        if settled and attempt['parent'] and settled != attempt['parent']:
            raise ActionError(409, 'conflict',
                              'issue task already has a different settled parent')
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if attempt['task_id'] and attempt['task_id'] != existing['id']:
                placeholder = db.execute('SELECT * FROM tasks WHERE id=?',
                                         (attempt['task_id'],)).fetchone()
                if placeholder and placeholder['state'] == 'creating' \
                        and placeholder['binding_state'] == 'unbound' \
                        and not db.execute('SELECT 1 FROM spec_claims WHERE task_id=?',
                                           (placeholder['id'],)).fetchone() \
                        and not db.execute("SELECT 1 FROM jobs WHERE task_id=? AND "
                                           "state IN ('queued','running','reconcile')",
                                           (placeholder['id'],)).fetchone():
                    db.execute('DELETE FROM tasks WHERE id=?', (placeholder['id'],))
            # binding_state/repository keep their existing DB values here;
            # _admit sets binding_state='bound' only after a valid snapshot and
            # any parent verification, under the final admission transaction.
            if session:
                db.execute('UPDATE tasks SET dsh_session_id=coalesce(dsh_session_id,?) WHERE id=?',
                           (session, existing['id']))
            db.execute('UPDATE intakes SET task_id=? WHERE id=?', (existing['id'], ident))
            db.execute('COMMIT')
        self._set_phase(ident, task_id=existing['id'])
        return self.store.task(existing['id'])

    def _settled_parent(self, task_id):
        with self.store.connection() as db:
            row = db.execute("SELECT parent FROM dsh_promotions WHERE task_id=? AND parent IS NOT NULL "
                              "AND phase='done' ORDER BY updated_at DESC LIMIT 1",
                             (task_id,)).fetchone()
            return row['parent'] if row else None

    def _settle_link_and_admit(self, ident, attempt, project, repo, row,
                               allow_parent_write=True):
        """Parent link + admission, driven entirely by durable phase state.

        - phase issue_created / parent set and allow_parent_write: atomic claim
          then the first (only) intended association.
        - phase linking_parent, parent_state NULL or 'unknown': read-only
          verify for BOTH — NULL only means the write may be in flight or
          finished, never proof that no side effect happened.
        If the parent cannot be proven linked, stay 202 with the known child
        Issue/task context; admission is skipped.
        """
        session = row['dsh_session_id'] or f'dsh:{row["chat"]}'
        parent = attempt['parent']
        if parent:
            child = attempt['issue']
            if attempt['phase'] == 'issue_created':
                if not allow_parent_write:
                    return self._verify_parent_or_202(ident, attempt, project, child, parent)
                if not self._claim_link_phase(ident, 'issue_created'):
                    attempt = self._attempt(ident)
                    return 202, self._reconcile_result(ident, attempt), False
                attempt = self._attempt(ident)
                try:
                    self.parent_link.ensure(project, child, parent)
                except ParentLinkError:
                    self._set_phase(ident, 'linking_parent', parent_state='unknown')
                    return 202, self._reconcile_result(ident, self._attempt(ident)), False
                self._set_phase(ident, 'linking_parent', parent_state='confirmed')
            elif attempt['parent_state'] == 'confirmed':
                pass
            else:
                # linking_parent with NULL or 'unknown': read-only only.
                result = self._verify_parent_or_202(ident, attempt, project, child, parent)
                if result is not None:
                    return result
        if not self._admit(ident, self._attempt(ident), project, session):
            return 202, self._reconcile_result(ident, self._attempt(ident)), False
        attempt = self._attempt(ident)
        return 201, self._settled_result(ident, attempt), False

    def _verify_parent_or_202(self, ident, attempt, project, child, parent):
        """Read-only parent verification; returns a 202 tuple when the parent
        is not proven linked, or None to continue.
        """
        try:
            linked = self.parent_link.verify(project, child, parent)
        except ParentLinkError:
            return 202, self._reconcile_result(ident, attempt), False
        if not linked:
            return 202, self._reconcile_result(ident, attempt), False
        self._set_phase(ident, 'linking_parent', parent_state='confirmed')
        return None

    def _admit(self, ident, attempt, project, session):
        """Admission only after the snapshot and any parent readback settle.
        Returns False (stays an explicit durable 202 reconcile, nothing marked
        spec/done) when the task row is absent, the snapshot is unavailable or
        closed, or watch initialization fails — the failure is never silently
        promoted past."""
        issue = attempt['issue']
        task_id = attempt['task_id']
        task = self.store.task(task_id)
        if task is None:
            return False
        snapshot_body = ''
        unadmitted = task['state'] == 'creating' or (
            task['state'] == 'spec' and task['binding_state'] != 'bound')
        if unadmitted:
            # New promotion: initialize the normal IssueWatch BEFORE the task
            # becomes eligible; a valid open snapshot is required. Snapshot
            # read failures and watch initialization failures both stay an
            # explicit 202 reconcile — never a silent promotion.
            try:
                snapshot = self.github.issue_snapshot(project, issue)
            except Exception:
                return False
            if snapshot.get('state', '').lower() != 'open':
                return False
            snapshot_body = snapshot.get('body') or ''
            if self.watch:
                try:
                    self.watch.initialize(task_id, snapshot)
                except Exception:
                    return False  # unsuccessful initialization: stay 202, never admit
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            db.execute("UPDATE dsh_promotions SET phase='done',parent_state='confirmed',"
                       'updated_at=? WHERE intake_id=?', (time.time(), ident))
            db.execute("UPDATE intakes SET state='promoted',issue=?,task_id=? WHERE id=?",
                       (issue, task_id, ident))
            if unadmitted:
                # Full linking metadata in one commit, so the next scheduler
                # claim sees state='spec' together with binding_state='bound'.
                db.execute("UPDATE tasks SET state='spec',binding_state='bound' WHERE id=?",
                           (task_id,))
                # #199：DSH 接入同事务刷依赖 gate（声明缺失/畸形均被持有）。
                refresh_gate(db, task_id, snapshot_body)
            if session:
                db.execute('UPDATE tasks SET dsh_session_id=coalesce(dsh_session_id,?) WHERE id=?',
                           (session, task_id))
            db.execute('COMMIT')
        return True

    def _task_by_issue(self, issue):
        with self.store.connection() as db:
            row = db.execute("SELECT * FROM tasks WHERE lower(issue)=lower(?) AND channel='dsh' "
                             'ORDER BY id LIMIT 1', (issue,)).fetchone()
            return dict(row) if row else None

    # -- read-only reconciliation ----------------------------------------------

    def reconcile_task(self, task_id):
        """Read-only reconciler for control-plane routing (retry_discovery):
        reconciles a pending DSH promotion attempt for the task; returns an
        API (status, payload) tuple or None when not applicable. Never writes."""
        attempt = self._attempt_by_task(task_id)
        if not attempt or attempt['phase'] not in ('creating_issue', 'linking_parent'):
            return None
        if attempt['phase'] == 'creating_issue':
            hit = self._project_hit_for(attempt)
            if hit:
                self._reconcile_create(attempt['intake_id'], attempt, hit[0], hit[1],
                                       allow_parent_write=False)
                if self._attempt(attempt['intake_id'])['phase'] == 'done':
                    return None  # settled read-only; observe the task normally
            return 202, {'task': global_id(self.node_id, task_id), 'action': 'retry_discovery',
                         'accepted': True, 'reconcile': True}
        project = None
        if attempt['parent']:
            hit = self._project_hit_for(attempt)
            project = hit[0] if hit else None
        try:
            linked = self.parent_link.verify(project, attempt['issue'], attempt['parent']) \
                if attempt['parent'] and project else True
        except ParentLinkError:
            linked = False
        if linked:
            self._set_phase(attempt['intake_id'], 'linking_parent', parent_state='confirmed')
            return None
        return 202, {'task': global_id(self.node_id, task_id), 'action': 'retry_discovery',
                     'accepted': True, 'reconcile': True}

    def _project_hit_for(self, attempt):
        row = self.intakes.get(attempt['intake_id'])
        if not row or not row['repository']:
            return None
        try:
            return self._project_repo(row['repository'])
        except ActionError:
            return None

    def _reconcile_create(self, ident, attempt, project, repo, allow_parent_write=True):
        """Authenticated read-only exact-marker lookup on the canonical repo
        using the paginated non-PR inventory (GitHub.created_since). The
        marker must match a WHOLE body line and yield a unique candidate;
        candidates are filtered by the configured GitHub author when
        available. Never re-creates an unknown write. With
        ``allow_parent_write=False`` (retry_discovery route) the parent stage
        stays untouched unless it can be settled read-only."""
        marker = f"接入请求：{attempt['marker']}"
        cfg = (getattr(self.github, 'projects', {}) or {}).get(project) or {}
        author = cfg.get('identity')
        try:
            since = attempt['started_at']
            candidates = self.github.created_since(project, repo, since)
        except Exception:
            return False
        matched = []
        for item in candidates:
            if author and (item.get('author') or '').casefold() != author.casefold():
                continue
            body_lines = [line.strip() for line in (item.get('body') or '').splitlines()]
            if marker in body_lines:
                matched.append(item)
        if len(matched) != 1:
            return False  # zero or ambiguous: stay uncertain (202)
        item = matched[0]
        issue = f"{repo}#{item['number']}"
        try:
            self.github.issue_snapshot(project, issue)
        except Exception:
            return False  # cannot settle the snapshot; stay uncertain
        if not self._claim_issue_created(ident, issue, attempt['task_id']):
            return True  # a racing caller already progressed; caller re-reads
        with self.intakes.connect() as db:
            db.execute('UPDATE intakes SET issue=? WHERE id=?', (issue, ident))
        self._settle_link_and_admit(ident, self._attempt(ident), project, repo,
                                    self.intakes.get(ident),
                                    allow_parent_write=allow_parent_write)
        return True

    # -- results ----------------------------------------------------------------

    def _settled_result(self, ident, attempt):
        task = None
        if attempt.get('task_id'):
            task = {'node_id': self.node_id, 'local_id': f"t-{attempt['task_id']}",
                    'global_task_id': global_id(self.node_id, attempt['task_id'])}
        issue_ref = parse_issue(attempt['issue']) if attempt['issue'] else None
        parent_ref = parse_issue(attempt['parent']) if attempt['parent'] else None
        return {'intake_id': str(ident), 'status': 'enqueued', 'task': task,
                'issue': issue_ref, 'parent_issue': parent_ref}

    def _reconcile_result(self, ident, attempt):
        task = None
        if attempt.get('task_id'):
            task = {'node_id': self.node_id, 'local_id': f"t-{attempt['task_id']}",
                    'global_task_id': global_id(self.node_id, attempt['task_id'])}
        # Known child Issue context is preserved while the parent is pending.
        issue_ref = parse_issue(attempt['issue']) \
            if attempt['phase'] != 'creating_issue' and attempt['issue'] else None
        parent_ref = parse_issue(attempt['parent']) if attempt['parent'] else None
        return {'intake_id': str(ident), 'status': 'reconcile', 'task': task,
                'issue': issue_ref, 'parent_issue': parent_ref}


def attempt_parent_repo(attempt):
    parent = attempt.get('parent') or ''
    return parent.rsplit('#', 1)[0]
