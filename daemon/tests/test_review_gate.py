"""Wave review gate tests (#198): real git + mock pi reviewer/worker, no
network.

Covers: deterministic APPROVE with durable gate/report/review_reports rows
and a tracked real test actually executed in the detached exact-head
checkout; self-claimed test evidence with no tracked target can NEVER
approve; defect routing to exactly one owner chunk with a forward-only
repair commit descended from the adopted candidate; malformed review
evidence hold; unroutable finding hold without spawning sessions; the
MAX_ROUNDS convention (max review calls per wave incl first ⇒ max-1
hotfixes) ending blocked with full history; stale gate row (head move /
contract drift) never skips the gate; frozen-context drift; daemon-path
task/job identity strictness.
"""
import json
import os
import sqlite3
import unittest
from pathlib import Path

from pipeline.review_gate import ReviewGate, context_drift  # noqa: F401
from pipeline.review_publish import attach_review_gate
from pipeline.review_runtime import WaveHoldError, db_identity
from pipeline.wave_store import WaveStore
from test_wave_engine import WaveEngineTestCase, _git, _plan, chunk

PI_MOCK = '''#!/usr/bin/env python3
import datetime, json, os, re, sys
args = sys.argv[1:]
session_file = None
if '--session' in args:
    session_file = args[args.index('--session') + 1]
    session = os.path.basename(session_file)[:-6].split('_', 1)[1]
else:
    session = args[args.index('--session-id') + 1]
# canonical fixture key: drop the run-id segment and any per-call round
# suffix, so behavior/timing keys stay canonical per scope while each real
# review call keeps a fresh unique session id
key = re.sub(r'-r\\d+(?=-w\\d)', '', session)
key = re.sub(r'-round\\d+(-[A-Za-z0-9]+)?$', '', key)
behavior = json.load(open(os.environ['PI_BEHAVIOR']))
steps = behavior.get(session, behavior.get(key, behavior.get('*', {})))
seq_dir = os.environ.get('PI_SEQ_DIR')
n = 0
if seq_dir:
    os.makedirs(seq_dir, exist_ok=True)
    cpath = os.path.join(seq_dir, key + '.count')
    n = int(open(cpath).read()) if os.path.exists(cpath) else 0
    open(cpath, 'w').write(str(n + 1))
# persist the exact pi session file so --session-id resumes can prove it
if '--session-dir' in args and not session_file:
    sdir = args[args.index('--session-dir') + 1]
    os.makedirs(sdir, exist_ok=True)
    p = os.path.join(sdir, datetime.date.today().isoformat() + '_' + session + '.jsonl')
    if not os.path.exists(p):
        with open(p, 'w') as f:
            f.write(json.dumps({'type': 'session', 'id': session,
                                'cwd': os.getcwd()}) + '\\n')
usage = {'input': 100, 'output': 20, 'cacheRead': 5}
print(json.dumps({'type': 'session', 'id': session}))
print(json.dumps({'type': 'turn_start'}))
for marker in steps.get('markers', []):
    contents = marker.get('contents') or [marker.get('content', '')]
    content = contents[min(n, len(contents) - 1)]
    p = os.path.join(os.getcwd(), marker['path'])
    os.makedirs(os.path.dirname(p) or '.', exist_ok=True)
    with open(p, 'a') as f:
        f.write(content)
print(json.dumps({'type': 'turn_end', 'message': {'role': 'assistant',
    'usage': usage}, 'toolResults': []}))
texts = steps.get('texts') or [steps.get('text', 'ok')]
text = texts[min(n, len(texts) - 1)]
print(json.dumps({'type': 'message_end', 'message': {'role': 'assistant',
    'stopReason': 'stop', 'usage': usage,
    'content': [{'type': 'text', 'text': text}]}}))
'''

WORKER = 'wave-o-r-1-w1-bar'      # canonical fixture key of the worker session
REVIEWER = 'wave-review-w1'       # canonical fixture key of review calls
REAL_TEST = 'python3 -m unittest tests.test_delivery'
CONTRACT = ('contract text C1\n\nAC1 完成后必须通过 '
            '`python3 -m unittest tests.test_delivery`。\n')


def review_text(verdict='APPROVE', findings=None, tests=None,
                scope='NOT_REQUIRED', breaker='NORMAL', extra=None):
    data = {'verdict': verdict, 'findings': findings or [],
            'tests': tests if tests is not None else
            [{'command': REAL_TEST, 'exit': 0, 'status': 'passed'}],
            'contract_acceptance': 'AC1 已逐条核对', 'scope_audit': scope,
            'breaker': breaker}
    if extra:
        data.update(extra)
    return ('**身份：Review Agent**\n```json\n' +
            json.dumps(data, ensure_ascii=False) + '\n```\nPIPELINE_VERDICT: '
            + verdict)


def finding(severity='CRITICAL', files=('bar.md',), summary='逻辑写反'):
    return {'severity': severity, 'files': list(files), 'summary': summary,
            'location': 'bar.md:1', 'contract_anchor': 'AC1'}


class ReviewGateTestCase(WaveEngineTestCase):
    def setUp(self):
        super().setUp()
        # Replace the #197 mock pi with the sequence-aware variant above.
        bin_dir = Path(os.environ['PATH'].split(os.pathsep)[0])
        (bin_dir / 'pi').write_text(PI_MOCK)
        (bin_dir / 'pi').chmod(0o755)
        os.environ['PI_SEQ_DIR'] = str(self.root / 'seq')
        self._saved_env.update(PIPELINE_REVIEW_MAX_ROUNDS=None,
                               PIPELINE_REVIEW_MODEL=None)
        # A tracked real test harness IN THE BASE with an EXPLICIT backtick
        # required command in the accepted contract (AC1).
        tests_dir = self.repo / 'tests'
        tests_dir.mkdir()
        (tests_dir / 'test_delivery.py').write_text(
            'from unittest import TestCase\n\n\n'
            'class Delivery(TestCase):\n'
            '    def test_ok(self):\n'
            '        self.assertTrue(True)\n')
        _git(self.repo, 'add', '-A')
        _git(self.repo, 'commit', '-m', 'test harness')
        # wave/test is checked out by the worktree: fast-forward it instead
        # of force-moving the branch
        _git(self.wt, 'merge', '--ff-only', 'main')
        (self.work / 'contract.md').write_text(CONTRACT, encoding='utf-8')

    def tearDown(self):
        os.environ.pop('PI_SEQ_DIR', None)
        super().tearDown()

    def reviewed(self):
        executor = self.executor()
        attach_review_gate(executor)
        return executor

    @staticmethod
    def gate_callable():
        calls = []

        def gate(wave, head, evidence):
            calls.append((wave, head))
        return gate, calls


class TestApprove(ReviewGateTestCase):
    def test_approve_journals_exact_head_runs_real_test(self):
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'bar\n'}])
        self.behavior(REVIEWER, texts=[review_text()])
        executor = self.reviewed()
        executor.run(plan_text=json.dumps(
            _plan([chunk('bar', ['bar.md'], barrier=True)])))
        head = _git(self.wt, 'rev-parse', 'HEAD')
        gate = self.store.gate_passed(executor.run_id, 1)
        self.assertEqual(gate['head'], head)
        evidence = json.loads(gate['evidence'])
        review = evidence['review']
        self.assertTrue(review['approved'])
        self.assertEqual(review['contract_fingerprint'], executor.contract_fp)
        self.assertEqual(review['diff_base'], executor.store.get_apply(
            executor.run_id, 1)['parent_head'])
        self.assertTrue(any(r['command'] == REAL_TEST and r['status'] == 'passed'
                            for r in review['tests']))
        # durable per-round reports: common store + JSON/Markdown files
        with sqlite3.connect(self.db) as db:
            db.row_factory = sqlite3.Row
            rows = [dict(r) for r in db.execute(
                'SELECT * FROM review_reports WHERE run_id=1')]
        self.assertEqual(len(rows), 1)
        self.assertEqual(rows[0]['verdict'], 'APPROVE')
        self.assertEqual(rows[0]['scope'], 'wave')
        # exact legacy full 40-hex contract fingerprint; INTEGER revision
        self.assertEqual(len(rows[0]['contract']), 40)
        self.assertEqual(rows[0]['contract'],
                         review['legacy_contract_fingerprint'])
        data = json.loads(rows[0]['data'])
        self.assertIs(data['approved'], True)
        self.assertEqual(data['post_review_drift'], [])
        self.assertEqual(data['hold_reason'], None)
        self.assertEqual(data['hotfix'], [])
        self.assertNotIn('claimed_tests', data)  # claimed stays private
        private = json.loads((self.work / 'waves' / 'run-1' / 'review' /
                              'w1-round1-review.json').read_text())
        self.assertTrue(private['claimed_tests'])
        # reviewer worked in a detached checkout AT the exact candidate head
        wt_dir = self.work / 'waves' / 'run-1' / 'review' / 'w1-round1-wt'
        self.assertEqual(_git(wt_dir, 'rev-parse', 'HEAD'), head)
        self.assertTrue((self.work / 'waves' / 'run-1' / 'review' /
                         'w1-round1-review.md').is_file())

    def test_self_claimed_test_without_target_never_approves(self):
        # model claims pytest on a file that does not exist at head: the
        # claimed PASS is not evidence, no runtime command can be selected,
        # and no no_tests_reason is justified -> hold, never approve
        # (contract without a required command: no backfill from anywhere)
        (self.work / 'contract.md').write_text('contract text C1\n',
                                               encoding='utf-8')
        claimed = [{'command': 'pytest tests/test_x.py', 'exit': 0,
                    'status': 'passed'}]
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.behavior(REVIEWER, texts=[review_text(tests=claimed)])
        executor = self.reviewed()
        with self.assertRaises(WaveHoldError) as ctx:
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['bar.md'], barrier=True)])))
        self.assertIn('no real executed test evidence', str(ctx.exception))
        self.assertIsNone(self.store.gate_passed(executor.run_id, 1))
        self.assertEqual(self.store.run(executor.run_id)['state'], 'failed')


class TestHotfix(ReviewGateTestCase):
    def test_defect_routes_to_owner_and_repairs_forward_only(self):
        self.behavior(WORKER, markers=[
            {'path': 'bar.md', 'contents': ['bar\n', 'bar-fixed\n']}])
        self.behavior(REVIEWER, texts=[
            review_text('CHANGES_REQUIRED', findings=[finding(files=['bar.md'])]),
            review_text()])
        executor = self.reviewed()
        executor.run(plan_text=json.dumps(
            _plan([chunk('bar', ['bar.md'], barrier=True)])))
        final = _git(self.wt, 'rev-parse', 'HEAD')
        applies = self.store.applies(executor.run_id)
        self.assertEqual(applies[-1]['proposal_head'], final)
        self.assertIsNone(self.store.pending_repair(executor.run_id))
        with sqlite3.connect(self.db) as db:
            db.row_factory = sqlite3.Row
            rows = [dict(r) for r in db.execute('SELECT * FROM wave_repairs')]
        self.assertEqual(len(rows), 1)
        adopted_tip = rows[0]['expected_old_head']
        self.assertEqual(_git(self.repo, 'rev-parse', f'{final}^'), adopted_tip)
        # only chunk A's exact persisted session was resumed (worker only A);
        # the resume feedback file carries the implicit .resume.md suffix
        run_dir = self.work / 'waves' / 'run-1'
        resumes = sorted(p.name for p in run_dir.glob('*resume-prompt.md.resume.md'))
        self.assertEqual(resumes, ['bar-resume-prompt.md.resume.md'])
        self.assertIn('bar-fixed', (self.wt / 'bar.md').read_text())
        self.assertEqual(self.store.gate_passed(executor.run_id, 1)['head'],
                         final)
        # two persisted review-call rows (round counter basis)
        with sqlite3.connect(self.db) as db:
            n = db.execute('SELECT COUNT(*) FROM review_reports WHERE '
                           'run_id=1').fetchone()[0]
        self.assertEqual(n, 2)
        # repair actions are attached to the round that CAUSED them (round 1),
        # not to the later approved row
        with sqlite3.connect(self.db) as db:
            data = json.loads(db.execute('SELECT data FROM review_reports '
                                         'WHERE run_id=1 AND round=1 '
                                         'LIMIT 1').fetchone()[0])
        self.assertTrue(data['hotfix'])

    def test_max_rounds_blocks_with_full_history(self):
        # convention: at most MAX_ROUNDS review CALLS per wave incl the
        # first => max-1 hotfixes; MAX_ROUNDS=1 means a single review call
        os.environ['PIPELINE_REVIEW_MAX_ROUNDS'] = '1'
        try:
            self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'a\n'}])
            critical = review_text('CHANGES_REQUIRED',
                                   findings=[finding(files=['bar.md'])])
            self.behavior(REVIEWER, texts=[critical])
            executor = self.reviewed()
            with self.assertRaises(WaveHoldError) as ctx:
                executor.run(plan_text=json.dumps(
                    _plan([chunk('bar', ['bar.md'], barrier=True)])))
            self.assertIn('blocked after 1 review rounds', str(ctx.exception))
        finally:
            os.environ.pop('PIPELINE_REVIEW_MAX_ROUNDS', None)
        self.assertEqual(self.store.run(executor.run_id)['state'], 'blocked')
        run_dir = self.work / 'waves' / 'run-1'
        self.assertEqual(list(run_dir.glob('*resume-prompt.md')), [])
        review_dir = run_dir / 'review'
        self.assertTrue((review_dir / 'w1-round1-review.json').is_file())
        with sqlite3.connect(self.db) as db:
            n = db.execute('SELECT COUNT(*) FROM review_reports').fetchone()[0]
        self.assertEqual(n, 1)  # exactly one review call, no hotfix


class TestHolds(ReviewGateTestCase):
    def test_malformed_review_holds_without_approval(self):
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.behavior(REVIEWER, texts=['LGTM，看起来没问题'])
        executor = self.reviewed()
        with self.assertRaises(WaveHoldError) as ctx:
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['bar.md'], barrier=True)])))
        self.assertIn('review held', str(ctx.exception))
        self.assertEqual(self.store.run(executor.run_id)['state'], 'failed')
        with sqlite3.connect(self.db) as db:
            data = json.loads(db.execute('SELECT data FROM review_reports '
                                         'WHERE run_id=1').fetchone()[0])
        # malformed evidence never approves; checked only reflects frozen
        # context (it may be true while the output is malformed)
        self.assertTrue(data['parse_error'])
        self.assertIs(data['approved'], False)

    def test_unroutable_finding_holds_without_new_session(self):
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.behavior(REVIEWER, texts=[review_text(
            'CHANGES_REQUIRED', findings=[finding(files=['unrelated.py'])])])
        executor = self.reviewed()
        with self.assertRaises(WaveHoldError):
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['bar.md'], barrier=True)])))
        run_dir = self.work / 'waves' / 'run-1'
        self.assertEqual(list(run_dir.glob('*resume-prompt.md')), [])
        rows = self.store.subtasks(executor.run_id, 1)
        self.assertEqual(rows[0]['state'], 'applied')

    def test_leading_slash_path_is_not_routed(self):
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.behavior(REVIEWER, texts=[review_text(
            'CHANGES_REQUIRED', findings=[finding(files=['/bar.md'])])])
        executor = self.reviewed()
        with self.assertRaises(WaveHoldError) as ctx:
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['bar.md'], barrier=True)])))
        self.assertIn('review held', str(ctx.exception))
        self.assertEqual(list((self.work / 'waves' / 'run-1').glob(
            '*resume-prompt.md')), [])


class TestStaleGate(ReviewGateTestCase):
    def _hold_first_round(self, plan):
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        executor = self.executor()

        def holding(wave, head, evidence):
            executor.store.finish_run(executor.run_id, 'failed')
            raise WaveHoldError('hold')
        executor.gate = holding
        with self.assertRaises(WaveHoldError):
            executor.run(plan_text=json.dumps(plan))

    def _run_id(self):
        with sqlite3.connect(self.db) as db:
            return db.execute('SELECT id FROM wave_runs ORDER BY id DESC '
                              'LIMIT 1').fetchone()[0]

    def test_stale_gate_row_head_never_skips_gate(self):
        plan = _plan([chunk('bar', ['bar.md'], barrier=True)])
        self._hold_first_round(plan)
        run_id = self._run_id()
        fp = WaveStore(self.db).run(run_id)['contract_fp']
        # gate row bound to a head that is NOT the adopted candidate end
        self.store.save_gate(run_id, 1, 'deadbeef', {'contract_fingerprint': fp})
        executor = self.executor()
        gate, calls = self.gate_callable()
        executor.gate = gate
        executor.run(plan_text=json.dumps(plan))
        self.assertEqual(len(calls), 1)  # stale head => gate re-ran
        gate_row = self.store.gate_passed(run_id, 1)
        self.assertEqual(gate_row['head'], _git(self.wt, 'rev-parse', 'HEAD'))
        self.assertEqual(self.store.run(run_id)['state'], 'applied')

    def test_contract_drift_invalidates_saved_verdict(self):
        plan = _plan([chunk('bar', ['bar.md'], barrier=True)])
        self._hold_first_round(plan)
        run_id = self._run_id()
        head = _git(self.wt, 'rev-parse', 'HEAD')
        self.store.save_gate(run_id, 1, head,
                             {'review': {'contract_fingerprint': 'stale-fp'}})
        executor = self.executor()
        gate, calls = self.gate_callable()
        executor.gate = gate
        executor.run(plan_text=json.dumps(plan))
        self.assertEqual(len(calls), 1)  # contract drift => re-review
        self.assertEqual(self.store.run(run_id)['state'], 'applied')

    def test_matching_gate_row_skips_recheck(self):
        plan = _plan([chunk('bar', ['bar.md'], barrier=True)])
        self._hold_first_round(plan)
        run_id = self._run_id()
        fp = WaveStore(self.db).run(run_id)['contract_fp']
        self.store.save_gate(run_id, 1, _git(self.wt, 'rev-parse', 'HEAD'),
                             {'contract_fingerprint': fp})
        executor = self.executor()
        gate, calls = self.gate_callable()
        executor.gate = gate
        executor.run(plan_text=json.dumps(plan))
        self.assertEqual(calls, [])  # exact approved candidate => skipped
        self.assertEqual(self.store.run(run_id)['state'], 'applied')


class TestSelectors(ReviewGateTestCase):
    """Runtime selector policy: only narrowly recognized, explicitly
    targeted, exact-head-tracked test invocations; root-mandated rejects."""

    def _check(self, command):
        from pipeline.review_runtime import _safe_test_argv
        return _safe_test_argv(self.repo, 'HEAD', command)

    def test_exact_tracked_selectors_accepted(self):
        argv, reason = self._check(REAL_TEST)
        self.assertIsNone(reason)
        self.assertEqual(argv, ['python3', '-m', 'unittest', 'tests.test_delivery'])
        argv, reason = self._check('pytest tests/test_delivery.py')
        self.assertIsNone(reason)

    def test_bare_or_unscoped_or_generic_rejected(self):
        for command in ('python3 -m unittest',            # no target
                        'pytest',                          # bare discovery
                        'go test ./...',                   # unscoped
                        'pnpm test',                       # bare script
                        'pnpm run build',                  # non-test script
                        'make',                            # unscoped make
                        'python3 -m timeit -s 1',          # generic module
                        'python3 -c "print(1)"',           # arbitrary code
                        'python3 -m unittest tests.test_missing'):  # untracked
            argv, reason = self._check(command)
            self.assertIsNone(argv, command)
            self.assertTrue(reason, command)

    def test_missing_required_contract_command_blocks_approval(self):
        # contract requires a second command whose target does not exist at
        # head: even with REAL_TEST passing and a claimed no_tests_reason,
        # the missing required command must fail approval
        (self.work / 'contract.md').write_text(
            CONTRACT + 'AC2 必须通过 `python3 -m unittest tests.test_missing`。\n',
            encoding='utf-8')
        self.behavior(WORKER, markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.behavior(REVIEWER, texts=[review_text(
            extra={'no_tests_reason': '文档变更，无相关自动化测试'})])
        executor = self.reviewed()
        with self.assertRaises(WaveHoldError) as ctx:
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['bar.md'], barrier=True)])))
        self.assertIn('required contract test missing', str(ctx.exception))
        self.assertIsNone(self.store.gate_passed(executor.run_id, 1))


class TestFreezeIdentity(ReviewGateTestCase):
    def test_context_drift_detection(self):
        frozen = {'wave': 1, 'head': 'H', 'diff_base': 'P', 'run_base': 'B',
                  'contract_fingerprint': 'C',
                  'legacy_contract_fingerprint': 'L', 'coding_base': None,
                  'remote_base': None, 'worktree_scope': '/w',
                  'job_identity': {'job_revision': 1, 'task_revision': 1},
                  'round': None}
        self.assertEqual(context_drift(frozen, dict(frozen, round=7)), [])
        self.assertEqual(context_drift(frozen, dict(
            frozen, contract_fingerprint='C2')), ['contract_fingerprint'])
        self.assertEqual(context_drift(frozen, dict(
            frozen, remote_base='abc')), ['remote_base'])
        self.assertEqual(context_drift(frozen, dict(
            frozen, job_identity={'job_revision': 2, 'task_revision': 2})),
            ['job_identity'])

    def test_db_identity_strict_on_daemon_path(self):
        self.assertIsNone(db_identity(str(self.db), None))
        with self.assertRaises(WaveHoldError):
            db_identity(str(self.db), 999, required=True)  # missing job row

    def test_attach_preserves_explicit_gate(self):
        executor = self.executor()
        sentinel = lambda *a, **k: None  # noqa: E731
        executor.gate = sentinel
        attach_review_gate(executor)
        self.assertIs(executor.gate, sentinel)
        bare = self.executor()
        attach_review_gate(bare)
        self.assertIsInstance(bare.gate.__self__, ReviewGate)


if __name__ == '__main__':
    unittest.main()
