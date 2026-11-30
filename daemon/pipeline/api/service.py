"""Stdlib ThreadingHTTPServer exposing the control API + durable SSE stream.

Runs as a daemon thread inside the normal service loop; it never blocks the
scheduler. Bearer auth uses a constant-time bytes comparison, bodies are strict
bounded JSON (negative/absent Content-Length and Transfer-Encoding are
rejected), task paths carry the global id (``node:t-42``, percent-encoded
colons allowed), and internals are never echoed back. SSE streams replay from
the durable ``api_events`` table with Last-Event-ID priority, resync on
retention gaps (``gap``) and future cursors (``epoch_reset``), and shut down
cleanly with open streams when the service stops.
"""
import hashlib
import json
import re
import sqlite3
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from hmac import compare_digest
from urllib.parse import urlparse, parse_qs, unquote

from pipeline.github import GitHub

from pipeline.api.actions import ControlActions, ActionError
from pipeline.api.config import ControlApiConfig
from pipeline.api.events import EventBus
from pipeline.api.event_bridge import (POLL_SECONDS, _attention_payload, _bridge_loop,
                                       _heartbeat_loop, _publish_wave_progress)
from pipeline.api.idempotency import (IdempotencyStore, IdempotencyConflict,
                                      IdempotencyPending)
from pipeline.api.serialize import TaskView, API_VERSION, global_id, parse_task_gid
# issue_tree is imported lazily in the handler: pipeline.api/__init__ eagerly
# imports this service, so a module-scope import would be circular.
from pipeline.dsh_control import DshIntakeControl, INTAKE_SUBPATH
from pipeline.role_router import (RepoConfigChanged, RoleRouter,
                                  repo_config_etag, repo_project_map)
from pipeline.sub_issues import SubIssueBatches, SubIssueError
from pipeline.core import Store
from pipeline.process_identity import is_alive as process_is_alive
from pipeline.stats import StatsAggregator

MAX_BODY = 64 * 1024
ANY_TASK_PATH = re.compile(r'^/api/v1/tasks/([^/]+)$')
TASK_SUBPATH = re.compile(r'^/api/v1/tasks/([^/]+)/(reply|steer|actions/[A-Za-z_]+)$')
REPO_CONFIG_PATH = re.compile(r'^/api/v1/repos/([^/]+)/([^/]+)/config$')
ISSUE_TREE_PATH = re.compile(r'^/api/v1/issues/([^/]+)/([^/]+)/(\d+)/tree$')
SUB_ISSUES_BATCH_PATH = re.compile(r'^/api/v1/issues/([^/]+)/([^/]+)/(\d+)/sub-issues/batch$')


class ApiState:
    """Shared dependencies for request handlers."""

    _publish_wave_progress = _publish_wave_progress

    def __init__(self, config, store, components):
        self.config = config
        self.store = store
        self.capacity = int(components.get('workers') or 1)
        self.dsh = components.get('dsh_outcomes')
        pipeline = components.get('pipeline')
        self.github = components.get('github') or (pipeline and pipeline.github) or None
        self.is_alive = components.get('is_alive') or process_is_alive
        self.events = EventBus(store, retention=config.event_retention)
        self.tasks = TaskView(store, config.node_id, self.capacity, dsh=self.dsh)
        self.idempotency = IdempotencyStore(store)
        self.intakes = DshIntakeControl(store, config.node_id, self.github,
                                        parent_link=components.get('parent_link'),
                                        watch=components.get('watch'))
        # #199：原生 Sub-Issues 批量创建/树读取；批次的持久尝试由
        # sub_issue_batches 表承载（与 promote 同级的专用幂等，不走通用
        # IdempotencyStore，避免崩溃后留下不可解的 pending claim）。
        self.sub_issues = SubIssueBatches(store, self.github,
                                          parent_link=components.get('parent_link'),
                                          watch=components.get('watch'))
        self.actions = ControlActions(store, config.node_id, self.is_alive,
                                      github=self.github, dsh=self.dsh,
                                      dsh_reconcile=self.intakes.reconcile_task,
                                      runner=components.get('runner'),
                                      guard=(components.get('development_worker') or {}).guard
                                      if components.get('development_worker') else None)
        self.node_version = API_VERSION
        self.roles = components.get('roles')
        self.repos = []
        self.healthy = True
        self.stats = StatsAggregator(store, config.node_id, self.capacity)
        runner = components.get('runner')
        if runner is not None:
            runner.wave_event_sink = self._publish_wave_progress

    def node_info(self):
        with self.store.connection() as db:
            # Store._capacity_used counts running AND reconciling slot holders,
            # deduplicated per GitHub issue, matching scheduler accounting.
            used = Store._capacity_used(db)
        return {
            'node_id': self.config.node_id,
            'version': self.node_version,
            'healthy': self.healthy,
            'slots': {'used': used, 'capacity': self.capacity},
            'repos': self.repos,
            'backends': self.roles.catalog.snapshot() if self.roles else [],
        }

    def set_repos(self, repos):
        """Owned repos come from the configured projects only; one declaration
        per repo within the node, case-insensitive dedup, order preserved."""
        seen = set()
        deduped = []
        for repo in repos:
            key = repo.casefold()
            if repo and key not in seen:
                seen.add(key)
                deduped.append(repo)
        self.repos = deduped


class ControlServer:
    _bridge_loop = _bridge_loop
    _attention_payload = staticmethod(_attention_payload)
    _heartbeat_loop = _heartbeat_loop

    def __init__(self, state, host, port):
        self.state = state
        self.httpd = ThreadingHTTPServer((host, port), self._handler())
        self.httpd.daemon_threads = True
        self.stop_event = threading.Event()

    # -- lifecycle ---------------------------------------------------------

    def start(self):
        self._threads = [threading.Thread(target=self.httpd.serve_forever,
                                          kwargs={'poll_interval': 0.2}, daemon=True),
                         threading.Thread(target=self._bridge_loop, daemon=True),
                         threading.Thread(target=self._heartbeat_loop, daemon=True)]
        for thread in self._threads:
            thread.start()
        return self.httpd.socket.getsockname()[1]

    def shutdown(self):
        self.stop_event.set()
        self.httpd.shutdown()
        self.httpd.server_close()
        for thread in getattr(self, '_threads', []):
            thread.join(timeout=2)

    # -- request handling ----------------------------------------------------

    def _handler(self):
        server = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'
            timeout = 30

            def log_message(self, *args):
                pass

            def _send(self, status, payload, headers=None, close=False):
                body = json.dumps(payload, ensure_ascii=False).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(body)))
                if close:
                    self.send_header('Connection', 'close')
                    self.close_connection = True
                for key, value in (headers or {}).items():
                    self.send_header(key, value)
                self.end_headers()
                if payload is not None:
                    self.wfile.write(body)

            def _error(self, status, code, message, close=False):
                self._send(status, {'error': {'code': code, 'message': message}}, close=close)

            def _auth(self):
                header = self.headers.get('Authorization') or ''
                if not header.startswith('Bearer '):
                    return False
                return compare_digest(header[7:].encode(), server.state.config.token.encode())

            def _json_body(self):
                if self.headers.get('Transfer-Encoding'):
                    raise ValueError('Transfer-Encoding is not accepted')
                raw_length = self.headers.get('Content-Length')
                if raw_length is None:
                    raise ValueError('Content-Length is required')
                if not raw_length.strip().isdigit():
                    raise ValueError('Content-Length must be a nonnegative integer')
                length = int(raw_length)
                if length > MAX_BODY:
                    raise ValueError('body too large')
                raw = self.rfile.read(length) if length else b''
                if len(raw) != length:
                    raise ValueError('incomplete request body')
                if not raw:
                    return {}
                if 'application/json' not in (self.headers.get('Content-Type') or ''):
                    raise ValueError('Content-Type must be application/json')
                payload = json.loads(raw.decode('utf-8'))
                if not isinstance(payload, dict):
                    raise ValueError('body must be a JSON object')
                return payload

            def _task_id(self, raw_gid):
                gid = unquote(raw_gid)
                ident = parse_task_gid(server.state.config.node_id, gid)
                if ident is None:
                    raise ActionError(404, 'not_found', 'unknown task')
                return ident

            def _route(self, method):
                parsed = urlparse(self.path)
                path = unquote(parsed.path.rstrip('/') or '/')
                query = parse_qs(parsed.query)
                state = server.state
                if not self._auth():
                    return self._error(401, 'unauthorized',
                                       'missing or invalid Bearer token', close=True)
                try:
                    if path == '/api/v1/node/info' and method == 'GET':
                        return self._send(200, state.node_info())
                    if path == '/api/v1/tasks' and method == 'GET':
                        return self._tasks(query)
                    if path == '/api/v1/intakes' and method == 'POST':
                        return self._write('/api/v1/intakes', state.intakes.create)
                    match = INTAKE_SUBPATH.match(path)
                    if match:
                        sub = match.group(2)
                        if sub == 'messages' and method == 'POST':
                            return self._write(f'/api/v1/intakes/{match.group(1)}/messages',
                                               lambda body: state.intakes.append_message(match.group(1), body))
                        if sub == 'promote' and method == 'POST':
                            return self._promote(match.group(1))
                    if path == '/api/v1/stats' and method == 'GET':
                        return self._stats(query)
                    match = TASK_SUBPATH.match(path)
                    if match:
                        ident = self._task_id(match.group(1))
                        if not state.tasks.store.task(ident):
                            return self._error(404, 'not_found', 'unknown task')
                        sub = match.group(2)
                        gid = match.group(1)
                        if sub == 'reply' and method == 'POST':
                            return self._write(f'/api/v1/tasks/{gid}/reply',
                                               lambda body: state.actions.reply(ident, body))
                        if sub == 'steer' and method == 'POST':
                            return self._write(f'/api/v1/tasks/{gid}/steer',
                                               lambda body: state.intakes.steer(ident, body))
                        if sub.startswith('actions/') and method == 'POST':
                            action = sub.split('/', 1)[1]
                            return self._action(ident, action, gid)
                    match = ANY_TASK_PATH.match(path)
                    if match and method == 'GET':
                        ident = self._task_id(match.group(1))
                        detail = state.tasks.detail(ident)
                        if detail is None:
                            return self._error(404, 'not_found', 'unknown task')
                        return self._send(200, detail)
                    match = REPO_CONFIG_PATH.match(path)
                    if match:
                        if method not in ('GET', 'PUT'):
                            return self._error(405, 'method_not_allowed',
                                               'only GET and PUT are supported', close=True)
                        return self._repo_config(match.group(1), match.group(2), method)
                    match = ISSUE_TREE_PATH.match(path)
                    if match and method == 'GET':
                        return self._issue_tree(*match.groups())
                    match = SUB_ISSUES_BATCH_PATH.match(path)
                    if match and method == 'POST':
                        return self._sub_issues_batch(*match.groups())
                    if path == '/api/v1/events/stream' and method == 'GET':
                        return self._stream(query)
                    return self._error(404, 'not_found', 'unknown resource')
                except ValueError as exc:
                    return self._error(400, 'bad_request', str(exc), close=True)
                except json.JSONDecodeError:
                    return self._error(400, 'bad_request', 'invalid JSON body', close=True)
                except ActionError as exc:
                    return self._error(exc.status, exc.code, exc.message)
                except IdempotencyConflict:
                    return self._error(409, 'idempotency_key_conflict',
                                       'Idempotency-Key was already used with a different payload')
                except IdempotencyPending:
                    return self._error(409, 'idempotency_key_conflict',
                                       'Idempotency-Key is pending from an earlier request; outcome unknown')
                except Exception:
                    # Internals are never exposed; close on unexpected failure.
                    return self._error(500, 'internal_error', 'request failed; check daemon logs',
                                       close=True)

            def _repo_config(self, owner, repo, method):
                """GET/PUT /api/v1/repos/{owner}/{repo}/config (#191).

                Hosted repos resolve case-insensitively; unhosted repos get 404
                without leaking existence. PUT is a strict full replacement
                (omitted role/field clears the repo override); it does not need
                an Idempotency-Key and never reconfigures a running process —
                settings are hot at the next execution launch."""
                state = server.state
                if state.roles is None:
                    return self._error(500, 'internal_error', 'role routing unavailable',
                                       close=True)
                if method == 'GET':
                    body = state.roles.get_config(owner, repo)
                    if body is None:
                        return self._error(404, 'not_found', 'unknown repo')
                    # Exact raw overrides + strong ETag from the same snapshot.
                    return self._send(200, body,
                                      headers={'ETag': repo_config_etag(body['overrides'])})
                try:
                    payload = self._json_body()
                except (ValueError, json.JSONDecodeError, UnicodeDecodeError) as exc:
                    message = 'invalid JSON body' if isinstance(exc, (json.JSONDecodeError,
                                                                      UnicodeDecodeError)) else str(exc)
                    return self._error(400, 'bad_request', message, close=True)
                if_match = self.headers.get('If-Match')
                if if_match is not None and not re.fullmatch(r'"[0-9a-f]{64}"', if_match):
                    return self._error(400, 'bad_request',
                                       'If-Match must be a quoted strong etag', close=True)
                try:
                    canonical, body = state.roles.put_config(owner, repo, payload,
                                                             if_match=if_match)
                except RepoConfigChanged:
                    # Optimistic-concurrency precondition failed: nothing written.
                    return self._error(412, 'conflict',
                                       'etag mismatch; refetch the config and retry')
                except sqlite3.OperationalError:
                    # PUT could not take the serialized write lock.
                    return self._error(409, 'conflict',
                                       'config is being modified concurrently')
                if canonical is None:
                    return self._error(404, 'not_found', 'unknown repo')
                return self._send(200, body,
                                  headers={'ETag': repo_config_etag(body['overrides'])})

            def _tasks(self, query):
                state = server.state
                limit_raw = (query.get('limit') or ['50'])[0]
                if not limit_raw.isdigit() or not 1 <= int(limit_raw) <= 200:
                    return self._error(400, 'bad_request', 'limit must be an integer in 1..200')
                cursor = (query.get('cursor') or [None])[0]
                repo = (query.get('repo') or [None])[0]
                status = (query.get('status') or [None])[0]
                intake_raw = (query.get('intake_id') or [None])[0]
                intake_id = None
                if intake_raw is not None:
                    # Optional exact intake lookup, narrowly serving repo
                    # ownership: canonical ASCII positive decimal up to the
                    # SQLite INTEGER bound, and the repo filter is mandatory.
                    if not re.fullmatch(r'[1-9][0-9]{0,18}', intake_raw) \
                            or int(intake_raw) > 9223372036854775807:
                        return self._error(400, 'bad_request',
                                           'intake_id must be a positive decimal integer '
                                           'within the SQLite INTEGER range')
                    if not repo:
                        return self._error(400, 'bad_request',
                                           'intake_id requires the repo parameter')
                    intake_id = int(intake_raw)
                body = state.tasks.snapshot(repo=repo, status=status, page_cursor_value=cursor,
                                            limit=int(limit_raw), intake_id=intake_id)
                return self._send(200, body)

            def _stats(self, query):
                state = server.state
                # Strict stats-only parsing: blanks kept so invalid input is
                # rejected, repeated params rejected, defaults explicit.
                parsed = parse_qs(urlparse(self.path).query, keep_blank_values=True)
                ranges = parsed.get('range', [])
                repos = parsed.get('repo', [])
                if len(ranges) > 1 or len(repos) > 1:
                    return self._error(400, 'bad_request', 'range and repo must appear at most once')
                range_value = ranges[0].strip() if ranges else '7d'
                if range_value not in ('7d', '30d'):
                    return self._error(400, 'bad_request', 'range must be 7d or 30d')
                repo = None
                if repos:
                    repo = repos[0].strip()
                    if not repo:
                        return self._error(400, 'bad_request', 'repo must not be blank')
                    if repo.casefold() not in {r.casefold() for r in state.repos}:
                        return self._error(400, 'bad_request', 'unknown repo')
                return self._send(200, state.stats.compute(range_value, repo=repo))

            def _action(self, ident, action, gid):
                state_ref = server.state

                def run(body):
                    status, payload = state_ref.actions.run(ident, action, body)
                    if status == 200:
                        detail = state_ref.tasks.detail(ident)
                        if detail is None:
                            detail = {'node_id': state_ref.config.node_id, 'local_id': f't-{ident}',
                                      'global_task_id': global_id(state_ref.config.node_id, ident),
                                      'status': 'cancelled', 'revision': None}
                        detail['action'] = action
                        payload = detail
                    return status, payload
                # Canonical idempotency scope includes the exact decoded global
                # id: the same key on two different tasks never collides.
                return self._write(f'/api/v1/tasks/{gid}/actions/{action}', run)

            def _write(self, canonical_route, effect):
                """Idempotency wrapper for replayable write endpoints."""
                state = server.state
                key = self.headers.get('Idempotency-Key')
                try:
                    body = self._json_body()
                except (ValueError, json.JSONDecodeError, UnicodeDecodeError) as exc:
                    message = 'invalid JSON body' if isinstance(exc, (json.JSONDecodeError,
                                                                      UnicodeDecodeError)) else str(exc)
                    return self._error(400, 'bad_request', message, close=True)
                if key is not None:
                    key = key.strip()
                    if not key or len(key) > 200:
                        return self._error(400, 'bad_request', 'invalid Idempotency-Key')
                    mode, stored = state.idempotency.claim_or_lookup(
                        key, 'POST', canonical_route, body)
                    if mode == 'replay':
                        status, payload = stored
                        return self._send(status, payload, {'Idempotent-Replay': 'true'})
                try:
                    status, payload = effect(body)
                except ActionError:
                    # Known domain failure before any effect: release the claim
                    # so the client can retry with a corrected payload. Generic
                    # failures keep the pending reservation (effect unknown).
                    if key is not None:
                        state.idempotency.release(key, 'POST', canonical_route)
                    raise
                except Exception:
                    raise
                if key is not None and status in (200, 201, 202):
                    state.idempotency.complete(key, 'POST', canonical_route, body, status, payload)
                self._send(status, payload)

            def _promote(self, gid):
                """Promote routes to its own transactional durable attempt
                (dsh_promotions) — never to the generic idempotency wrapper, so
                no unresolvable pending claim can outlive a crash. Terminal
                replays of the settled attempt get Idempotent-Replay."""
                state = server.state
                try:
                    body = self._json_body()
                except (ValueError, json.JSONDecodeError, UnicodeDecodeError) as exc:
                    message = 'invalid JSON body' if isinstance(exc, (json.JSONDecodeError,
                                                                      UnicodeDecodeError)) else str(exc)
                    return self._error(400, 'bad_request', message, close=True)
                status, payload, replayed = state.intakes.promote(gid, body)
                headers = {'Idempotent-Replay': 'true'} if replayed and status in (200, 201) else None
                self._send(status, payload, headers=headers)

            def _issue_tree(self, owner, repo, number):
                """GET /api/v1/issues/{owner}/{repo}/{num}/tree (#199)."""
                from pipeline.api.issue_tree import issue_tree
                state = server.state
                try:
                    body = issue_tree(state.store, state.config.node_id, state.github,
                                      state.sub_issues.parent_link, owner, repo,
                                      int(number))
                except SubIssueError as exc:
                    return self._error(exc.status, exc.code, exc.message)
                return self._send(200, body)

            def _sub_issues_batch(self, owner, repo, number):
                """POST /api/v1/issues/{owner}/{repo}/{num}/sub-issues/batch (#199).

                Durable batch attempt (sub_issue_batches) instead of the generic
                idempotency wrapper: an interrupted batch must stay an explicit
                202 reconcile that replays with the same payload + key. Same
                key with a changed payload is 409; a terminal replay returns
                Idempotent-Replay. A missing key is derived from the payload so
                replays of the same payload still dedupe."""
                state = server.state
                try:
                    body = self._json_body()
                except (ValueError, json.JSONDecodeError, UnicodeDecodeError) as exc:
                    message = 'invalid JSON body' if isinstance(exc, (json.JSONDecodeError,
                                                                      UnicodeDecodeError)) else str(exc)
                    return self._error(400, 'bad_request', message, close=True)
                key = self.headers.get('Idempotency-Key')
                if key is not None:
                    key = key.strip()
                    if not key or len(key) > 200:
                        return self._error(400, 'bad_request', 'invalid Idempotency-Key')
                if not key:
                    key = 'payload:' + hashlib.sha256(json.dumps(
                        body, ensure_ascii=False, sort_keys=True,
                        separators=(',', ':')).encode()).hexdigest()[:32]
                try:
                    status, payload, replayed = state.sub_issues.submit(
                        owner, repo, int(number), body, key, state.config.node_id)
                except SubIssueError as exc:
                    return self._error(exc.status, exc.code, exc.message)
                headers = {'Idempotent-Replay': 'true'} if replayed else None
                self._send(status, payload, headers=headers)

            @staticmethod
            def _parse_cursor(value):
                if value is None:
                    return 0
                if not value.isdigit():
                    raise ValueError('event cursor must be a nonnegative decimal integer')
                return int(value)

            def _stream(self, query):
                state = server.state
                # Last-Event-ID header wins over the after query parameter.
                raw_cursor = self.headers.get('Last-Event-ID')
                if raw_cursor is None:
                    raw_cursor = (query.get('after') or [None])[0]
                try:
                    cursor = self._parse_cursor(raw_cursor)
                except ValueError as exc:
                    return self._error(400, 'bad_request', str(exc), close=True)
                explicit = raw_cursor is not None
                self.send_response(200)
                self.send_header('Content-Type', 'text/event-stream')
                self.send_header('Cache-Control', 'no-cache')
                self.send_header('Connection', 'close')
                self.close_connection = True
                self.end_headers()
                try:
                    while not server.stop_event.is_set():
                        lo, hi, frames = state.events.boundary_and_after(cursor)
                        if cursor > hi:
                            self._frame(hi, 'resync',
                                        {'reason': 'epoch_reset',
                                         'message': 'cursor is beyond the newest event; refetch snapshot'})
                            return
                        # An explicitly provided cursor (including after=0)
                        # crossing the retention boundary is a gap.
                        if explicit and cursor < lo - 1:
                            self._frame(lo, 'resync',
                                        {'reason': 'gap',
                                         'message': 'events before the retention boundary are gone; refetch snapshot'})
                            return
                        for frame in frames:
                            self._frame(frame['id'], frame['type'], frame['payload'])
                            cursor = frame['id']
                        if not frames:
                            self.wfile.write(b': keep-alive\n\n')
                            self.wfile.flush()
                        state.events.wait(POLL_SECONDS if frames else 1.0)
                except (BrokenPipeError, ConnectionResetError, OSError, ValueError):
                    return

            def _frame(self, event_id, event_type, payload):
                lines = [f'id: {event_id}', f'event: {event_type}',
                         'data: ' + json.dumps(payload, ensure_ascii=False), '']
                self.wfile.write(('\n'.join(lines) + '\n').encode())
                self.wfile.flush()

            def do_GET(self):
                self._route('GET')

            def do_POST(self):
                self._route('POST')

            def do_PUT(self):
                self._route('PUT')

        return Handler


def start_control_api(config, environ, components, store):
    """Start the control API when the optional control_api stanza is present.

    Returns (server, port) or (None, None) when disabled. If binding or startup
    fails after threads were created, everything already started is shut down
    before the error propagates, so the service never keeps half-started
    workers/listeners behind."""
    api_config = ControlApiConfig.from_config(config, environ)
    if api_config is None:
        return None, None
    # The GitHub client is resolved BEFORE ApiState constructs SubIssueBatches:
    # the fallback adapter must exist when the batch store binds its seams.
    if components.get('github') is None:
        pipeline = components.get('pipeline')
        components['github'] = (pipeline and pipeline.github) or GitHub(
            config.get('projects') or {})
    state = ApiState(api_config, store, components)
    repo_project = repo_project_map(config)
    repos = [repo for cfg in (config.get('projects') or {}).values()
             for repo in (cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else []))]
    state.set_repos(repos)
    if state.roles is None:
        state.roles = RoleRouter(store.path, config,
                                 poll_interval_seconds=config.get('poll_interval_seconds', 300),
                                 workers=config.get('workers', 2))
    state.roles.set_repos(repos, repo_project)
    components['roles'] = state.roles
    server = ControlServer(state, api_config.host, api_config.port)
    try:
        port = server.start()
    except Exception:
        server.shutdown()
        raise
    return server, port


__all__ = ['ControlServer', 'ApiState', 'start_control_api']
