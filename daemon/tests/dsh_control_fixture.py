"""Shared fixtures for the #190 DSH intake/steering control-plane tests.

Real loopback HTTP API + temporary SQLite + fakes; no live GitHub, no Feishu.
Split between test_dsh_control.py (intake lifecycle + promotion) and
test_dsh_steering.py (soft steering / scope change) via this module.
"""
import http.client
import json
import tempfile
import unittest
from datetime import datetime, timezone
from pathlib import Path

from pipeline.core import Store
from pipeline.api import start_control_api
from pipeline.dsh_outcomes import DshOutcomes
from pipeline.github import GitHubError

TOKEN = 'sekret-token'
NODE = 'test-node'
PROJECTS = {'p': {'repo': 'acme/app', 'repositories': ['acme/app', 'acme/other'],
                 'gh_config_dir': '/tmp/ghc'}}


class FakeWatch:
    def __init__(self, fail=False):
        self.fail = fail
        self.initialized = []

    def initialize(self, task_id, snapshot):
        if self.fail:
            raise RuntimeError('watch unavailable')
        self.initialized.append((task_id, snapshot['number']))


class FakeGitHub:
    """create_issue with marker body, verify_issue, read-only reconciliations."""

    def __init__(self):
        self.projects = PROJECTS
        self.created = []          # {'issue','request_id','body','created_at','state'}
        self.verified = []
        self.fail_creates = 0

    def create_issue(self, project, text, author, request_id, repository=None):
        if self.fail_creates:
            self.fail_creates -= 1
            raise GitHubError('remote unreachable')
        number = 100 + len(self.created)
        issue = f'{repository}#{number}'
        self.created.append({
            'issue': issue, 'number': number, 'request_id': request_id,
            'body': f'{text}\n\n---\n需求提出人（渠道用户）：{author}\n接入请求：{request_id}\n',
            'created_at': datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
            'state': 'open'})
        return issue

    def verify_issue(self, project, issue):
        self.verified.append(issue)
        repo, _, number = issue.rpartition('#')
        if number == '999':
            raise GitHubError('issue not found')
        allowed = {r.casefold() for c in self.projects.values()
                   for r in (c.get('repositories') or [c.get('repo')])}
        if repo.casefold() not in allowed:
            raise GitHubError('unknown issue')

    def created_since(self, project, repo, since):
        self.verify_issue(project, f'{repo}#1')  # authenticated allowlist probe
        return [dict(item, number=item['number']) for item in self.created
                if item['issue'].rsplit('#', 1)[0].casefold() == repo.casefold()
                and item['created_at'] >= since]

    def issue_snapshot(self, project, issue):
        self.verify_issue(project, issue)
        for item in self.created:
            if item['issue'] == issue:
                return {'number': item['number'], 'state': 'open', 'title': '',
                        'body': item['body'], 'created_at': item['created_at'],
                        'updated_at': item['created_at'], 'author': ''}
        number = int(issue.rsplit('#', 1)[1])
        return {'number': number, 'state': 'open', 'title': '', 'body': '',
                'created_at': datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
                'updated_at': None, 'author': ''}


class FakeParentLink:
    """Native parent association fake; ensure() may fail once (uncertain)."""

    def __init__(self, fail_once=0):
        self.children = {}   # parent ref 'owner/repo#n' -> set(child ref)
        self.fail_once = fail_once
        self.calls = []

    def _parent_children(self, parent):
        return self.children.setdefault(parent, set())

    def verify(self, project, child, parent):
        return child in self._parent_children(parent)

    def ensure(self, project, child, parent):
        self.calls.append((child, parent))
        if child in self._parent_children(parent):
            return 'already'
        if self.fail_once:
            self.fail_once -= 1
            from pipeline.parent_link import ParentLinkError
            raise ParentLinkError('remote unreachable')
        self._parent_children(parent).add(child)
        return 'linked'


def make_config(database):
    return {'database': str(database),
            'projects': {'p': {'repo': 'acme/app',
                               'repositories': ['acme/app', 'acme/other'],
                               'gh_config_dir': '/tmp/ghc'}},
            'control_api': {'node_id': NODE, 'host': '127.0.0.1', 'port': 0,
                            'token_env': 'CONTROL_API_TEST_TOKEN',
                            'event_retention': 10000}}


def request(port, method, path, body=None, headers=None, token=TOKEN):
    status, resp_headers, payload = request_full(port, method, path, body, headers, token)
    return status, payload


def request_full(port, method, path, body=None, headers=None, token=TOKEN):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=8)
    hdrs = dict(headers or {})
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


class DshControlFixture(unittest.TestCase):
    """Loopback control API over a temp SQLite store with controllable fakes."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.database = Path(self.tmp.name) / 'db'
        self.store = Store(self.database)
        self.dsh = DshOutcomes(self.store)  # real table; TaskView queries dsh_spec_outcomes
        self.github = FakeGitHub()
        self.parent_link = FakeParentLink()
        self.watch = FakeWatch()
        self._start()

    def _start(self):
        config = make_config(self.database)
        self.environ = {'CONTROL_API_TEST_TOKEN': TOKEN}
        components = {'github': self.github, 'workers': 2, 'parent_link': self.parent_link,
                      'watch': self.watch, 'dsh_outcomes': self.dsh}
        self.server, self.port = start_control_api(config, self.environ, components, self.store)

    def tearDown(self):
        self.server.shutdown()
        self.tmp.cleanup()

    # -- helpers -------------------------------------------------------------

    def create_intake(self, session='dsh-1', repo='acme/app'):
        return request(self.port, 'POST', '/api/v1/intakes',
                       {'channel': 'dsh', 'dsh_session_id': session, 'repo': repo})

    def running_task(self, marker, with_job=False):
        """A DSH task actively running (spec claim or development job)."""
        req = {'channel': 'dsh', 'bot': 'dsh', 'tenant': 'dsh', 'chat': f's-{marker}',
               'message': f'dsh-session:s-{marker}', 'sender': 'dsh', 'project': 'p',
               'text': '需求'}
        task, _ = self.store.begin(req)
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET binding_state='bound',issue=?,repository='acme/app' "
                       'WHERE id=?', (f'acme/app#{200 + marker}', task['id']))
            if with_job:
                db.execute("INSERT INTO jobs(task_id,issue,revision,state) VALUES(?,?,1,'running')",
                           (task['id'], f'acme/app#{200 + marker}'.lower()))
                db.execute("UPDATE tasks SET state='running' WHERE id=?", (task['id'],))
            else:
                db.execute("INSERT INTO spec_claims(task_id,worker,revision) VALUES(?,?,1)",
                           (task['id'], 'w1'))
        return self.store.task(task['id'])
