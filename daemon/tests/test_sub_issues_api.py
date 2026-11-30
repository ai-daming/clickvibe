"""Offline #199 GraphQL adapter and ControlServer HTTP tests (#199 split).

The GraphQL fake serves pages only for graph reads (query=... args), with
one paging cursor per invocation; every other gh call is the authenticated
identity probe ('bot'). Node kinds are the EXACT GraphQL __typename strings
'ClosedEvent'/'ReopenedEvent' — never the enum-uppercase itemTypes."""
import json
import subprocess
import tempfile
import unittest
from pathlib import Path

from pipeline.core import Store
from pipeline.github import GitHub, GitHubError
from pipeline.issue_dependencies import merged_evidence

from sub_issues_fixtures import (TOKEN, FakeGitHub, FakeParentLink,
                                 PAYLOAD, make_config, request)


class GraphQLAdapterTest(unittest.TestCase):
    @staticmethod
    def page(issue_number, state, nodes, has_next=False, cursor=None,
             repo='acme/app'):
        return json.dumps({'data': {'repository': {'nameWithOwner': repo, 'issue': {
            'number': issue_number, 'state': state,
            'timelineItems': {'nodes': nodes,
                              'pageInfo': {'hasNextPage': has_next,
                                           'endCursor': cursor}}}}}})

    @staticmethod
    def fake_gh(pages, calls):
        """Scripted gh runner: 'bot' for the identity probe; pages only for
        graph reads, restarting per invocation (cursor arg present → rewind
        page of the CURRENT invocation)."""
        def runner(cmd, **kwargs):
            if not any(str(part).startswith('query=') for part in cmd):
                return subprocess.CompletedProcess(cmd, 0, stdout='bot', stderr='')
            calls.append(list(cmd))
            index = 1 if any(str(part).startswith('cursor=') for part in cmd) else 0
            return subprocess.CompletedProcess(
                cmd, 0, stdout=pages[min(index, len(pages) - 1)], stderr='')
        return runner

    def test_pagination_cursor_and_reopen_reset(self):
        pages = [
            self.page(7, 'CLOSED', [
                {'__typename': 'ClosedEvent',
                 'closer': {'__typename': 'PullRequest', 'number': 5, 'merged': True,
                            'repository': {'nameWithOwner': 'acme/app'}}},
                {'__typename': 'ReopenedEvent'},
            ], has_next=True, cursor='c1'),
            self.page(7, 'CLOSED', [
                {'__typename': 'ClosedEvent',
                 'closer': {'__typename': 'PullRequest', 'number': 9, 'merged': True,
                            'repository': {'nameWithOwner': 'acme/app'}}},
                {'__typename': 'ClosedEvent', 'closer': None},
            ]),
        ]
        calls = []
        github = GitHub({'p': {'identity': 'bot', 'repo': 'acme/app',
                               'gh_config_dir': '/tmp/gh-test'}},
                        runner=self.fake_gh(pages, calls))
        result = github.issue_closed_events('p', 'acme/app', 7)
        self.assertEqual(len(calls), 2)  # exactly one rewind for this invocation
        self.assertIn('cursor=c1', calls[1])
        self.assertIn('number=7', calls[0])
        self.assertIn('nameWithOwner', calls[0][next(i for i, c in enumerate(calls[0])
                                                     if 'query=' in c)])
        # reopen reset: only the second closure survives; the unmerged closer
        # and the PR-less closure are reported faithfully
        self.assertEqual(result['state'], 'CLOSED')
        self.assertEqual([c['number'] if c else None for c in result['closers']],
                         [9, None])
        # second independent invocation pages from the start again
        self.assertEqual(merged_evidence(github, 'p', 'acme/app', 7), 'merged')
        self.assertEqual(len(calls), 4)

    def test_validation_and_transport_errors(self):
        bad_repo = self.page(7, 'CLOSED', [
            {'__typename': 'ClosedEvent',
             'closer': {'__typename': 'PullRequest', 'number': 5, 'merged': True,
                        'repository': {'nameWithOwner': 'other/repo'}}}], repo='acme/app')
        calls = []
        github = GitHub({'p': {'identity': 'bot', 'repo': 'acme/app',
                               'gh_config_dir': '/tmp/gh-test'}},
                        runner=self.fake_gh([bad_repo], calls))
        # cross-repo closer: identity mismatch is never a positive proof
        self.assertEqual(merged_evidence(github, 'p', 'acme/app', 7), 'closed_no_merge')
        errors = json.dumps({'data': None, 'errors': [{'type': 'NOT_FOUND'}]})
        github = GitHub({'p': {'identity': 'bot', 'repo': 'acme/app',
                               'gh_config_dir': '/tmp/gh-test'}},
                        runner=self.fake_gh([errors], calls))
        with self.assertRaises(GitHubError):
            github.issue_closed_events('p', 'acme/app', 7)
        github = GitHub({'p': {'identity': 'bot', 'repo': 'acme/app',
                               'gh_config_dir': '/tmp/gh-test'}},
                        runner=lambda cmd, **kw: (_ for _ in ()).throw(
                            subprocess.TimeoutExpired(cmd, 30)))
        self.assertEqual(merged_evidence(github, 'p', 'acme/app', 7), 'unknown')


# -- authenticated ControlServer HTTP ------------------------------------------

class HttpApiTest(unittest.TestCase):
    def setUp(self):
        from pipeline.api import start_control_api
        self.tmp = tempfile.TemporaryDirectory()
        self.database = Path(self.tmp.name) / 'db'
        self.store = Store(self.database)
        self.github = FakeGitHub()
        self.github.issues[('acme/app', 42)] = {
            'number': 42, 'title': 'epic', 'body': 'epic body', 'state': 'open',
            'created_at': '2026-03-01T00:00:00Z', 'author': 'a'}
        self.parent_link = FakeParentLink()
        self.environ = {'CONTROL_API_TEST_TOKEN': TOKEN}
        components = {'github': self.github, 'workers': 4,
                      'parent_link': self.parent_link}
        server, port = start_control_api(make_config(self.database),
                                         self.environ, components, self.store)
        self.server, self.port = server, port
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.tmp.cleanup)

    def test_batch_contract_replay_and_scope(self):
        path = '/api/v1/issues/acme/app/42/sub-issues/batch'
        status, headers, body = request(self.port, 'POST', path, PAYLOAD,
                                        headers={'Idempotency-Key': 'http-1'})
        self.assertEqual(status, 201)
        self.assertIsNone(headers.get('Idempotent-Replay'))
        self.assertEqual(body['parent_issue']['number'], 42)
        created = {item['ref']: item for item in body['created']}
        self.assertEqual(sorted(created), ['a', 'b', 'c'])
        self.assertNotIn('pending_verification', body)
        status, headers, body2 = request(self.port, 'POST', path, PAYLOAD,
                                         headers={'Idempotency-Key': 'http-1'})
        self.assertEqual((status, headers.get('Idempotent-Replay')), (201, 'true'))
        self.assertEqual(body2, body)
        status, _, body3 = request(self.port, 'POST', path, {'items': []},
                                   headers={'Idempotency-Key': 'http-1'})
        self.assertEqual(status, 409)
        # exact repo reject before remote writes
        reads = self.github.reads
        status, _, _ = request(self.port, 'POST', '/api/v1/issues/other/repo/1/sub-issues/batch',
                               PAYLOAD, headers={'Idempotency-Key': 'http-x'})
        self.assertEqual(status, 404)
        self.assertEqual(self.github.reads, reads)
        # unauthorized
        status, _, _ = request(self.port, 'POST', path, PAYLOAD, token=None,
                               headers={'Idempotency-Key': 'http-u'})
        self.assertEqual(status, 401)

    def test_batch_partial_202_then_replay(self):
        self.github.fail_next_create_after_effect = True
        path = '/api/v1/issues/acme/app/42/sub-issues/batch'
        status, _, body = request(self.port, 'POST', path, PAYLOAD,
                                  headers={'Idempotency-Key': 'http-2'})
        self.assertEqual(status, 202)
        self.assertIn('pending_verification', body)
        status, _, body = request(self.port, 'POST', path, PAYLOAD,
                                  headers={'Idempotency-Key': 'http-2'})
        self.assertEqual(status, 201)
        # seeded parent #42 is never counted as a created batch issue
        created = sum(len(numbers) for numbers in self.github._created.values())
        self.assertEqual(created, 3)

    def test_admission_failure_202_then_replay(self):
        # A real (non-TEMP) SQLite trigger aborts ONLY the local task INSERT
        # whose request_text is the brief title 'Admission failure' — remote
        # writes are unaffected.
        with self.store.connection() as db:
            db.execute("CREATE TRIGGER admit_fail BEFORE INSERT ON tasks "
                       "WHEN NEW.request_text='Admission failure' "
                       "BEGIN SELECT RAISE(ABORT, 'admission blocked'); END")
        single = {'items': [{'ref': 's', 'title': 'Admission failure',
                             'body': 'one'}]}
        path = '/api/v1/issues/acme/app/42/sub-issues/batch'
        status, _, body = request(self.port, 'POST', path, single,
                                  headers={'Idempotency-Key': 'http-admit'})
        self.assertEqual(status, 202)
        pending = body['pending_verification']
        self.assertEqual([p['ref'] for p in pending], ['s'])
        self.assertEqual(pending[0]['reason'], 'depends_on_unverified')
        # confirmed remote work is NOT repeated: one create + one association
        self.assertEqual(sum(len(v) for v in self.github._created.values()), 1)
        self.assertEqual(len(self.parent_link.calls), 1)
        with self.store.connection() as db:
            phase, reason = db.execute(
                'SELECT phase, reason FROM sub_issue_items').fetchone()
        self.assertEqual((phase, reason), ('linked', 'depends_on_unverified'))
        # transient local fault cleared: exact same key + payload replays the
        # LOCAL work only — same single write counts, one ready local task
        with self.store.connection() as db:
            db.execute('DROP TRIGGER admit_fail')
        status, headers, body = request(self.port, 'POST', path, single,
                                        headers={'Idempotency-Key': 'http-admit'})
        self.assertEqual((status, headers.get('Idempotent-Replay')), (201, 'true'))
        self.assertNotIn('pending_verification', body)
        self.assertEqual(len(body['created']), 1)
        self.assertEqual(sum(len(v) for v in self.github._created.values()), 1)
        self.assertEqual(len(self.parent_link.calls), 1)
        with self.store.connection() as db:
            tasks = db.execute("SELECT id, state, binding_state FROM tasks "
                               "WHERE channel='dsh' AND chat='sub-issues'").fetchall()
        self.assertEqual(len(tasks), 1)
        self.assertEqual((tasks[0]['state'], tasks[0]['binding_state']),
                         ('spec', 'bound'))

    def test_tree_endpoint(self):
        status, _, body = request(self.port, 'POST',
                                  '/api/v1/issues/acme/app/42/sub-issues/batch',
                                  PAYLOAD, headers={'Idempotency-Key': 'http-tree'})
        self.assertEqual(status, 201)
        numbers = {item['ref']: item['issue']['number'] for item in body['created']}
        # externally confirmed merge WITHOUT a local task: status merged, task null
        external = self.github.create_raw_issue('p', 'acme/app', 'ext', 'x')
        ext_number = int(external.rsplit('#', 1)[1])
        self.github.merge_externally('acme/app', ext_number, 11)
        self.parent_link.children['acme/app#42'] = [f'acme/app#{n}'
                                                    for n in numbers.values()]
        self.parent_link.children['acme/app#42'].append(external)
        status, _, tree = request(self.port, 'GET', '/api/v1/issues/acme/app/42/tree')
        self.assertEqual(status, 200)
        self.assertEqual(tree['issue']['number'], 42)
        entries = {entry['issue']['number']: entry for entry in tree['children']}
        self.assertEqual(entries[ext_number]['status'], 'merged')
        self.assertIsNone(entries[ext_number]['task'])
        self.assertEqual(entries[numbers['a']]['status'], 'spec')
        self.assertEqual(entries[numbers['b']]['depends_on'], [numbers['a']])
        self.assertIsNotNone(entries[numbers['b']]['task'])
        self.assertEqual(entries[numbers['b']]['status'], 'waiting_dependency')
        summary = tree['summary']
        self.assertEqual((summary['children'], summary['merged'], summary['waiting']),
                         (4, 1, 2))
        # malformed declaration surfaces as a diagnostic, siblings survive
        bad_ref = self.github.create_raw_issue('p', 'acme/app', 'bad',
                                               'x\nDepends-on: #1 #2\n')
        bad_number = int(bad_ref.rsplit('#', 1)[1])
        self.parent_link.children['acme/app#42'].append(bad_ref)
        status, _, tree = request(self.port, 'GET', '/api/v1/issues/acme/app/42/tree')
        bad = [entry for entry in tree['children']
               if entry['issue']['number'] == bad_number][0]
        self.assertIn('dependency_error', bad)
        self.assertEqual(len(tree['children']), 5)  # siblings never hidden
        # unknown repo: 404 without remote writes
        reads = self.github.reads
        status, _, _ = request(self.port, 'GET', '/api/v1/issues/other/repo/1/tree')
        self.assertEqual(status, 404)
        self.assertEqual(self.github.reads, reads)


if __name__ == '__main__':
    unittest.main()
