"""Shared offline fixtures for the #199 sub-issue test split.

FakeGitHub / FakeParentLink model the exact adapter seams (case-insensitive
repo keys both on creation and on read), plus the ControlServer HTTP helpers.
No network, no external writes."""
import http.client
import json

from pipeline.parent_link import ParentLinkError

TOKEN = 'sekret-token'
NODE = 'test-node'

# Far-future stamp: every created issue sorts after any real batch started_at
# so replay marker readback always observes the durable create.
FAKE_CREATED_AT = '2999-01-01T00:00:{:02d}Z'


class FakeGitHub:
    """Project GitHub fake over the exact adapter seam, with attempt counters
    and deterministic failure injection. Issue dictionary repo keys are
    casefolded: requests like 'Acme/App' hit the same inventory as
    'acme/app' for creation and reads alike."""

    def __init__(self, repos=('acme/app',), identity='bot'):
        self.projects = {f'p{i}': {'identity': identity, 'repositories': [repo]}
                         for i, repo in enumerate(repos)}
        self._repo_by_project = {f'p{i}': repo for i, repo in enumerate(repos)}
        self.issues = {}  # {(repo.casefold(), number): dict}
        self._next_number = 100
        self._created = {}  # {repo.casefold(): [number, ...]} created inventory
        self.fail_next_create_after_effect = False
        self.create_attempts = 0
        self.reads = 0
        self._closers = {}

    def _closers_init(self):
        if not hasattr(self, '_closers'):
            self._closers = {}

    def project_of(self, repo):
        for project, allowed in self._repo_by_project.items():
            if allowed.casefold() == repo.casefold():
                return project
        return None

    def create_raw_issue(self, project, repo, title, body):
        self.create_attempts += 1
        number = self._next_number
        self._next_number += 1
        self.issues[(repo.casefold(), number)] = {
            'number': number, 'title': title, 'body': body, 'state': 'open',
            'created_at': FAKE_CREATED_AT.format(number % 60), 'author': 'bot'}
        self._created.setdefault(repo.casefold(), []).append(number)
        if self.fail_next_create_after_effect:
            self.fail_next_create_after_effect = False
            raise ParentLinkError('connection reset after create')
        return f'{repo}#{number}'

    def verify_issue(self, project, issue):
        self.reads += 1
        repo, number = issue.rsplit('#', 1)
        if (repo.casefold(), int(number)) not in self.issues:
            raise ParentLinkError('HTTP 404: repository or issue 不存在')

    def issue_brief(self, project, issue):
        self.reads += 1
        repo, number = issue.rsplit('#', 1)
        item = self.issues.get((repo.casefold(), int(number)))
        if item is None:
            raise ParentLinkError('HTTP 404: issue 不存在')
        return dict(item)

    def issue_snapshot(self, project, issue):
        brief = dict(self.issue_brief(project, issue))
        brief['comments'] = []
        return brief

    def created_since(self, project, repo, since):
        self.reads += 1
        key = repo.casefold()
        return [dict(self.issues[(key, n)]) for n in self._created.get(key, [])
                if self.issues[(key, n)]['created_at'] >= since]

    def issue_closed_events(self, project, repo, number):
        self.reads += 1
        item = self.issues.get((repo.casefold(), number))
        if item is None:
            raise ParentLinkError('HTTP 404: issue 不存在')
        return {'state': item['state'].upper(), 'closers': self._closers.get(number, [])}

    # fixtures

    def merge_externally(self, repo, number, pr, cross_repo=None):
        self._closers_init()
        self.issues[(repo.casefold(), number)]['state'] = 'closed'
        self._closers[number] = [{'number': pr, 'merged': True,
                                  'repository': {'nameWithOwner': cross_repo or repo}}]

    def close_without_merge(self, repo, number):
        self._closers_init()
        self.issues[(repo.casefold(), number)]['state'] = 'closed'
        self._closers[number] = []

    def close_by_unmerged_pr(self, repo, number, pr):
        self._closers_init()
        self.issues[(repo.casefold(), number)]['state'] = 'closed'
        self._closers[number] = [{'number': pr, 'merged': False,
                                  'repository': {'nameWithOwner': repo}}]

    def reopen(self, repo, number):
        self._closers_init()
        self.issues[(repo.casefold(), number)]['state'] = 'open'
        self._closers[number] = []


class FakeParentLink:
    def __init__(self):
        self.children = {}  # parent keys casefolded: 'owner/repo#n'
        self.calls = []
        self.fail_next_link_after_effect = False

    def sub_issues(self, project, parent_repo, parent_number):
        # case-insensitive parent dictionary lookup
        return [{'repo': 'acme/app', 'number': int(child.rsplit('#', 1)[1])}
                for child in self.children.get(f'{parent_repo}#{parent_number}'.casefold(), [])]

    def verify(self, project, child, parent):
        return child in self.children.get(parent.casefold(), [])

    def ensure(self, project, child, parent):
        if self.verify(project, child, parent):
            return 'already'
        self.calls.append((child, parent))
        self.children.setdefault(parent.casefold(), []).append(child)
        if self.fail_next_link_after_effect:
            self.fail_next_link_after_effect = False
            raise ParentLinkError('connection reset after link')
        return 'linked'


PAYLOAD = {'items': [
    {'ref': 'a', 'title': 'task a', 'body': 'do a'},
    {'ref': 'b', 'title': 'task b', 'depends_on_refs': ['a']},
    {'ref': 'c', 'title': 'task c', 'depends_on_refs': ['b']},
]}


def make_config(database):
    return {'database': str(database),
            'projects': {'p': {'repo': 'acme/app'}},
            'control_api': {'node_id': NODE, 'host': '127.0.0.1', 'port': 0,
                            'token_env': 'CONTROL_API_TEST_TOKEN',
                            'event_retention': 10000}}


def request(port, method, path, body=None, token=TOKEN, headers=None):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=8)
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
