"""Native Sub-Issues durable batches (#199).

Builds on the shared primitives in ``pipeline.issue_dependencies`` (canonical
Depends-on parsing, durable gates, reopen-aware merge evidence) and the
project's real ``GitHub`` object / :class:`pipeline.parent_link.ParentLink` —
no second GitHub client.

``SubIssueBatches`` is the durable batch store (``sub_issue_batches`` /
``sub_issue_items``). Stage persists refs, payload hash, parent and the
opaque UUID marker (exact whole HTML comment) BEFORE any external write.
Every phase transition is a conditional (compare-and-set) update, so a
concurrent later phase can never regress; an ambiguous create is only
reconciled by exact-marker readback. A lost created→linking claim never
re-issues the contested association write: the dedicated linking readback is
read-only (``ParentLink.verify``). Unguarded ``reason`` writes are impossible
— reasons are phase-conditional and use only ``github_timeout`` /
``depends_on_unverified``. Before a ref is marked published, its canonical
body is verified and one canonical local task (+ dependency gate + issue
watch row) is bound/created atomically; local admission failure keeps the
ref ``linked`` so the next replay binds it — nothing is re-created or
re-associated.
"""
import hashlib
import json
import sqlite3
import time
import uuid

from pipeline.issue_dependencies import (SubIssueError, depends_line,
                                         is_not_found, issue_ref, marker_line,
                                         parse_depends_on, refresh_gate,
                                         resolve_project, topo_refs, utc_now)
from pipeline.issue_watch import initialize_in_txn
from pipeline.parent_link import ParentLink, ParentLinkError


def migrate(store):
    with store.connection() as db:
        db.execute('''CREATE TABLE IF NOT EXISTS sub_issue_batches (
            id INTEGER PRIMARY KEY, client_id TEXT NOT NULL, idempotency_key TEXT NOT NULL,
            project TEXT NOT NULL, repo TEXT NOT NULL, parent TEXT NOT NULL,
            payload_hash TEXT NOT NULL, payload TEXT NOT NULL, started_at TEXT NOT NULL,
            updated_at REAL NOT NULL, UNIQUE(client_id, idempotency_key))''')
        db.execute('''CREATE TABLE IF NOT EXISTS sub_issue_items (
            id INTEGER PRIMARY KEY, batch_id INTEGER NOT NULL, ref TEXT NOT NULL,
            title TEXT NOT NULL, body TEXT NOT NULL DEFAULT '',
            depends_on TEXT NOT NULL DEFAULT '[]', depends_on_refs TEXT NOT NULL DEFAULT '[]',
            marker TEXT NOT NULL, phase TEXT NOT NULL DEFAULT 'staged', issue TEXT,
            reason TEXT, UNIQUE(batch_id, ref))''')


def marker_pending(store, marker, repo=None):
    """True only for OUR exact persisted marker whose batch row is not (yet)
    published for this repo — discovery must not queue the managed child
    before the batch row is verified/published. An unknown or foreign-repo
    marker never blocks unrelated work."""
    with store.connection() as db:
        row = db.execute('''SELECT i.phase, b.repo FROM sub_issue_items i
                            JOIN sub_issue_batches b ON b.id=i.batch_id
                            WHERE i.marker=? LIMIT 1''', (marker,)).fetchone()
    if row is None:
        return False
    if repo is not None and row['repo'].casefold() != repo.casefold():
        return False
    return row['phase'] != 'published'


class SubIssueBatches:
    """Batch create/link/admit/publish orchestrator keyed by (client_id, key)."""

    def __init__(self, store, github, parent_link=None, clock=utc_now, watch=None):
        self.store = store
        self.github = github
        self.parent_link = parent_link if parent_link is not None else ParentLink(github)
        self.clock = clock
        self.watch = watch
        migrate(store)

    # -- helpers ---------------------------------------------------------

    @staticmethod
    def _digest(payload):
        canonical = json.dumps(payload, ensure_ascii=False, sort_keys=True,
                               separators=(',', ':'))
        return hashlib.sha256(canonical.encode('utf-8')).hexdigest()

    def _validate(self, payload):
        items = payload.get('items')
        if not isinstance(items, list) or not items:
            raise SubIssueError(400, 'bad_request', 'items must be a non-empty array')
        seen = set()
        cleaned = []
        for item in items:
            if not isinstance(item, dict):
                raise SubIssueError(400, 'bad_request', 'each item must be an object')
            ref = item.get('ref')
            title = item.get('title')
            body = item.get('body') or ''
            if not isinstance(ref, str) or not ref.strip():
                raise SubIssueError(400, 'bad_request', 'item ref is required')
            if not isinstance(title, str) or not title.strip():
                raise SubIssueError(400, 'bad_request', f'item {ref} title is required')
            if not isinstance(body, str):
                raise SubIssueError(400, 'bad_request', f'item {ref} body must be a string')
            if ref in seen:
                raise SubIssueError(400, 'bad_request', f'duplicate item ref {ref!r}')
            seen.add(ref)
            depends_on = item.get('depends_on') or []
            depends_on_refs = item.get('depends_on_refs') or []
            if not isinstance(depends_on, list) \
                    or any(type(n) is not int or n < 1 for n in depends_on):
                raise SubIssueError(400, 'bad_request',
                                    f'item {ref} depends_on must be positive integers')
            if not isinstance(depends_on_refs, list) \
                    or any(not isinstance(r, str) or not r for r in depends_on_refs):
                raise SubIssueError(400, 'bad_request',
                                    f'item {ref} depends_on_refs must be strings')
            if ref in depends_on_refs:
                raise SubIssueError(409, 'invalid_state',
                                    f'item {ref} depends on itself')
            # Plain canonical declaration inside the body merges with the API
            # numeric deps; malformed declarations are rejected BEFORE any
            # external write — never silently swallowed.
            body_numbers, body_errors = parse_depends_on(body)
            if body_errors:
                raise SubIssueError(400, 'bad_request',
                                    f'item {ref} has a malformed Depends-on declaration: '
                                    + body_errors[0])
            cleaned.append({'ref': ref, 'title': title, 'body': body,
                            'depends_on': sorted(set(list(depends_on) + body_numbers)),
                            'depends_on_refs': list(depends_on_refs)})
        for item in cleaned:
            for dep in item['depends_on_refs']:
                if dep not in seen:
                    raise SubIssueError(409, 'invalid_state',
                                        f"depends_on_refs references unknown ref '{dep}'")
        _, error = topo_refs(cleaned)
        if error:
            raise SubIssueError(409, 'invalid_state', error)
        return cleaned

    def _batch_row(self, client_id, key):
        with self.store.connection() as db:
            row = db.execute('SELECT * FROM sub_issue_batches WHERE client_id=? AND idempotency_key=?',
                             (client_id, key)).fetchone()
            return dict(row) if row else None

    def _items(self, batch_id):
        with self.store.connection() as db:
            return [dict(row) for row in db.execute(
                'SELECT * FROM sub_issue_items WHERE batch_id=? ORDER BY id', (batch_id,))]

    def _update_item(self, item_id, **values):
        assignments = ','.join(f'{key}=?' for key in values)
        with self.store.connection() as db:
            db.execute(f'UPDATE sub_issue_items SET {assignments} WHERE id=?',
                       (*values.values(), item_id))

    def _cas_item(self, item_id, assignments, where_phase):
        """Conditional (compare-and-set) phase transition; returns rowcount."""
        sets = ','.join(f'{key}=?' for key in assignments)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute(f"UPDATE sub_issue_items SET {sets} WHERE id=? AND phase=?",
                             (*assignments.values(), item_id, where_phase))
            db.execute('COMMIT')
            return cur.rowcount

    def _note_reason(self, item_id, phase, reason):
        """Phase-conditional reason write: a late failure can never stamp a
        regressed reason onto an item that meanwhile advanced. Pending reasons
        are only ever github_timeout / depends_on_unverified."""
        with self.store.connection() as db:
            db.execute('UPDATE sub_issue_items SET reason=? WHERE id=? AND phase=?',
                       (reason, item_id, phase))

    def _claim_staged(self, item_id):
        """First-attempt gate: distinguish never-attempted ('staged') from an
        ambiguous in-flight attempt ('creating')."""
        return self._cas_item(item_id, {'phase': 'creating', 'reason': None}, 'staged')

    def _claim_linking(self, item_id):
        """CAS created→linking BEFORE the first (only) intended association."""
        return self._cas_item(item_id, {'phase': 'linking', 'reason': None}, 'created')

    def _marker_readback(self, project, repo, started_at, marker):
        """Exact whole-line marker lookup over the paginated created-since
        inventory; a unique candidate settles the issue, anything else stays
        uncertain (never a repeat write)."""
        try:
            candidates = self.github.created_since(project, repo, started_at)
        except Exception:
            return None
        needle = marker_line(marker)
        matched = [item for item in candidates
                   if needle in [line.strip() for line in (item.get('body') or '').splitlines()]]
        if len(matched) != 1:
            return None
        item = matched[0]
        issue = f'{repo}#{item["number"]}'
        try:
            self.github.verify_issue(project, issue)
        except Exception:
            return None
        return issue

    def _refresh_phase(self, item_id):
        with self.store.connection() as db:
            row = db.execute('SELECT phase FROM sub_issue_items WHERE id=?',
                             (item_id,)).fetchone()
        return row['phase'] if row else 'published'

    # -- staging ---------------------------------------------------------

    def _stage(self, client_id, key, project, repo, parent, payload, items):
        digest = self._digest(payload)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row = db.execute('SELECT id,payload_hash,parent FROM sub_issue_batches '
                             'WHERE client_id=? AND idempotency_key=?',
                             (client_id, key)).fetchone()
            if row:
                if row['payload_hash'] != digest or row['parent'].casefold() != parent.casefold():
                    db.execute('ROLLBACK')
                    raise SubIssueError(409, 'idempotency_key_conflict',
                                        'batch payload differs from the recorded attempt')
                db.execute('COMMIT')
                return self._batch_row(client_id, key)
            now = self.clock()
            cur = db.execute('''INSERT INTO sub_issue_batches
                (client_id,idempotency_key,project,repo,parent,payload_hash,payload,started_at,updated_at)
                VALUES(?,?,?,?,?,?,?,?,?)''',
                (client_id, key, project, repo, parent, digest,
                 json.dumps(payload, ensure_ascii=False), now, time.time()))
            batch_id = cur.lastrowid
            for item in items:
                # Stable unpredictable opaque marker, persisted before any
                # external write; surfaced as one exact whole HTML comment.
                marker = uuid.uuid4().hex
                db.execute('''INSERT INTO sub_issue_items
                    (batch_id,ref,title,body,depends_on,depends_on_refs,marker,phase)
                    VALUES(?,?,?,?,?,?,?, 'staged')''',
                    (batch_id, item['ref'], item['title'], item['body'],
                     json.dumps(item['depends_on']), json.dumps(item['depends_on_refs']),
                     marker))
            db.execute('COMMIT')
            return self._batch_row(client_id, key)

    # -- admission -------------------------------------------------------

    def _admit_item(self, batch, item, brief):
        """Bind/create ONE canonical local task (+ dependency gate + issue
        watch row) and mark the ref published in ONE transaction — a Spec can
        never start without its watch row. An existing local task of any
        channel keeps its binding/lifecycle; a second task is never created
        and an existing active watch is never re-initialized. Returns the
        task id, or None when the publish claim was lost to a concurrent
        later phase (the ref stays linked and a later replay binds it)."""
        issue, repo, project = item['issue'], batch['repo'], batch['project']
        identity = (getattr(self.github, 'projects', {}).get(project) or {}).get('identity', '')
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row = db.execute('SELECT id FROM tasks WHERE lower(issue)=lower(?) '
                             'ORDER BY id LIMIT 1', (issue,)).fetchone()
            if row:
                task_id = row['id']
            else:
                request_message = (f'sub-issue-batch:{batch["client_id"]}/'
                                   f'{batch["idempotency_key"]}/{item["ref"]}')
                cur = db.execute('''INSERT OR IGNORE INTO tasks
                    (channel,bot,tenant,chat,request_message,requester,initiator,project,
                     request_text,issue,repository,state,binding_state)
                    VALUES('dsh','dsh',?,'sub-issues',?,'','github',?,?,?,?, 'spec','bound')''',
                    (batch['client_id'], request_message, project,
                     brief.get('title') or item['title'], issue, repo))
                if cur.rowcount == 1:
                    task_id = cur.lastrowid
                else:
                    row = db.execute('SELECT id FROM tasks WHERE channel=? AND bot=? AND '
                                     'tenant=? AND request_message=?',
                                     ('dsh', 'dsh', batch['client_id'],
                                      request_message)).fetchone()
                    task_id = row['id'] if row else None
                if task_id is None:
                    db.execute('ROLLBACK')
                    return None
            if self.watch is not None:
                snapshot = dict(brief)
                snapshot['comments'] = []
                initialize_in_txn(db, task_id, snapshot, identity)
            else:
                refresh_gate(db, task_id, brief.get('body') or '')
            claimed = db.execute("UPDATE sub_issue_items SET phase='published',reason=NULL "
                                 "WHERE id=? AND phase='linked'", (item['id'],)).rowcount
            if claimed != 1:
                db.execute('ROLLBACK')
                return None
            db.execute('COMMIT')
            return task_id

    # -- driving ---------------------------------------------------------

    def _drive(self, batch):
        """Create/link/admit/publish each pending item in topological ref order
        (decoded edges). Every phase transition is durable and CAS; a terminal
        replay performs no GitHub read at all. A lost linking claim runs the
        read-only reconciliation path — it can never re-issue the contested
        write."""
        project, repo = batch['project'], batch['repo']
        rows = self._items(batch['id'])
        items = {}
        for row in rows:
            item = dict(row)
            item['depends_on_refs'] = json.loads(row['depends_on_refs'])
            items[item['ref']] = item
        ordered, _ = topo_refs(list(items.values()))
        numbers = {ref: int(item['issue'].rsplit('#', 1)[1])
                   for ref, item in items.items() if item['issue']}
        for ref in ordered:
            item = items[ref]
            phase = item['phase']
            if phase == 'published':
                continue
            if phase == 'staged':
                dep_refs = item['depends_on_refs']
                if any(items[dep]['issue'] is None for dep in dep_refs):
                    self._note_reason(item['id'], 'staged', 'depends_on_unverified')
                    continue  # predecessor numbers not confirmed yet
                dep_numbers = sorted(set(json.loads(item['depends_on'])
                                         + [numbers[dep] for dep in dep_refs]))
                if not self._claim_staged(item['id']):
                    item['phase'] = self._refresh_phase(item['id'])
                    continue
                item['phase'] = 'creating'
                body = item['body'].rstrip('\n') + '\n\n' + marker_line(item['marker'])
                if dep_numbers:
                    body += '\n' + depends_line(dep_numbers) + '\n'
                try:
                    issue = self.github.create_raw_issue(project, repo,
                                                         item['title'], body)
                except Exception:
                    self._note_reason(item['id'], 'creating', 'github_timeout')
                    continue  # outcome unknown: marker readback only
                numbers[ref] = int(issue.rsplit('#', 1)[1])
                self._cas_item(item['id'], {'phase': 'created', 'issue': issue,
                                            'reason': None}, 'creating')
                item['phase'], item['issue'] = 'created', issue
            if item['phase'] == 'creating':
                issue = self._marker_readback(project, repo, batch['started_at'],
                                              item['marker'])
                if issue is None:
                    self._note_reason(item['id'], 'creating', 'github_timeout')
                    continue
                numbers[ref] = int(issue.rsplit('#', 1)[1])
                self._cas_item(item['id'], {'phase': 'created', 'issue': issue,
                                            'reason': None}, 'creating')
                item['phase'], item['issue'] = 'created', issue
            if item['phase'] == 'created':
                if self._claim_linking(item['id']):
                    item['phase'] = 'linking'
                    self._link(batch, item, allow_ensure=True)
                else:
                    # Claim lost to the concurrent linking writer: read-only
                    # reconciliation only — never a second ensure write.
                    item['phase'] = self._refresh_phase(item['id'])
                    if item['phase'] == 'linking':
                        self._link(batch, item, allow_ensure=False)
            elif item['phase'] == 'linking':
                # Resumed linking: read-only verify ONLY — never a second write.
                self._link(batch, item, allow_ensure=False)
            if item['phase'] == 'linked':
                self._publish(batch, item, numbers)
        with self.store.connection() as db:
            remaining = db.execute("SELECT COUNT(*) AS n FROM sub_issue_items "
                                   "WHERE batch_id=? AND phase<>'published'",
                                   (batch['id'],)).fetchone()['n']
            db.execute('UPDATE sub_issue_batches SET updated_at=? WHERE id=?',
                       (time.time(), batch['id']))
        return remaining == 0

    def _link(self, batch, item, allow_ensure):
        """Single-writer association. ``allow_ensure`` is true only for the
        writer that WON the created→linking claim; every other entrant (a
        writer that lost the claim, or a resumed 'linking' replay) verifies
        read-only and never writes. ParentLink.ensure already reads first, so
        no extra pre-verify is issued on the allowed path."""
        project = batch['project']
        try:
            if allow_ensure:
                already = self.parent_link.verify(project, item['issue'], batch['parent'])
                if not already:
                    self.parent_link.ensure(project, item['issue'], batch['parent'])
            elif not self.parent_link.verify(project, item['issue'], batch['parent']):
                self._note_reason(item['id'], 'linking', 'github_timeout')
                return
        except ParentLinkError:
            self._note_reason(item['id'], 'linking', 'github_timeout')
            return
        if self._cas_item(item['id'], {'phase': 'linked', 'reason': None}, 'linking'):
            item['phase'] = 'linked'
        else:
            item['phase'] = self._refresh_phase(item['id'])

    def _publish(self, batch, item, numbers):
        """Verify the ACTUAL canonical body (marker whole-line + observed
        Depends-on equals expected exactly, including empty), then admit the
        local task + gate + watch atomically with the publish mark."""
        dep_refs = item['depends_on_refs']
        expected = sorted(set(json.loads(item['depends_on'])
                              + [numbers[dep] for dep in dep_refs if dep in numbers]))
        try:
            brief = self.github.issue_brief(batch['project'], item['issue'])
        except Exception:
            self._note_reason(item['id'], 'linked', 'github_timeout')  # held, never re-created
            return
        lines = [line.strip() for line in (brief.get('body') or '').splitlines()]
        found, errors = parse_depends_on(brief.get('body') or '')
        ok = (marker_line(item['marker']) in lines and not errors
              and found == expected)
        if not ok:
            self._note_reason(item['id'], 'linked', 'github_timeout')
            return
        if brief.get('state', '').lower() != 'open':
            # Verified closed child: publish the fact; no task is admitted.
            if self._cas_item(item['id'], {'phase': 'published', 'reason': None}, 'linked'):
                item['phase'] = 'published'
            return
        try:
            task_id = self._admit_item(batch, item, brief)
        except sqlite3.Error:
            # Local admission failed transiently (e.g. a local SQLite fault):
            # the remote create/link are confirmed and the ref stays linked,
            # so only the local work is retried on the next replay.
            self._note_reason(item['id'], 'linked', 'depends_on_unverified')
            return
        if task_id is None:
            self._note_reason(item['id'], 'linked', 'github_timeout')
            return
        item['phase'] = 'published'

    # -- projection ------------------------------------------------------

    def _project(self, batch):
        created, pending = [], []
        rows = self._items(batch['id'])
        numbers_by_ref = {item['ref']: (int(item['issue'].rsplit('#', 1)[1])
                                        if item['issue'] else None)
                          for item in rows}
        for item in rows:
            depends_on = sorted(set(json.loads(item['depends_on'])
                                    + [numbers_by_ref[dep]
                                       for dep in json.loads(item['depends_on_refs'])
                                       if numbers_by_ref.get(dep)]))
            if item['phase'] == 'published':
                created.append({'ref': item['ref'], 'title': item['title'],
                                'issue': issue_ref(batch['repo'],
                                                   int(item['issue'].rsplit('#', 1)[1])),
                                'depends_on': depends_on})
            else:
                entry = {'ref': item['ref'], 'title': item['title'],
                         'reason': item['reason'] or 'github_timeout'}
                if depends_on:
                    entry['depends_on'] = depends_on
                if json.loads(item['depends_on_refs']):
                    entry['depends_on_refs'] = json.loads(item['depends_on_refs'])
                pending.append(entry)
        result = {'parent_issue': issue_ref(batch['repo'],
                                            int(batch['parent'].rsplit('#', 1)[1])),
                  'created': created}
        if pending:
            result['pending_verification'] = pending
        return result

    # -- public API ------------------------------------------------------

    def submit(self, owner, repo, number, payload, key, client_id):
        """Returns (status, body, replayed). Local scope/digest/target checks
        run BEFORE any GitHub read; a terminal replay performs none."""
        parent = f'{owner}/{repo}#{number}'
        repo_ref = f'{owner}/{repo}'
        if number < 1:
            raise SubIssueError(400, 'bad_request', 'issue number must be positive')
        existing = self._batch_row(client_id, key)
        if existing is not None:
            # Same-key replay: scope is the recorded batch (allowing terminal
            # replay under the same scope), but payload and target route must
            # match exactly (changed key-payload-target is a shaped 409).
            if existing['payload_hash'] != self._digest(payload) \
                    or existing['parent'].casefold() != parent.casefold():
                raise SubIssueError(409, 'idempotency_key_conflict',
                                    'batch payload or target differs from the recorded attempt')
            batch = existing
        else:
            # Local validation BEFORE any GitHub read/write.
            items = self._validate(payload)
            project = resolve_project(self.github, owner, repo)
            # Every distinct requested direct numeric dependency must exist in
            # the SAME canonical repo before any staging/write. Body-derived
            # numbers were merged into depends_on by _validate, so they are
            # verified here too. Missing deps are a shaped 409; transport
            # failures are never treated as missing (503), and never a blind
            # write.
            for dep_number in sorted({n for item in items
                                      for n in item['depends_on']}):
                try:
                    self.github.issue_brief(project, f'{repo_ref}#{dep_number}')
                except Exception as exc:
                    if is_not_found(exc):
                        raise SubIssueError(409, 'invalid_state',
                                            f'depends_on issue '
                                            f'{repo_ref}#{dep_number} does not exist')
                    raise SubIssueError(503, 'unavailable',
                                        'dependency issues could not be verified')
            try:
                self.github.verify_issue(project, parent)
            except Exception as exc:
                # A transient lookup failure is never reported as missing.
                if is_not_found(exc):
                    raise SubIssueError(404, 'not_found', 'unknown parent issue')
                raise SubIssueError(503, 'unavailable',
                                    'parent issue could not be verified')
            batch = self._stage(client_id, key, project, repo_ref, parent,
                                payload, items)
        complete = self._drive(batch)
        result = self._project(batch)
        status = 201 if complete else 202
        return status, result, existing is not None
