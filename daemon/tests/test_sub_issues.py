"""Offline #199 tests: durable batches, dependency watcher/gates and
discovery fencing over real Store seams and fake adapters (see
sub_issues_fixtures). GraphQL adapter / HTTP tests live in
test_sub_issues_api.py. No network, no external writes."""
import json
import tempfile
import unittest
from pathlib import Path

from pipeline.core import Store
from pipeline.discovery import Discovery
from pipeline.issue_dependencies import (DependencyWatcher, depends_line,
                                         dependency_problem, extract_marker,
                                         parse_depends_on, refresh_gate,
                                         topo_refs)
from pipeline.sub_issues import (SubIssueBatches, SubIssueError, marker_line,
                                 marker_pending, migrate)

from sub_issues_fixtures import FAKE_CREATED_AT, FakeGitHub, FakeParentLink, PAYLOAD


class SubIssueBatchesTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.store = Store(Path(self.tmp.name) / 'db')
        migrate(self.store)
        self.github = FakeGitHub()
        self.parent_link = FakeParentLink()
        self.github.issues[('acme/app', 42)] = {
            'number': 42, 'title': 'epic', 'body': 'epic body', 'state': 'open',
            'created_at': FAKE_CREATED_AT.format(42), 'author': 'a'}
        self.batches = SubIssueBatches(self.store, self.github,
                                       parent_link=self.parent_link)

    def created_count(self):
        """Created batch issues only — the seeded parent #42 never counts."""
        return sum(len(numbers) for numbers in self.github._created.values())

    # -- canonical parsing / marker ------------------------------------

    def test_parse_and_marker_formats(self):
        numbers, errors = parse_depends_on('```\nDepends-on: #1\n```\n'
                                           'prose #186\nDepends-on: #186, #187\n')
        self.assertEqual((numbers, errors), ([186, 187], []))
        _, errors = parse_depends_on('Depends-on: #186 #187\nDepends-on:\n'
                                     'Depends-on: other/repo#1\n')
        self.assertEqual(len(errors), 3)
        marker = 'abc123'
        self.assertEqual(extract_marker(f'x\n{marker_line(marker)}\n'), marker)
        self.assertIsNone(extract_marker('sub-issue-batch: plain-copy'))
        self.assertNotEqual(marker_line('a'), marker_line('b'))

    def test_topo_cycle(self):
        ordered, error = topo_refs([{'ref': 'x', 'depends_on_refs': ['y']},
                                    {'ref': 'y', 'depends_on_refs': ['x']}])
        self.assertEqual((ordered, bool(error)), ([], True))

    def test_dependency_problem_missing_and_cycle(self):
        # missing dependency: a confirmed 404 is 'missing', never satisfied
        self.assertIn('missing', dependency_problem(
            self.github, 'p0', 'acme/app', 42, [9999]))
        # a cycle behind an otherwise externally confirmed dependency is
        # still a structural problem — a merge proof is not a workaround
        self.github.issues[('acme/app', 200)] = {
            'number': 200, 'title': 'loop-a', 'body': 'Depends-on: #201\n',
            'state': 'open', 'created_at': FAKE_CREATED_AT.format(20), 'author': 'a'}
        self.github.issues[('acme/app', 201)] = {
            'number': 201, 'title': 'loop-b', 'body': 'Depends-on: #200\n',
            'state': 'open', 'created_at': FAKE_CREATED_AT.format(21), 'author': 'a'}
        self.github.merge_externally('acme/app', 201, 5)
        self.assertIn('cycle', dependency_problem(
            self.github, 'p0', 'acme/app', 42, [200]))
        # clear the cycle link so the supposedly-acyclic closure below really
        # is acyclic
        self.github.issues[('acme/app', 201)]['body'] = ''
        # acyclic closure through a merged dependency: no problem reported
        self.github.issues[('acme/app', 202)] = {
            'number': 202, 'title': 'ok', 'body': 'Depends-on: #201\n',
            'state': 'open', 'created_at': FAKE_CREATED_AT.format(22), 'author': 'a'}
        self.assertIsNone(dependency_problem(self.github, 'p0', 'acme/app', 42, [202]))

    # -- normal batch path ------------------------------------------------

    def test_chain_publish_admits_tasks_in_topo_order(self):
        status, body, replayed = self.batches.submit('acme', 'app', 42, PAYLOAD,
                                                     'k1', 'node')
        self.assertEqual((status, replayed), (201, False))
        created = {item['ref']: item for item in body['created']}
        self.assertEqual(sorted(created), ['a', 'b', 'c'])
        numbers = {ref: item['issue']['number'] for ref, item in created.items()}
        self.assertLess(numbers['a'], numbers['b'])
        self.assertLess(numbers['b'], numbers['c'])
        self.assertIn(f'Depends-on: #{numbers["a"]}',
                      self.github.issue_brief(None, f'acme/app#{numbers["b"]}')['body'].splitlines())
        self.assertEqual(len(self.parent_link.calls), 3)
        # admission: one canonical dsh bound task per child, gate only where
        # declared deps exist, published BEFORE any discovery could queue it
        tasks = {}
        with self.store.connection() as db:
            for row in db.execute('SELECT id,issue,channel,binding_state,state FROM tasks'):
                tasks[row['issue']] = dict(row)
        self.assertEqual(len(tasks), 3)
        for ref, item in created.items():
            row = tasks[f'acme/app#{numbers[ref]}']
            self.assertEqual((row['channel'], row['binding_state'], row['state']),
                             ('dsh', 'bound', 'spec'))
        with self.store.connection() as db:
            gates = {row['task_id'] for row in db.execute('SELECT task_id FROM dependency_gates')}
        self.assertEqual(len(gates), 2)  # b and c
        for ref in ('a', 'b', 'c'):
            self.assertIn('<!-- sub-issue-batch: ',
                          self.github.issue_brief(None, f'acme/app#{numbers[ref]}')['body'])

    def test_create_failure_replay_settles_via_marker_readback(self):
        self.github.fail_next_create_after_effect = True
        status, body, _ = self.batches.submit('acme', 'app', 42, PAYLOAD, 'k2', 'node')
        self.assertEqual(status, 202)
        pending = {item['ref']: item['reason'] for item in body['pending_verification']}
        self.assertEqual(pending['a'], 'github_timeout')
        # first_number comes from the fake CREATED inventory (>100), never the
        # seeded parent #42 that sits in the whole-issue dictionary
        first_number = min(self.github._created.get('acme/app', []))
        status, body, replayed = self.batches.submit('acme', 'app', 42, PAYLOAD, 'k2', 'node')
        self.assertTrue(replayed)
        created = {item['ref']: item for item in body['created']}
        self.assertEqual(created['a']['issue']['number'], first_number)
        self.assertEqual(self.created_count(), 3)  # exactly one create per ref
        self.assertEqual(status, 201)

    def test_link_failure_replay_is_read_only(self):
        self.parent_link.fail_next_link_after_effect = True
        status, body, _ = self.batches.submit('acme', 'app', 42, PAYLOAD, 'k3', 'node')
        self.assertEqual(status, 202)
        writes = len(self.parent_link.calls)
        reads = self.github.reads
        status, body, _ = self.batches.submit('acme', 'app', 42, PAYLOAD, 'k3', 'node')
        self.assertEqual(len(self.parent_link.calls), writes)  # no repeat write
        self.assertGreater(self.github.reads, reads)  # read-only verify only
        self.assertEqual(status, 201)

    def test_terminal_replay_performs_no_github_read(self):
        self.batches.submit('acme', 'app', 42, PAYLOAD, 'k4', 'node')
        reads = self.github.reads
        status, body, replayed = self.batches.submit('acme', 'app', 42, PAYLOAD, 'k4', 'node')
        self.assertTrue(replayed)
        self.assertEqual(status, 201)
        self.assertEqual(self.github.reads, reads)

    def test_replay_scope_and_conflicts(self):
        self.batches.submit('acme', 'app', 42, PAYLOAD, 'k5', 'node')
        with self.assertRaises(SubIssueError) as ctx:
            self.batches.submit('acme', 'app', 42, {'items': [{'ref': 'a', 'title': 'x'}]},
                                'k5', 'node')
        self.assertEqual(ctx.exception.status, 409)
        with self.assertRaises(SubIssueError) as ctx:
            self.batches.submit('acme', 'app', 43, PAYLOAD, 'k5', 'node')
        self.assertEqual(ctx.exception.status, 409)
        # a different client scope is a distinct batch; it must not touch
        # the first node's durable rows
        status2, body2, replayed2 = self.batches.submit('acme', 'app', 42, PAYLOAD,
                                                        'k5', 'other-node')
        self.assertEqual((status2, replayed2), (201, False))
        self.assertEqual(len(self.parent_link.calls), 6)  # two independent scopes

    def test_validation_before_any_write(self):
        cases = [
            ({'items': [{'ref': 'a', 'title': 'x'}, {'ref': 'a', 'title': 'dup'}]}, 400),
            ({'items': [{'ref': 'a', 'title': 'x', 'depends_on_refs': ['nope']}]}, 409),
            ({'items': [{'ref': 'a', 'title': 'x', 'body': 'Depends-on: #1 #2'}]}, 400),
            ({'items': [{'ref': 'a', 'title': 'x', 'body': 5}]}, 400),
        ]
        for payload, expected in cases:
            with self.assertRaises(SubIssueError) as ctx:
                self.batches.submit('acme', 'app', 42, payload, f'kv-{expected}-{payload}', 'node')
            self.assertEqual(ctx.exception.status, expected)
        self.assertEqual((self.github.create_attempts, self.github.reads), (0, 0))

    def test_repo_scope_and_parent_before_remote_writes(self):
        self.github.projects['q'] = {'identity': 'bot', 'repositories': ['acme/app']}
        with self.assertRaises(SubIssueError) as ctx:
            self.batches.submit('acme', 'app', 42, PAYLOAD, 'k-scope', 'node')
        self.assertEqual(ctx.exception.status, 409)  # ambiguous overlap rejected
        self.assertEqual(self.github.reads, 0)
        self.batches = SubIssueBatches(self.store, FakeGitHub(), parent_link=self.parent_link)
        with self.assertRaises(SubIssueError) as ctx:
            self.batches.submit('acme', 'app', 999, PAYLOAD, 'k-404', 'node')
        self.assertEqual(ctx.exception.status, 404)
        self.assertEqual((self.github.create_attempts, self.github.reads), (0, 0))

    def test_out_of_order_canonical_batch_and_marker_fencing(self):
        # a real pre-existing dependency: direct numeric deps are verified to
        # exist in the canonical repo before staging
        self.github.issues[('acme/app', 186)] = {
            'number': 186, 'title': 'ext', 'body': '', 'state': 'open',
            'created_at': FAKE_CREATED_AT.format(19), 'author': 'a'}
        payload = {'items': [
            {'ref': 'z', 'title': 'z', 'depends_on': [186],
             'depends_on_refs': ['y']},
            {'ref': 'y', 'title': 'y', 'depends_on': [186]},
        ]}
        status, body, _ = self.batches.submit('acme', 'app', 42, payload, 'k-order', 'node')
        self.assertEqual(status, 201)
        numbers = {item['ref']: item['issue']['number'] for item in body['created']}
        self.assertLess(numbers['y'], numbers['z'])
        z_body = self.github.issue_brief(None, f'acme/app#{numbers["z"]}')['body']
        found, errors = parse_depends_on(z_body)
        self.assertEqual((errors, sorted(found)),
                         ([], sorted([186, numbers['y']])))
        # markers differ per batch/ref and are unique on GitHub
        markers = set()
        for item in self.batches._items(self.batches._batch_row('node', 'k-order')['id']):
            markers.add(item['marker'])
        self.assertEqual(len(markers), 2)

    def test_marker_pending_scoping(self):
        self.batches.submit('acme', 'app', 42, PAYLOAD, 'k-mark', 'node')
        row = self.batches._batch_row('node', 'k-mark')
        item = self.batches._items(row['id'])[0]
        self.assertFalse(marker_pending(self.store, item['marker'], 'acme/app'))
        # unpublished item blocks discovery for the same repo only
        self.batches._update_item(item['id'], phase='linked')
        self.assertTrue(marker_pending(self.store, item['marker'], 'acme/app'))
        self.assertFalse(marker_pending(self.store, item['marker'], 'other/repo'))
        self.assertFalse(marker_pending(self.store, 'copied-unknown-marker', 'acme/app'))


class GateSchedulingTest(unittest.TestCase):
    _task_seq = 0

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.store = Store(Path(self.tmp.name) / 'db')
        migrate(self.store)
        self.github = FakeGitHub()
        self.watcher = DependencyWatcher(self.store, self.github)

    def insert_task(self, issue='acme/app#7', deps=None, error=None):
        GateSchedulingTest._task_seq += 1
        request = f'req-{issue}-{GateSchedulingTest._task_seq}'
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,
                requester,initiator,project,request_text,issue,repository,state,binding_state)
                VALUES('dsh','dsh','node','sub-issues',?,'','github','p0','text',?,?,'spec','bound')''',
                             (request, issue, issue.rsplit('#', 1)[0]))
            task_id = cur.lastrowid
            body = ''
            if deps:
                body = depends_line(deps)
            if error:
                body = error
            refresh_gate(db, task_id, body)
            db.execute('COMMIT')
        return task_id

    def set_evidence(self, issue_number, mode, pr=77):
        if mode == 'merged':
            self.github.merge_externally('acme/app', issue_number, pr)
        elif mode == 'closed':
            self.github.close_without_merge('acme/app', issue_number)
        elif mode == 'open':
            self.github.reopen('acme/app', issue_number)

    def test_gate_blocks_spec_and_survives_body_edit(self):
        dep = self.insert_task(deps=[186])
        self.assertIsNone(self.store.claim_spec('w1'))
        # body edit moves the task (revision bump, still spec); gate persists
        self.store.append_reply(dep, 'm1', 'user', 'edit')
        self.assertIsNone(self.store.claim_spec('w1'))
        with self.store.connection() as db:
            gate = db.execute('SELECT * FROM dependency_gates WHERE task_id=?', (dep,)).fetchone()
        self.assertEqual(gate['woken'], 0)

    def test_wake_requires_spec_then_normal_ready_creates_job(self):
        self.github.create_raw_issue('p0', 'acme/app', 'dep', 'x')
        dep_number = 100
        task_id = self.insert_task(deps=[dep_number])
        # open → no wake
        self.assertEqual(self.watcher.tick(), 0)
        # closed without merge proof → no wake
        self.github.close_without_merge('acme/app', dep_number)
        self.assertEqual(self.watcher.tick(), 0)
        # unmerged PR closer → no wake
        self.github.close_by_unmerged_pr('acme/app', dep_number, 78)
        self.assertEqual(self.watcher.tick(), 0)
        # external confirmed merge → exactly one wake, no development job
        self.github.merge_externally('acme/app', dep_number, 77)
        self.assertEqual(self.watcher.tick(), 1)
        self.assertEqual(self.watcher.tick(), 0)
        self.assertEqual(DependencyWatcher(self.store, self.github).tick(), 0)  # restart
        with self.store.connection() as db:
            jobs = db.execute('SELECT * FROM jobs WHERE task_id=?', (task_id,)).fetchall()
            gate = db.execute('SELECT woken FROM dependency_gates WHERE task_id=?',
                              (task_id,)).fetchone()
        self.assertEqual((jobs, gate['woken']), ([], 1))
        # normal path: Spec first, then Store.ready (development claim only
        # after finish_spec, exactly as the real worker does)
        spec = self.store.claim_spec('spec-1')
        self.assertIsNotNone(spec)
        revision = self.store.task(task_id)['revision']
        self.store.ready(task_id, 'contract-text', revision)
        self.store.finish_spec(task_id, 'spec-1', revision)
        job = self.store.claim('dev-1', 2)
        self.assertIsNotNone(job)

    def test_missing_and_malformed_dependencies_hold(self):
        missing = self.insert_task(deps=[9999])
        malformed = self.insert_task(error='Depends-on: #1 #2')
        for _ in range(3):
            self.assertEqual(self.watcher.tick(), 0)
        self.assertTrue(self.store.has_active_gate(malformed))
        self.assertIsNone(self.store.claim_spec('w1'))
        self.assertTrue(self.store.has_active_gate(missing))

    def test_stale_gate_reset_on_changed_declaration(self):
        self.github.create_raw_issue('p0', 'acme/app', 'dep1', 'x')
        task_id = self.insert_task(deps=[100])
        self.github.merge_externally('acme/app', 100, 9)
        self.assertEqual(self.watcher.tick(), 1)
        # a body edit changes the declaration: prior wake must not fake completion
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            refresh_gate(db, task_id, depends_line([100, 555]))
            db.execute('COMMIT')
        self.assertTrue(self.store.has_active_gate(task_id))
        self.assertIsNone(self.store.claim_spec('w1'))
        # removing the declaration clears the gate entirely
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            refresh_gate(db, task_id, 'no deps here')
            db.execute('COMMIT')
        self.assertFalse(self.store.has_active_gate(task_id))
        self.assertIsNotNone(self.store.claim_spec('w1'))

    def test_watcher_uses_exact_task_project(self):
        self.github.projects['p1'] = {'identity': 'bot', 'repositories': ['acme/app']}
        self.github.create_raw_issue('p0', 'acme/app', 'dep', 'x')
        task_id = self.insert_task(deps=[100])
        # a task whose own project does not declare the repo is never woken,
        # even though another project (p1) declares the same repo
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,
                requester,initiator,project,request_text,issue,repository,state,binding_state)
                VALUES('dsh','dsh','node','sub-issues','rq-other','','github','pX','text',
                        'acme/app#100','acme/app','spec','bound')''')
            foreign = cur.lastrowid
            refresh_gate(db, foreign, depends_line([100]))
            db.execute('COMMIT')
        self.github.merge_externally('acme/app', 100, 5)
        # task project is p0: p1 (same repo) must not be consulted; wake uses p0
        self.assertEqual(self.watcher.tick(), 1)
        self.assertTrue(self.store.has_active_gate(foreign))


class GateRefreshViaWatchTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.store = Store(Path(self.tmp.name) / 'db')
        from pipeline.issue_watch import IssueWatch
        self.github = FakeGitHub()
        self.watch = IssueWatch(self.store, self.github,
                                {'p0': {'identity': 'bot'}})

    def seed_task(self):
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,
                requester,initiator,project,request_text,issue,repository,state,binding_state)
                VALUES('dsh','dsh','node','sub-issues','rq','','github','p0','text',
                        'acme/app#7','acme/app','spec','bound')''')
            db.execute('COMMIT')
            return cur.lastrowid

    def test_initialize_and_edit_refresh_gate(self):
        task_id = self.seed_task()
        self.github.issues[('acme/app', 7)] = {
            'number': 7, 'title': 't', 'body': 'work', 'state': 'open',
            'created_at': '2026-03-01T00:00:00Z', 'author': 'a'}
        self.watch.initialize(task_id, {'state': 'open', 'title': 't', 'body': 'work',
                                        'comments': []})
        self.assertFalse(self.store.has_active_gate(task_id))
        # edit adds a declaration: gate appears in the snapshot transaction
        encoded = json.dumps({'state': 'open', 'title': 't',
                              'body': 'work\nDepends-on: #186\n', 'comments': []},
                             ensure_ascii=False)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            from pipeline.issue_watch import apply_snapshot
            self.assertEqual(apply_snapshot(db, task_id, encoded), 'changed')
            db.execute('COMMIT')
        self.assertTrue(self.store.has_active_gate(task_id))
        # edit removes it: gate cleared
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            encoded = json.dumps({'state': 'open', 'title': 't', 'body': 'work',
                                  'comments': []})
            apply_snapshot(db, task_id, encoded)
            db.execute('COMMIT')
        self.assertFalse(self.store.has_active_gate(task_id))
        # gated thread-less dsh tasks are watched too
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            refresh_gate(db, task_id, depends_line([186]))
            db.execute('COMMIT')
        self.assertIn(task_id, self.watch.active())


class DiscoveryFencingTest(unittest.TestCase):
    def test_marker_fencing_and_gate_at_admission(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        store = Store(Path(tmp.name) / 'db')
        migrate(store)
        github = FakeGitHub()

        class RouteGitHub(FakeGitHub):
            def issue_snapshot(self, project, issue):
                repo, number = issue.rsplit('#', 1)
                item = dict(self.issues[(repo.casefold(), int(number))])
                item['comments'] = []
                return item

        rg = RouteGitHub()
        marker = 'cafe01'
        # Stage the durable batch reservation BEFORE the remote create: the
        # exact marker row is what fences discovery (an unknown marker never
        # blanket-blocks).
        batches = SubIssueBatches(store, rg, parent_link=FakeParentLink())
        with store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('''INSERT INTO sub_issue_batches(client_id,idempotency_key,project,repo,
                parent,payload_hash,payload,started_at,updated_at)
                VALUES('node','k','p0','acme/app','acme/app#42','h','{}',
                       '2026-03-01T00:00:00Z',0)''')
            db.execute('''INSERT INTO sub_issue_items(batch_id,ref,title,body,depends_on,
                depends_on_refs,marker,phase) VALUES(?,?,?,?,?,?,?, 'creating')''',
                       (cur.lastrowid, 'r', 'child', '', '[]', '[]', marker))
            db.execute('COMMIT')
        rg.create_raw_issue('p0', 'acme/app', 'child', 'body\n' + marker_line(marker))
        channel = type('C', (), {'send_root': lambda *a: 'r',
                                 'create_thread': lambda *a: ('r', 't')})()
        route = {'project': 'p0', 'repo': 'acme/app', 'bot': 'b', 'tenant': 't', 'chat': 'g'}
        discovery = Discovery(store, rg, channel, [route],
                              clock=lambda: '2026-03-01T00:00:00Z')
        discovery.scan(route)
        self.assertIsNone(discovery.admit_one())  # unpublished marker: held
        with store.connection() as db:
            self.assertEqual(db.execute('SELECT COUNT(*) c FROM tasks').fetchone()['c'], 0)
        # still fenced while linked-but-unpublished
        with store.connection() as db:
            db.execute("UPDATE sub_issue_items SET phase='linked' WHERE marker=?", (marker,))
        self.assertIsNone(discovery.admit_one())  # still fenced before publish
        with store.connection() as db:
            db.execute("UPDATE sub_issue_items SET phase='published' WHERE marker=?", (marker,))
        # unknown foreign marker never blocks unrelated work
        rg.create_raw_issue('p0', 'acme/app', 'plain', 'plain body\n<!-- sub-issue-batch: foreign -->')
        discovery.scan(route)
        task = discovery.admit_one()
        self.assertIsNotNone(task)
        self.assertEqual(task['state'], 'spec')  # dependency-free: normal flow


if __name__ == '__main__':
    unittest.main()
