"""DSH intake sessions and task steering over the control API (#190).

Canonical DSH session binding: an allowed repository maps to exactly one
configured project; the intake identity is derived deterministically from the
``dsh_session_id``, so repeated creates, repeated promotes and a concurrently
discovered Issue all reuse the same intake/task records. Feishu intakes keep
their existing routes; the DSH HTTP surface rejects them (400).

Promotion uses its own durable, transactional attempt record
(``dsh_promotions``) as the single-writer gate; the persistence, reconciliation
and result projections live in the sibling module ``pipeline.dsh_promotion``
(``DshPromotionMixin``). Phases are persisted BEFORE each effect:

- ``creating_issue``  creating placeholder persisted, GitHub create in flight
- ``issue_created``   GitHub Issue settled (authenticated readback), local
                      task binding still pending
- ``linking_parent``  parent_state NULL = write never attempted (a first
                      intended association may be performed under the atomic
                      claim); parent_state 'unknown' = write outcome unknown
                      (read-only reconciliation only, never a re-write)
- ``done``            settled; stable parent recorded

The creating placeholder uses the exact same deterministic request marker as
``Pipeline.start`` (``接入请求：sha256(channel,bot,tenant,message)``), so
Discovery._reserve holds any in-flight Issue before adoption. Admission
(state='spec', IssueWatch initialization) happens only after the GitHub
snapshot and any parent readback settle. Uncertain creation is reconciled by
an authenticated, paginated, non-PR marker lookup on the canonical repo
(``GitHub.created_since``) — never by re-issuing the create, including across
restarts. Uncertain outcomes stay 202 with their known child Issue/task
context preserved.
"""
import hashlib
import json
import re
import time

from pipeline.api.actions import ActionError
from pipeline.api.serialize import global_id, ts_from_epoch
from pipeline.dsh_promotion import DshPromotionMixin, attempt_parent_repo, migrate, utc_now
from pipeline.intake import IntakeStore
from pipeline.parent_link import ParentLink
from pipeline.steering import SteeringStore, SteeringError

INTAKE_SUBPATH = re.compile(r'^/api/v1/intakes/(\d+)/(messages|promote)$')

COLLECTING_STATES = ('collecting', 'ready', 'select_repository')
PROMOTED_STATES = ('promoting', 'promoted', 'manual_upload')
# Legacy three-state writable set (inherited Feishu flow); no DSH route may
# treat 'promotion_unknown' as writable content state.

__all__ = ['DshIntakeControl', 'INTAKE_SUBPATH', 'COLLECTING_STATES', 'PROMOTED_STATES',
           'migrate', 'repo_project_map', 'attempt_parent_repo', 'utc_now']


def repo_project_map(projects):
    """Canonical repo -> (project, canonical repo spelling); one repo, one project."""
    mapping = {}
    for name, cfg in (projects or {}).items():
        repos = cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        for repo in repos:
            key = repo.casefold()
            if key in mapping and mapping[key][0] != name:
                raise ValueError(f'repository {repo} is declared by multiple projects')
            mapping.setdefault(key, (name, repo))
    return mapping


def _issue_ref(value):
    """Validate a contract IssueRef -> 'owner/repo#n' or None."""
    if value is None:
        return None
    if not isinstance(value, dict):
        raise ActionError(400, 'bad_request', 'parent_issue must be an IssueRef or null')
    owner, repo, number = value.get('owner'), value.get('repo'), value.get('number')
    if not isinstance(owner, str) or not isinstance(repo, str) \
            or not isinstance(number, int) or number < 1:
        raise ActionError(400, 'bad_request', 'parent_issue must be an IssueRef or null')
    return f'{owner}/{repo}#{number}'


class DshIntakeControl(DshPromotionMixin):
    """Focused service behind the /intakes and /steer routes; small API wiring
    lives in pipeline.api.service. All remote effects go through the project's
    real GitHub client (identity verification + repo allowlist). Promotion
    persistence/reconciliation internals come from DshPromotionMixin."""

    def __init__(self, store, node_id, github, intake_store=None,
                 steering=None, parent_link=None, watch=None):
        self.store = store
        self.node_id = node_id
        self.github = github
        self.watch = watch
        self.intakes = intake_store or IntakeStore(store.path)
        self.steering = steering or SteeringStore(store)
        self.parent_link = parent_link if parent_link is not None else ParentLink(github)
        migrate(store)

    # -- helpers -------------------------------------------------------------

    def _intake_payload(self, row):
        state = row['state']
        status = ('promoted' if state in ('promoted', 'manual_upload')
                  else 'closed' if state == 'cancelled' else 'collecting')
        with self.intakes.connect() as db:
            messages = db.execute(
                'SELECT * FROM intake_messages WHERE intake_id=? ORDER BY rowid',
                (row['id'],)).fetchall()
            items = [{'seq': index + 1, 'author': item['sender'], 'text': item['text'],
                      'attachments': self._message_attachments(db, row['id'], item['message_id']),
                      'created_at': ts_from_epoch(item['received_at']) or utc_now()}
                     for index, item in enumerate(messages)]
        created = row['created_at'] or row['last_input']
        payload = {'id': str(row['id']), 'channel': row['channel'],
                   'repo': row['repository'], 'status': status,
                   'messages': items, 'created_at': ts_from_epoch(created) or utc_now()}
        if row['dsh_session_id']:
            payload['dsh_session_id'] = row['dsh_session_id']
        return payload

    @staticmethod
    def _message_attachments(db, intake_id, message_id):
        rows = db.execute('SELECT name,asset_url FROM intake_attachments WHERE intake_id=? '
                          "AND message_id LIKE ? AND upload_state='uploaded' ORDER BY rowid",
                          (intake_id, message_id + ':%')).fetchall()
        return [{'name': item['name'], 'url': item['asset_url']} for item in rows]

    def _load_intake(self, gid):
        if not gid.isdigit():
            raise ActionError(404, 'not_found', 'unknown intake')
        row = self.intakes.get(int(gid))
        if not row:
            raise ActionError(404, 'not_found', 'unknown intake')
        return row

    def _project_repo(self, repository):
        if not repository:
            raise ActionError(400, 'bad_request', 'intake has no bound repository')
        try:
            mapping = repo_project_map(getattr(self.github, 'projects', {}) or {})
        except ValueError as exc:
            raise ActionError(409, 'conflict', str(exc))
        hit = mapping.get(repository.casefold())
        if not hit:
            raise ActionError(400, 'bad_request', f'unknown repo {repository}')
        return hit

    # -- POST /api/v1/intakes -------------------------------------------------

    def create(self, body):
        channel = body.get('channel')
        if channel == 'feishu':
            raise ActionError(400, 'bad_request',
                              'feishu intakes are created through the Feishu channel, not this API')
        if channel != 'dsh':
            raise ActionError(400, 'bad_request', "channel must be 'dsh'")
        session = body.get('dsh_session_id')
        if not isinstance(session, str) or not session.strip():
            raise ActionError(400, 'bad_request', "channel 'dsh' requires dsh_session_id")
        repo = body.get('repo')
        if not isinstance(repo, str) or not repo.strip():
            raise ActionError(400, 'bad_request', 'repo is required')
        project, canonical = self._project_repo(repo)
        request = {'channel': 'dsh', 'bot': 'dsh', 'tenant': 'dsh', 'chat': session,
                   'message': f'dsh-session:{session}', 'sender': 'dsh',
                   'project': project, 'text': '', 'repository': canonical}
        row, _created = self.intakes.begin(request)
        with self.intakes.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            # Repeated create returns the same intake and never rewrites its
            # canonical repo or creation time.
            current = db.execute('SELECT * FROM intakes WHERE id=?', (row['id'],)).fetchone()
            if current['repository'] and current['repository'].casefold() != canonical.casefold():
                db.execute('ROLLBACK')
                raise ActionError(409, 'conflict',
                                  f"session is already bound to repo {current['repository']}")
            db.execute('''UPDATE intakes SET dsh_session_id=coalesce(dsh_session_id,?),
                          repository=coalesce(repository,?),created_at=coalesce(created_at,?)
                          WHERE id=?''', (session, canonical, time.time(), row['id']))
            db.execute('COMMIT')
        return 201, self._intake_payload(self.intakes.get(row['id']))

    # -- POST /api/v1/intakes/{id}/messages -----------------------------------

    def append_message(self, gid, body):
        row = self._load_intake(gid)
        if row['channel'] != 'dsh':
            raise ActionError(400, 'bad_request', 'only DSH intakes accept API messages')
        author = body.get('author')
        text = body.get('text')
        if not isinstance(author, str) or not author.strip() \
                or not isinstance(text, str) or not text.strip():
            raise ActionError(400, 'bad_request', 'non-empty author and text are required')
        attachments = body.get('attachments') or []
        if not isinstance(attachments, list) or any(
                not isinstance(item, dict) or not isinstance(item.get('name'), str)
                or not isinstance(item.get('url'), str) for item in attachments):
            raise ActionError(400, 'bad_request', 'attachments must be {name, url} objects')
        ident = int(gid)
        now = time.time()
        message_id = 'api-' + hashlib.sha256(json.dumps(
            [author, text, now], ensure_ascii=False).encode()).hexdigest()[:16]
        with self.intakes.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            try:
                # State re-checked under the write lock: content freezes once
                # promotion starts (state 'promoting').
                current = db.execute('SELECT state FROM intakes WHERE id=?', (ident,)).fetchone()
                if not current or current['state'] not in COLLECTING_STATES:
                    db.execute('ROLLBACK')
                    raise ActionError(409, 'invalid_state', 'intake already promoted')
                seq = db.execute('SELECT count(*) AS n FROM intake_messages WHERE intake_id=?',
                                 (ident,)).fetchone()['n'] + 1
                db.execute('INSERT OR IGNORE INTO intake_messages(intake_id,message_id,sender,text,intent,received_at) '
                           "VALUES(?,?,?,?, 'supplement',?)", (ident, message_id, author, text, now))
                for item in attachments:
                    db.execute("INSERT OR IGNORE INTO intake_attachments"
                               "(intake_id,message_id,sender,name,path,upload_state,asset_url) "
                               "VALUES(?,?,?,?,?, 'uploaded', ?)",
                               (ident, message_id + ':' + item['name'], author,
                                item['name'], '', item['url']))
                db.execute('UPDATE intakes SET last_input=? WHERE id=?', (now, ident))
                db.execute('COMMIT')
            except Exception:
                try:
                    db.execute('ROLLBACK')
                except Exception:
                    pass
                raise
        return 201, {'seq': seq, 'author': author, 'text': text,
                     'attachments': [{'name': item['name'], 'url': item['url']}
                                     for item in attachments],
                     'created_at': ts_from_epoch(now) or utc_now()}

    # -- POST /api/v1/intakes/{id}/promote ------------------------------------

    def promote(self, gid, body):
        """Returns (status, payload, replayed). 202 means uncertain; retry
        re-reads the durable attempt and reconciles read-only where required.
        The durable attempt is the single-writer gate (own transaction), so no
        generic idempotency claim can freeze this route."""
        row = self._load_intake(gid)
        if row['channel'] != 'dsh':
            raise ActionError(400, 'bad_request', 'only DSH intakes are promoted through this API')
        title = body.get('title')
        if not isinstance(title, str) or not title.strip():
            raise ActionError(400, 'bad_request', 'non-empty title is required')
        parent = _issue_ref(body.get('parent_issue'))
        assignee_node = body.get('assignee_node')
        if assignee_node is not None and isinstance(assignee_node, str) and assignee_node.strip() \
                and assignee_node.strip() != self.node_id:
            # This route cannot claim execution on a remote node.
            raise ActionError(400, 'bad_request',
                              f'assignee_node {assignee_node} is not this node ({self.node_id})')
        if assignee_node is not None and (not isinstance(assignee_node, str) or not assignee_node.strip()):
            raise ActionError(400, 'bad_request', 'assignee_node must be a node id string')
        assignee_node = (assignee_node or '').strip() or self.node_id
        project, repo = self._project_repo(row['repository'])
        if parent:
            parent_owner = parent.rsplit('#', 1)[0].rsplit('/', 1)[0]
            child_owner = repo.rsplit('/', 1)[0]
            if parent_owner.casefold() != child_owner.casefold():
                raise ActionError(400, 'bad_request',
                                  'parent_issue owner must match the target repository owner')
        ident = int(gid)
        digest = hashlib.sha256(json.dumps(
            [row['channel'], row['bot'], row['tenant'], row['request_message'],
             title.strip(), parent, assignee_node, repo.casefold()],
            ensure_ascii=False, sort_keys=True).encode()).hexdigest()

        # Immutable attempt validated BEFORE any remote query; a settled replay
        # never touches GitHub.
        attempt = self._attempt(ident)
        if attempt:
            if attempt['payload_hash'] != digest:
                raise ActionError(409, 'idempotency_key_conflict',
                                  'promote payload differs from the recorded attempt')
            if attempt['phase'] == 'done':
                return 201, self._settled_result(ident, attempt), True
        elif row['state'] not in COLLECTING_STATES:
            # No durable attempt: only canonical writable intakes may start a
            # fresh promotion (attempt paths above already took precedence).
            raise ActionError(409, 'invalid_state', 'intake is not collecting')

        # Reconcile uncertain outcomes; never reissue a write blindly.
        if attempt and attempt['phase'] == 'creating_issue':
            self._reconcile_create(ident, attempt, project, repo, allow_parent_write=False)
            attempt = self._attempt(ident)
            if attempt['phase'] == 'done':
                return 201, self._settled_result(ident, attempt), False
            return 202, self._reconcile_result(ident, attempt), False
        if attempt and attempt['phase'] in ('issue_created', 'linking_parent'):
            return self._settle_link_and_admit(ident, attempt, project, repo, row,
                                               allow_parent_write=True)

        # Fresh attempt: the parent existence query runs only here.
        if parent:
            try:
                self.github.verify_issue(project, parent)
            except Exception:
                raise ActionError(409, 'invalid_state', f'parent issue {parent} not found')

        session = row['dsh_session_id'] or f'dsh:{row["chat"]}'
        # Pipeline.start/Discovery._reserve request marker: placeholder identity.
        pipeline_marker = hashlib.sha256(json.dumps(
            [row['channel'], row['bot'], row['tenant'], row['request_message']],
            ensure_ascii=False, separators=(',', ':')).encode('utf-8')).hexdigest()[:32]
        request_key = 'dsh-promote:' + digest[:16]

        # Explicit deliberate issue reference: adopt the canonical task without
        # creating a placeholder when an existing DSH task already owns it.
        explicit = self._explicit_issue(row, title, project, repo)
        adopted = self._task_by_issue(explicit) if explicit else None
        if adopted:
            if not self._begin_attempt(ident, request_key, pipeline_marker, digest, title,
                                       parent, assignee_node, adopted['id']):
                attempt = self._attempt(ident)
                if attempt['phase'] == 'done':
                    return 201, self._settled_result(ident, attempt), True
                return 202, self._reconcile_result(ident, attempt), False
            # The issue side is already settled (explicit, verified): claim the
            # phase so the parent stage gets its single intended write slot.
            self._claim_issue_created(ident, explicit, adopted['id'])
            self._adopt_discovered(ident, row, explicit, repo, session, adopted)
            attempt = self._attempt(ident)
            status, payload, _ = self._settle_link_and_admit(ident, attempt, project, repo, row,
                                                             allow_parent_write=True)
            return status, payload, False

        placeholder, _created = self.store.begin({
            'channel': row['channel'], 'bot': row['bot'], 'tenant': row['tenant'],
            'chat': row['chat'], 'message': row['request_message'],
            'sender': row['requester'] or 'dsh', 'project': project,
            'text': self._issue_body(row, title), 'repository': repo})
        if not self._begin_attempt(ident, request_key, pipeline_marker, digest, title,
                                   parent, assignee_node, placeholder['id']):
            # Losing concurrent writer: never run external effects; the latest
            # durable attempt answers.
            attempt = self._attempt(ident)
            if attempt['phase'] == 'done':
                return 201, self._settled_result(ident, attempt), True
            return 202, self._reconcile_result(ident, attempt), False

        if explicit:
            self._claim_issue_created(ident, explicit, placeholder['id'])
            self._bind_placeholder(ident, placeholder['id'], explicit, repo, session)
        else:
            self._set_phase(ident, 'creating_issue')
            try:
                issue = self.github.create_issue(project, self._issue_body(row, title),
                                                 row['requester'] or 'dsh',
                                                 pipeline_marker, repository=repo)
            except Exception:
                # Outcome unknown: creation is never repeated; reconcile by
                # marker lookup (read-only) on retry or retry_discovery.
                return 202, self._reconcile_result(ident, self._attempt(ident)), False
            if not self._claim_issue_created(ident, issue, placeholder['id']):
                # A racing readback already progressed this attempt; answer from
                # durable state without touching anything further.
                attempt = self._attempt(ident)
                if attempt['phase'] == 'done':
                    return 201, self._settled_result(ident, attempt), True
                return 202, self._reconcile_result(ident, attempt), False
            self._bind_placeholder(ident, placeholder['id'], issue, repo, session)

        attempt = self._attempt(ident)
        status, payload, _ = self._settle_link_and_admit(ident, attempt, project, repo, row,
                                                         allow_parent_write=True)
        return status, payload, False

    # -- POST /api/v1/tasks/{id}/steer ------------------------------------------

    def steer(self, task_id, body):
        kind = body.get('kind')
        text = body.get('text')
        if kind not in ('steering', 'scope_change'):
            raise ActionError(400, 'bad_request', "kind must be 'steering' or 'scope_change'")
        if not isinstance(text, str) or not text.strip():
            raise ActionError(400, 'bad_request', 'non-empty text is required')
        if not self.store.task(task_id):
            raise ActionError(404, 'not_found', 'unknown task')
        # Validation happens atomically inside SteeringStore's write
        # transaction; refusals (SteeringError) write nothing and are mapped
        # to the contract error envelope here.
        try:
            self.steering.append(task_id, kind, 'control-api', text.strip())
        except SteeringError as exc:
            raise ActionError(exc.status, exc.code, exc.message)
        return 202, {'task': global_id(self.node_id, task_id), 'kind': kind,
                     'accepted_at': utc_now()}
