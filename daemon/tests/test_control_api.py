"""Offline integration tests for the daemon control HTTP API + SSE (#189).

Uses a real SQLite Store, real DshOutcomes/Discovery tables, a real
ThreadingHTTPServer on a dynamic loopback port, and a GitHub fake that
implements the strict PR-state probe. SSE frames are read with
response.readline().
"""
import http.client
import json
import tempfile
import threading
import time
import unittest
from contextlib import closing
from pathlib import Path

from pipeline.core import Store
from pipeline.discovery import Discovery
from pipeline.dsh_outcomes import DshOutcomes
from pipeline.github import GitHubError
from pipeline.api import start_control_api

TOKEN = 'sekret-token'
NODE = 'test-node'


class FakeGitHub:
    """GitHub fake supplying the strict PR-state probe only."""

    def __init__(self, pr_state='OPEN'):
        self.pr_state_value = pr_state
        self.calls = []

    def pr_state(self, project, repo, pr):
        self.calls.append((project, repo, pr))
        if self.pr_state_value == 'error':
            raise GitHubError('remote unreachable')
        return self.pr_state_value


def make_config(database, retention=10000):
    return {'database': str(database),
            'projects': {'p': {'repo': 'acme/app'}, 'q': {'repo': 'acme/app'}},
            'control_api': {'node_id': NODE, 'host': '127.0.0.1', 'port': 0,
                            'token_env': 'CONTROL_API_TEST_TOKEN',
                            'event_retention': retention}}


def request(port, method, path, body=None, token=TOKEN, headers=None, timeout=8):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=timeout)
    hdrs = dict(headers or {})
    if token is not None:
        hdrs['Authorization'] = f'Bearer {token}'
    payload = None
    if body is not None:
        payload = json.dumps(body)
        hdrs['Content-Type'] = 'application/json'
    conn.request(method, path, payload, hdrs)
    response = conn.getresponse()
    data = response.read()
    status = response.status
    resp_headers = dict(response.getheaders())
    conn.close()
    return status, resp_headers, (json.loads(data) if data else None)


def sse_connect(port, query='?after=0', token=TOKEN):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=10)
    conn.request('GET', f'/api/v1/events/stream{query}', None,
                 {'Authorization': f'Bearer {TOKEN}', 'Accept': 'text/event-stream'})
    response = conn.getresponse()
    if conn.sock is not None:
        conn.sock.settimeout(8)
    return conn, response


def read_frames(conn, response, count, timeout=8):
    frames = []
    current = {}
    while len(frames) < count:
        line = response.readline()
        if not line:
            break
        text = line.decode().rstrip('\r\n')
        if text == '':
            if current:
                frames.append(current)
                current = {}
            continue
        if text.startswith(':'):
            continue
        key, _, value = text.partition(': ')
        current[key.strip()] = value.strip()
    return frames


class ControlApiTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.database = Path(self.tmp.name) / 'db'
        self.store = Store(self.database)
        self.dsh = DshOutcomes(self.store)
        self.discovery = Discovery(self.store, None, None, [])
        self.github = FakeGitHub()
        self.config = make_config(self.database)
        self.environ = {'CONTROL_API_TEST_TOKEN': TOKEN}
        self.components = {'dsh_outcomes': self.dsh, 'github': self.github, 'workers': 4}
        server, port = start_control_api(self.config, self.environ, self.components, self.store)
        self.server = server
        self.port = port

    def tearDown(self):
        self.server.shutdown()
        self.tmp.cleanup()

    # -- seeding helpers ---------------------------------------------------

    def new_task(self, marker, issue='acme/app#7', repository='acme/app'):
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
               'message': f'm-{marker}', 'sender': 'u', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        self.store.attach_issue(task['id'], issue)
        if repository:
            with self.store.connection() as db:
                db.execute('UPDATE tasks SET repository=? WHERE id=?', (repository, task['id']))
        return task

    def dsh_task(self, marker, issue='acme/app#7'):
        """DSH task with bound binding state (scheduling intended)."""
        task = self.new_task(marker, issue=issue)
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET channel='dsh',binding_state='bound' WHERE id=?", (task['id'],))
        return task

    def awaiting_reply_task(self, marker):
        task = self.dsh_task(marker)
        self.dsh.record(task, 'question', '用 PAT 还是 App token？')
        return task

    def gid(self, task_id):
        return f'{NODE}:t-{task_id}'

    def reconcile_job(self, marker):
        task = self.new_task(marker)
        self.store.bind(task['id'], 'root', 'thread')
        self.store.ready(task['id'], 'contract', 1)
        job = self.store.claim('worker', 2)
        self.store.register_process(job['id'], 'worker', 123, 'tok', '/events', '/log')
        self.store.finish_job(job['id'], 'worker', 'unknown', pr='91')
        with self.store.connection() as db:
            db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?', (job['id'],))
        return self.store.task(task['id'])

    # -- auth & basics -------------------------------------------------------

    def test_requires_bearer_token(self):
        status, _, _ = request(self.port, 'GET', '/api/v1/node/info', token=None)
        self.assertEqual(status, 401)
        status, _, body = request(self.port, 'GET', '/api/v1/node/info', token='wrong')
        self.assertEqual(status, 401)
        self.assertEqual(body['error']['code'], 'unauthorized')

    def test_node_info_lists_deduplicated_repos(self):
        status, _, body = request(self.port, 'GET', '/api/v1/node/info')
        self.assertEqual(status, 200)
        self.assertEqual(body['node_id'], NODE)
        self.assertEqual(body['repos'], ['acme/app'])
        self.assertEqual(body['slots'], {'used': 0, 'capacity': 4})

    def test_unknown_route_and_foreign_task_are_404(self):
        status, _, body = request(self.port, 'GET', '/api/v1/nope')
        self.assertEqual(status, 404)
        status, _, _ = request(self.port, 'GET', '/api/v1/tasks/other-node%3At-1')
        self.assertEqual(status, 404)
        status, _, _ = request(self.port, 'GET', '/api/v1/tasks/9999')
        self.assertEqual(status, 404)

    def test_malformed_body_is_400(self):
        task = self.dsh_task('mb')
        with closing(http.client.HTTPConnection('127.0.0.1', self.port, timeout=5)) as conn:
            conn.request('POST', f"/api/v1/tasks/{self.gid(task['id'])}/reply", '{bad json',
                         {'Authorization': f'Bearer {TOKEN}', 'Content-Type': 'application/json',
                          'Content-Length': '9'})
            with closing(conn.getresponse()) as response:
                self.assertEqual(response.status, 400)
                response.read()

    # -- task queries ----------------------------------------------------------

    def test_list_and_detail_map_statuses_truthfully(self):
        awaiting = self.awaiting_reply_task('a1')
        status, _, body = request(self.port, 'GET', '/api/v1/tasks')
        self.assertEqual(status, 200)
        self.assertIsInstance(body['snapshot_revision'], int)
        self.assertTrue(body['stream_cursor'].isdigit())
        entry = [t for t in body['tasks'] if t['local_id'] == f"t-{awaiting['id']}"][0]
        self.assertEqual(entry['status'], 'awaiting_reply')
        self.assertTrue(entry['attention'])
        self.assertEqual(entry['available_actions'], ['reply', 'cancel'])
        self.assertEqual(entry['repo'], 'acme/app')
        self.assertEqual(entry['spec']['revision'], awaiting['revision'])
        status, _, detail = request(self.port, 'GET', f"/api/v1/tasks/{self.gid(awaiting['id'])}")
        self.assertEqual(status, 200)
        self.assertEqual(detail['global_task_id'], self.gid(awaiting['id']))
        self.assertEqual(detail['question']['question_id'], '1')
        self.assertEqual(detail['wait']['reason'], 'spec_question')
        self.assertNotIn('/events', json.dumps(detail))
        self.assertNotIn('pr', detail)

    def test_repo_filter_applies_before_pagination(self):
        other = self.new_task('f2', issue='other/rep#3', repository='other/rep')
        self.awaiting_reply_task('f3')
        status, _, body = request(self.port, 'GET', '/api/v1/tasks?repo=acme/app&limit=1')
        self.assertEqual(status, 200)
        ids = {task['local_id'] for task in body['tasks']}
        self.assertEqual(len(body['tasks']), 1)
        self.assertNotIn(f"t-{other['id']}", ids)
        status, _, body = request(self.port, 'GET', '/api/v1/tasks?limit=notanumber')
        self.assertEqual(status, 400)
        status, _, body = request(self.port, 'GET', '/api/v1/tasks?status=awaiting_reply')
        self.assertEqual(len(body['tasks']), 1)
        self.assertEqual(body['tasks'][0]['status'], 'awaiting_reply')

    # -- reply -------------------------------------------------------------------

    def test_reply_releases_respec_and_is_persisted_locally(self):
        task = self.awaiting_reply_task('r1')
        status, _, body = request(self.port, 'POST', f"/api/v1/tasks/{self.gid(task['id'])}/reply",
                                  {'question_id': '1', 'answer': '用 App token',
                                   'revision': task['revision']})
        self.assertEqual(status, 202)
        self.assertTrue(body['accepted'])
        row = self.store.task(task['id'])
        self.assertEqual(row['revision'], task['revision'] + 1)
        with self.store.connection() as db:
            message = db.execute('SELECT * FROM messages WHERE task_id=?', (task['id'],)).fetchone()
        self.assertEqual(message['state'], 'sent')

    def test_reply_unknown_or_stale_question_is_409(self):
        task = self.awaiting_reply_task('r2')
        status, _, body = request(self.port, 'POST', f"/api/v1/tasks/{self.gid(task['id'])}/reply",
                                  {'question_id': '999', 'answer': 'x'})
        self.assertEqual(status, 409)
        self.assertEqual(body['error']['code'], 'invalid_state')
        status, _, _ = request(self.port, 'POST', f"/api/v1/tasks/{self.gid(task['id'])}/reply",
                               {'question_id': '1', 'answer': 'x', 'revision': task['revision'] - 1})
        self.assertEqual(status, 409)

    # -- actions ---------------------------------------------------------------

    def test_approve_merge_is_action_unavailable(self):
        task = self.new_task('am')
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/approve_merge", {})
        self.assertEqual(status, 409)
        self.assertEqual(body['error']['code'], 'action_unavailable')

    def test_unknown_action_is_400(self):
        task = self.new_task('ua')
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/purge", {})
        self.assertEqual(status, 400)
        self.assertEqual(body['error']['code'], 'invalid_action')

    def test_resume_on_clean_task_is_409(self):
        task = self.new_task('rc')
        status, _, _ = request(self.port, 'POST',
                               f"/api/v1/tasks/{self.gid(task['id'])}/actions/resume", {})
        self.assertEqual(status, 409)

    def test_resume_reconciled_spec_with_dead_process(self):
        task = self.new_task('rs')
        self.store.bind(task['id'], 'root', 'thread')
        claim = self.store.claim_spec('w', 4)
        self.store.register_spec_process(claim['id'], 'w', claim['revision'], 111, 'tok', '/ev', '/log')
        self.store.mark_spec_uncertain(claim['id'], 'w', claim['revision'])
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(claim['id'])}/actions/resume", {})
        self.assertEqual(status, 200)
        self.assertEqual(self.store.task(claim['id'])['state'], 'spec')

    def test_resume_does_not_kill_live_process(self):
        task = self.new_task('rl')
        self.store.bind(task['id'], 'root', 'thread')
        claim = self.store.claim_spec('w', 4)
        self.store.register_spec_process(claim['id'], 'w', claim['revision'], 111, 'tok', '/ev', '/log')
        self.store.mark_spec_uncertain(claim['id'], 'w', claim['revision'])
        self.components['is_alive'] = lambda pid, marker: True
        from pipeline.api.actions import ControlActions
        self.server.state.actions = ControlActions(self.store, NODE, self.components['is_alive'],
                                                   github=self.github, dsh=self.dsh)
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(claim['id'])}/actions/resume", {})
        self.assertEqual(status, 409)
        self.assertEqual(self.store.task(claim['id'])['state'], 'unknown')

    def test_resolve_unmerged_open_pr_releases_merge_lock(self):
        task = self.reconcile_job('ru')
        self.github.pr_state_value = 'OPEN'
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/resolve_unmerged", {})
        self.assertEqual(status, 200)
        with self.store.connection() as db:
            job = db.execute('SELECT * FROM jobs WHERE task_id=?', (task['id'],)).fetchone()
        self.assertEqual(job['state'], 'finished')

    def test_resolve_unmerged_merged_pr_is_conflict(self):
        task = self.reconcile_job('rm')
        self.github.pr_state_value = 'MERGED'
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/resolve_unmerged", {})
        self.assertEqual(status, 409)
        with self.store.connection() as db:
            job = db.execute('SELECT * FROM jobs WHERE task_id=?', (task['id'],)).fetchone()
        self.assertEqual(job['state'], 'reconcile')

    def test_resolve_unmerged_remote_unknown_stays_reconcile(self):
        task = self.reconcile_job('rx')
        self.github.pr_state_value = 'error'
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/resolve_unmerged", {})
        self.assertEqual(status, 202)
        self.assertTrue(body['reconcile'])
        with self.store.connection() as db:
            job = db.execute('SELECT * FROM jobs WHERE task_id=?', (task['id'],)).fetchone()
        self.assertEqual(job['state'], 'reconcile')

    def test_unclaimed_cancel_success_vs_active_claim_null_pid_refusal(self):
        unclaimed = self.dsh_task('cs')
        status, _, _ = request(self.port, 'POST',
                               f"/api/v1/tasks/{self.gid(unclaimed['id'])}/actions/cancel", {})
        self.assertEqual(status, 200)
        self.assertEqual(self.store.task(unclaimed['id'])['state'], 'closed')
        # claimed spec with NULL pid (between claim and process launch): refused
        claimed = self.new_task('cn')
        self.store.bind(claimed['id'], 'root', 'thread')
        claim = self.store.claim_spec('w', 4)
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(claim['id'])}/actions/cancel", {})
        self.assertEqual(status, 409)
        with self.store.connection() as db:
            row = db.execute('SELECT state FROM spec_claims WHERE task_id=?', (claim['id'],)).fetchone()
        self.assertEqual(row['state'], 'running')

    def test_cancel_running_work_is_refused_without_freeing_slot(self):
        task = self.new_task('cr')
        self.store.bind(task['id'], 'root', 'thread')
        self.store.ready(task['id'], 'contract', 1)
        job = self.store.claim('worker', 2)
        self.store.register_process(job['id'], 'worker', 123, 'tok', '/ev', '/log')
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/cancel", {})
        self.assertEqual(status, 409)
        with self.store.connection() as db:
            state = db.execute('SELECT state FROM jobs WHERE id=?', (job['id'],)).fetchone()['state']
        self.assertEqual(state, 'running')

    def test_retry_discovery_unknown_remote_stays_reconcile(self):
        task = self.new_task('rd')
        with self.store.connection() as db:
            db.execute("INSERT INTO discoveries(issue,project,repo,bot,tenant,chat,created_at,payload,state,"
                       "task_id) VALUES('acme/app#7','p','acme/app','b','t','c','2026-01-01T00:00:00Z','{}',"
                       "'unknown',?)", (task['id'],))
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/retry_discovery", {})
        self.assertEqual(status, 202)
        self.assertTrue(body['reconcile'])
        with self.store.connection() as db:
            state = db.execute("SELECT state FROM discoveries WHERE issue='acme/app#7'").fetchone()['state']
        self.assertEqual(state, 'unknown')

    # -- idempotency ---------------------------------------------------------

    def test_idempotent_cancel_replays_same_key_scope(self):
        task = self.dsh_task('id')
        path = f"/api/v1/tasks/{self.gid(task['id'])}/actions/cancel"
        status, headers, _ = request(self.port, 'POST', path, {}, headers={'Idempotency-Key': 'k-1'})
        self.assertEqual(status, 200)
        self.assertNotEqual(headers.get('Idempotent-Replay'), 'true')
        status, headers, _ = request(self.port, 'POST', path, {}, headers={'Idempotency-Key': 'k-1'})
        self.assertEqual(status, 200)
        self.assertEqual(headers.get('Idempotent-Replay'), 'true')
        status, _, body = request(self.port, 'POST', path, {'note': 'other'},
                                  headers={'Idempotency-Key': 'k-1'})
        self.assertEqual(status, 409)
        self.assertEqual(body['error']['code'], 'idempotency_key_conflict')

    def test_concurrent_duplicate_requests_execute_effect_once(self):
        task = self.dsh_task('cc')
        results = []
        def fire():
            results.append(request(self.port, 'POST',
                                   f"/api/v1/tasks/{self.gid(task['id'])}/actions/cancel",
                                   {}, headers={'Idempotency-Key': 'race'})[0])
        threads = [threading.Thread(target=fire) for _ in range(4)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()
        # exactly one request executes the effect; the rest replay (200) or
        # conflict as pending (409) — never a second execution
        self.assertTrue(all(result in (200, 409) for result in results))
        self.assertIn(200, results)
        self.assertEqual(self.store.task(task['id'])['state'], 'closed')

    def test_cancel_refuses_creating_and_unbound_tasks(self):
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
               'message': 'm-cr1', 'sender': 'u', 'project': 'p', 'text': '需求'}
        creating, _ = self.store.begin(req)
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(creating['id'])}/actions/cancel", {})
        self.assertEqual(status, 409)
        unbound = self.new_task('cu')
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(unbound['id'])}/actions/cancel", {})
        self.assertEqual(status, 409)
        self.assertEqual(self.store.task(unbound['id'])['state'], 'spec')

    def test_retry_discovery_delivery_rejection_resets_backoff(self):
        task = self.new_task('rr')
        with self.store.connection() as db:
            db.execute("INSERT INTO discoveries(issue,project,repo,bot,tenant,chat,created_at,payload,state,"
                       "task_id,error,next_attempt) VALUES('acme/app#7','p','acme/app','b','t','c',"
                       "'2026-01-01T00:00:00Z','{}','task',?,'DeliveryError',300)", (task['id'],))
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/retry_discovery", {})
        self.assertEqual(status, 202)
        self.assertFalse(body['reconcile'])
        with self.store.connection() as db:
            row = db.execute("SELECT next_attempt FROM discoveries WHERE issue='acme/app#7'").fetchone()
        self.assertEqual(row['next_attempt'], 0)

    def test_retry_discovery_sending_conflict(self):
        task = self.new_task('rs2')
        with self.store.connection() as db:
            db.execute("INSERT INTO discoveries(issue,project,repo,bot,tenant,chat,created_at,payload,state,"
                       "task_id) VALUES('acme/app#7','p','acme/app','b','t','c',"
                       "'2026-01-01T00:00:00Z','{}','thread_sending',?)", (task['id'],))
        status, _, body = request(self.port, 'POST',
                                  f"/api/v1/tasks/{self.gid(task['id'])}/actions/retry_discovery", {})
        self.assertEqual(status, 409)

    def test_same_idempotency_key_across_tasks_does_not_collide(self):
        first = self.dsh_task('ia', issue='acme/app#11')
        second = self.dsh_task('ib', issue='acme/app#12')
        status, _, _ = request(self.port, 'POST',
                               f"/api/v1/tasks/{self.gid(first['id'])}/actions/cancel",
                               {}, headers={'Idempotency-Key': 'shared'})
        self.assertEqual(status, 200)
        status, headers, _ = request(self.port, 'POST',
                                     f"/api/v1/tasks/{self.gid(second['id'])}/actions/cancel",
                                     {}, headers={'Idempotency-Key': 'shared'})
        self.assertEqual(status, 200)
        self.assertNotEqual(headers.get('Idempotent-Replay'), 'true')
        self.assertEqual(self.store.task(second['id'])['state'], 'closed')

    def test_attention_changed_event_shape(self):
        conn, response = sse_connect(self.port)
        task = self.dsh_task('at')
        self.dsh.record(task, 'question', '选 PAT 还是 App token？')
        found = None
        for _ in range(10):
            frames = read_frames(conn, response, 1)
            if frames and frames[0]['event'] == 'attention.changed':
                found = frames[0]
                break
        self.assertIsNotNone(found)
        attention_frame = json.loads(found['data'])
        self.assertEqual(attention_frame['task'], self.gid(task['id']))
        self.assertEqual(attention_frame['attention']['level'], 'awaiting_reply')
        self.assertTrue(attention_frame['attention'].get('question_id'))
        self.assertTrue(attention_frame['attention'].get('question'))
        self.assertIn('ts', attention_frame)
        conn.close()
        response.close()

    # -- SSE -------------------------------------------------------------------

    def test_sse_snapshot_change_triggers_event_and_restart_replay(self):
        conn, response = sse_connect(self.port)
        self.assertEqual(response.status, 200)
        task = self.awaiting_reply_task('s1')
        frames = read_frames(conn, response, 1)
        self.assertTrue(frames)
        self.assertEqual(frames[0]['event'], 'task.updated')
        emitted = json.loads(frames[0]['data'])
        self.assertEqual(emitted['task']['global_task_id'], self.gid(task['id']))
        self.assertEqual(emitted['revision'], emitted['task']['revision'])
        self.assertEqual(emitted['task']['status'], 'awaiting_reply')
        last_id = int(frames[0]['id'])
        conn.close()
        response.close()
        # restart the server on the same store: durable events replay in order
        self.server.shutdown()
        self.server, self.port = start_control_api(self.config, self.environ,
                                                   self.components, self.store)
        conn, response = sse_connect(self.port, query=f'?after={last_id}')
        self.assertEqual(response.status, 200)
        self.awaiting_reply_task('s2')
        frames = read_frames(conn, response, 1)
        self.assertTrue(frames)
        self.assertGreater(int(frames[0]['id']), last_id)
        conn.close()
        response.close()

    def test_sse_last_event_id_wins_and_parallel_clients_independent(self):
        connections = []
        for _ in range(3):
            conn, response = sse_connect(self.port)
            self.assertEqual(response.status, 200)
            connections.append((conn, response))
        time.sleep(0.3)
        task = self.new_task('sp')
        counts = []
        for conn, response in connections:
            frames = read_frames(conn, response, 1)
            counts.append(len(frames))
            conn.close()
            response.close()
        self.assertEqual(counts, [1, 1, 1])
        # Last-Event-ID header wins over a future ?after= (which alone would
        # trigger epoch_reset): the stream continues and replays real runtime
        # changes instead of a resync frame.
        conn = http.client.HTTPConnection('127.0.0.1', self.port, timeout=5)
        conn.request('GET', '/api/v1/events/stream?after=999999', None,
                     {'Authorization': f'Bearer {TOKEN}', 'Last-Event-ID': '0'})
        response = conn.getresponse()
        self.assertEqual(response.status, 200)
        frames = read_frames(conn, response, 1)
        self.assertTrue(frames)
        self.assertEqual(frames[0]['event'], 'task.updated')
        conn.close()
        response.close()
        # malformed cursor is rejected
        status, _, body = request(self.port, 'GET', '/api/v1/events/stream?after=-3')
        self.assertEqual(status, 400)

    def test_sse_resync_on_retention_gap(self):
        self.server.shutdown()
        self.tmp.cleanup()
        self.tmp = tempfile.TemporaryDirectory()
        self.database = Path(self.tmp.name) / 'db'
        self.store = Store(self.database)
        self.dsh = DshOutcomes(self.store)
        self.discovery = Discovery(self.store, None, None, [])
        self.config = make_config(self.database, retention=5)
        self.components = {'dsh_outcomes': self.dsh, 'github': self.github, 'workers': 4}
        self.server, self.port = start_control_api(self.config, self.environ,
                                                   self.components, self.store)
        # let the bridge settle, then overflow retention with real publishes
        for i in range(8):
            self.new_task(f'ov{i}')
        deadline = time.time() + 10
        while time.time() < deadline:
            lo, hi = self.server.state.events.boundary()
            if lo >= 4:
                break
            time.sleep(0.2)
        conn, response = sse_connect(self.port, query='?after=1')
        frames = read_frames(conn, response, 1)
        self.assertEqual(frames[0]['event'], 'resync')
        resync = json.loads(frames[0]['data'])
        self.assertEqual(resync['reason'], 'gap')
        self.assertIn('message', resync)
        conn.close()
        response.close()


if __name__ == '__main__':
    unittest.main()
