"""Manual merge approval tests (#191): real SQLite, mocked GitHub/runner.

The merge gate is actually exercised: the fake runner only reports 'merged'
when the store's guards (claim, live refs, checks) let it through, and refused
paths assert that no merge was ever executed.
"""
import json
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from pipeline.core import Store
from pipeline.store import Store as EventStore
from pipeline.dsh_outcomes import DshOutcomes
from pipeline.api.events import EventBus
from pipeline.runner import RunnerError
from pipeline.manual_merge import poll_manual_candidates
from pipeline.api.actions import ControlActions, ActionError
from pipeline.api.serialize import TaskView

EVIDENCE = {'pr': '91', 'head': 'a' * 40, 'base': 'b' * 40, 'round': 2,
            'contract': 'fp-1'}
GREEN = [{'name': 'ci', 'bucket': 'pass', 'state': 'SUCCESS'}]


class FakeGitHub:
    def __init__(self, head=None, base=None, state='OPEN', checks=None, fail=False):
        self.head = head or EVIDENCE['head']
        self.base = base or EVIDENCE['base']
        self.state = state
        self.checks = checks if checks is not None else []
        self.fail = fail
        self.reads = 0

    def pr_refs(self, project, repo, pr):
        self.reads += 1
        if self.fail:
            raise RuntimeError('gh unavailable')
        return {'head': self.head, 'base': self.base, 'state': self.state}

    def required_checks(self, project, repo, pr):
        self.reads += 1
        if self.fail:
            raise RuntimeError('gh unavailable')
        return self.checks

    def is_merged(self, project, repo, pr):
        return False


class FlakyRefsGitHub(FakeGitHub):
    """PR head changes between the two reads around the check call."""

    def __init__(self, **kwargs):
        super().__init__(**kwargs)
        self._refs_reads = 0

    def pr_refs(self, project, repo, pr):
        self._refs_reads += 1
        if self._refs_reads >= 2:
            self.head = 'e' * 40
        return super().pr_refs(project, repo, pr)


class FakeRunner:
    def __init__(self, result=None, error=None):
        self.result = result or {'status': 'merged', 'pr': 91}
        self.error = error
        self.calls = []

    def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
               scope=None, evidence=None, register_process=None, worker=None):
        self.calls.append({'project': project, 'issue': issue, 'job_id': job_id,
                           'guard': guard_path, 'round': round, 'scope': scope,
                           'evidence': evidence})
        if self.error:
            raise self.error
        return self.result


class ManualApprovalTest(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.store = Store(str(Path(self._tmp.name) / 'daemon.db'))
        # production events table on the same db file (merge_if_current writes here)
        EventStore(self.store.path)
        # ApiState always builds these; keep the unit fixture on the same tables.
        self.dsh = DshOutcomes(self.store)
        self.events = EventBus(self.store, retention=1000)
        self.ident = self.seed()

    def tearDown(self):
        self._tmp.cleanup()

    def seed(self, revision=3, contract=None):
        with self.store.connection() as db:
            cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,
                initiator,project,request_text,issue,repository,state,pr,revision,contract,root,thread,binding_state)
                VALUES('feishu','b','t','chat','m1','req','i','p','text','acme/app#7','acme/app',
                'waiting','91',?,?,'r','th','bound')''', (revision, contract))
            db.execute('''INSERT INTO jobs(task_id,issue,revision,state,worker,holds_slot)
                VALUES(?,lower('acme/app#7'),?,'finished','dev-w1',0)''', (cur.lastrowid, revision))
        return cur.lastrowid

    def task(self):
        return self.store.task(self.ident)

    def job(self):
        with self.store.connection() as db:
            return dict(db.execute('SELECT * FROM jobs').fetchone())

    def _actions(self, github, runner, store=None):
        actions = ControlActions(store or self.store, 'n1', lambda pid, marker: False,
                                 github=github, runner=runner, guard='/bin/merge-guard')
        return actions.run(self.ident, 'approve_merge', {})

    def test_evidence_validation(self):
        with self.assertRaises(ValueError):
            self.store.record_manual_candidate(self.ident, 1, {'pr': '91'})
        with self.assertRaises(ValueError):
            self.store.record_manual_candidate(self.ident, 1, {**EVIDENCE, 'head': 'xyz'})
        with self.assertRaises(ValueError):
            self.store.record_manual_candidate(self.ident, 1, {**EVIDENCE, 'round': 0})
        self.assertIsNone(self.store.manual_candidate(self.ident))

    def test_candidate_stores_local_contract_sha_and_revision(self):
        store = Store(str(Path(self._tmp.name) / 'c2.db'))
        with store.connection() as db:
            cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,
                initiator,project,request_text,issue,repository,state,pr,revision,contract,root,thread,binding_state)
                VALUES('dsh','b','t','chat','m','req','i','p','t','acme/x#1','acme/x',
                'waiting','5',7,'deadbeef','r',NULL,'bound')''')
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,holds_slot) "
                       "VALUES(?,lower('acme/x#1'),7,'finished','w',0)", (cur.lastrowid,))
        store.record_manual_candidate(cur.lastrowid, 1, EVIDENCE)
        row = store.manual_candidate(cur.lastrowid)
        self.assertEqual((row['task_revision'], row['task_contract_text']), (7, 'deadbeef'))
        # Local contract/revision drift blocks readiness and claim.
        with store.connection() as db:
            db.execute("UPDATE tasks SET contract='changed',revision=8 WHERE id=?", (cur.lastrowid,))
        self.assertFalse(store.mark_ready_to_merge(cur.lastrowid, EVIDENCE))
        self.assertIsNone(store.claim_manual_merge(cur.lastrowid, EVIDENCE))

    def test_waiting_exit_releases_slot_and_records_candidate(self):
        with self.store.connection() as db:
            db.execute("UPDATE jobs SET state='running' WHERE id=1")
        self.store.finish_job(1, 'dev-w1', 'waiting', pr='91', known_stopped=True,
                              candidate=EVIDENCE)
        job = self.job()
        self.assertEqual((job['state'], job['holds_slot']), ('finished', 0))
        row = self.store.manual_candidate(self.ident)
        self.assertEqual(row['state'], 'candidate')
        self.assertEqual((row['head'], row['round'], row['contract_digest']),
                         (EVIDENCE['head'], 2, 'fp-1'))

    def test_candidate_survives_restart(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        again = Store(self.store.path)
        self.assertEqual(again.manual_candidate(self.ident)['state'], 'candidate')

    def test_poll_green_marks_ready(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.assertEqual(poll_manual_candidates(self.store, FakeGitHub(checks=GREEN)), 1)
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'ready_to_merge')

    def test_poll_no_required_checks_is_neutral_green(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        poll_manual_candidates(self.store, FakeGitHub(checks=[]))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'ready_to_merge')

    def test_poll_red_or_pending_or_unknown_never_marks(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        for github in (FakeGitHub(checks=[{'name': 'ci', 'bucket': 'fail'}]),
                       FakeGitHub(checks=[{'name': 'ci', 'bucket': 'pending'}]),
                       FakeGitHub(checks=[{'name': 'ci', 'bucket': 'skipping'}]),
                       FakeGitHub(fail=True)):
            poll_manual_candidates(self.store, github)
            self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')

    def test_poll_rechecks_ready_and_demotes_on_known_regression(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        poll_manual_candidates(self.store, FakeGitHub(checks=GREEN))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'ready_to_merge')
        poll_manual_candidates(self.store, FakeGitHub(checks=[{'name': 'ci', 'bucket': 'fail'}]))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')
        # Unknown provider outcome cannot retain ready_to_merge: demote to candidate.
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        poll_manual_candidates(self.store, FakeGitHub(fail=True))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')

    def test_poll_head_or_base_move_supersedes(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        poll_manual_candidates(self.store, FakeGitHub(head='d' * 40))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'superseded')

    def test_poll_external_merge_leaves_candidate_to_existing_recovery(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        poll_manual_candidates(self.store, FakeGitHub(state='MERGED'))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')

    def test_view_shows_ready_to_merge_with_full_pr_evidence(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        view = TaskView(self.store, 'n1', 2)
        blocked = view.detail(self.ident)
        self.assertEqual(blocked['status'], 'blocked')
        self.assertNotIn('pr', blocked)
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        ready = view.detail(self.ident)
        self.assertEqual(ready['status'], 'ready_to_merge')
        self.assertTrue(ready['attention'])
        self.assertIn('approve_merge', ready['available_actions'])
        self.assertEqual(ready['wait']['reason'], 'human_decision')
        self.assertEqual(ready['pr'], {'number': 91,
                                       'url': 'https://github.com/acme/app/pull/91',
                                       'head_sha': EVIDENCE['head'], 'merged': False})

    def test_ready_to_merge_snapshot_filter(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        view = TaskView(self.store, 'n1', 2)
        self.assertEqual(view.snapshot(status='ready_to_merge')['tasks'], [])
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        page = view.snapshot(status='ready_to_merge')['tasks']
        self.assertEqual([t['local_id'] for t in page], [f't-{self.ident}'])

    def test_approve_happy_path_exactly_once_and_gate_exercised(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        runner = FakeRunner()
        status, payload = self._actions(FakeGitHub(checks=GREEN), runner)
        self.assertEqual(status, 200)
        self.assertEqual(payload['pr'], 91)
        call = runner.calls[0]
        self.assertEqual(call['job_id'], 1)
        self.assertEqual(call['round'], 2)
        from pipeline.scope import execution_scope
        self.assertEqual(call['scope'], execution_scope(self.task()))
        self.assertEqual(call['evidence']['head'], EVIDENCE['head'])
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'done')
        job, task = self.job(), self.task()
        self.assertEqual((job['state'], job['holds_slot'], job['pid']), ('finished', 0, None))
        self.assertEqual(task['state'], 'merged')
        # exactly once: a second approval cannot start another merge
        with self.assertRaises(ActionError) as ctx:
            self._actions(FakeGitHub(checks=GREEN), FakeRunner())
        self.assertEqual(ctx.exception.status, 409)
        # the merge gate was actually passed through claim: a second claim fails
        self.assertIsNone(self.store.claim_manual_merge(self.ident, EVIDENCE))

    def test_claim_promotes_task_running_with_slot_free(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        job = self.store.claim_manual_merge(self.ident, EVIDENCE)
        self.assertIsNotNone(job)
        self.assertEqual((self.task()['state'], self.job()['holds_slot']), ('running', 0))
        with self.store.connection() as db:
            self.assertEqual(db.execute("SELECT state FROM manual_candidates WHERE task_id=?",
                                        (self.ident,)).fetchone()[0], 'merging')

    def test_claim_refuses_drift_and_pending_conversation(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        # local contract drift
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET contract='newsha' WHERE id=?", (self.ident,))
        self.assertIsNone(self.store.claim_manual_merge(self.ident, EVIDENCE))
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET contract=NULL WHERE id=?", (self.ident,))
        # pending conversation
        with self.store.connection() as db:
            db.execute("INSERT INTO messages(task_id,message_id,sender,text,state) "
                       "VALUES(?,'pending-1','req','还在吗','pending')", (self.ident,))
        self.assertIsNone(self.store.claim_manual_merge(self.ident, EVIDENCE))
        with self.store.connection() as db:
            self.assertEqual(db.execute('SELECT state FROM jobs').fetchone()[0], 'finished')

    def test_approve_refuses_sha_or_base_change_and_state_changes(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        runner = FakeRunner()
        for github in (FakeGitHub(head='d' * 40), FakeGitHub(base='e' * 40),
                       FakeGitHub(state='CLOSED')):
            with self.assertRaises(ActionError) as ctx:
                self._actions(github, runner)
            self.assertEqual(ctx.exception.status, 409)
        self.assertEqual(runner.calls, [])
        with self.store.connection() as db:
            job = dict(db.execute('SELECT * FROM jobs').fetchone())
        self.assertEqual(job['state'], 'finished')  # never promoted

    def test_approve_refuses_refs_change_around_check_read(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        runner = FakeRunner()
        with self.assertRaises(ActionError) as ctx:
            self._actions(FlakyRefsGitHub(checks=GREEN), runner)
        self.assertEqual(ctx.exception.status, 409)
        # the flaky-refs run never reached the shell (no write attempt)
        self.assertEqual(runner.calls, [])

    def test_approve_refuses_red_and_unverifiable(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        for github in (FakeGitHub(checks=[{'name': 'ci', 'bucket': 'fail'}]),
                       FakeGitHub(checks=[{'name': 'ci', 'bucket': 'pending'}]),
                       FakeGitHub(fail=True)):
            with self.assertRaises(ActionError) as ctx:
                self._actions(github, FakeRunner())
            self.assertEqual(ctx.exception.status, 409)
        job = self.job()
        self.assertEqual(job['state'], 'finished')

    def test_red_regression_after_claim_re_arms_without_unknown_merge(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        # green at first read, red at the post-claim re-read
        github = FakeGitHub(checks=GREEN)
        runner = FakeRunner()
        actions = ControlActions(self.store, 'n1', lambda pid, marker: False,
                                 github=github, runner=runner, guard='/bin/merge-guard')
        with mock.patch.object(actions, '_verify_green',
                               side_effect=[None, ActionError(409, 'invalid_state', 'red')]):
            with self.assertRaises(ActionError):
                actions.run(self.ident, 'approve_merge', {})
        job, task = self.job(), self.task()
        # known no-write denial: NOT reported as unknown merge; re-armable
        self.assertEqual((job['state'], job['merge_in_progress']), ('finished', 0))
        self.assertEqual(task['state'], 'waiting')
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')
        self.assertEqual(runner.calls, [])

    def test_known_refusal_re_arms_candidate(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        runner = FakeRunner(error=RunnerError('manual merge refused by gate: exit 2',
                                              known_stopped=True))
        with self.assertRaises(ActionError) as ctx:
            self._actions(FakeGitHub(checks=GREEN), runner)
        self.assertEqual(ctx.exception.status, 409)
        job, task = self.job(), self.task()
        self.assertEqual((job['state'], job['holds_slot'], job['merge_in_progress']),
                         ('finished', 0, 0))
        self.assertEqual(task['state'], 'waiting')
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')

    def test_ambiguous_finish_goes_to_reconcile_not_retry(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        runner = FakeRunner(error=RunnerError('manual merge execution interrupted'))
        status, payload = self._actions(FakeGitHub(checks=GREEN), runner)
        # Ambiguity is persisted on the wire: 202 ActionResult, no 409 path.
        self.assertEqual(status, 202)
        self.assertTrue(payload['accepted'])
        self.assertTrue(payload['reconcile'])
        job, task = self.job(), self.task()
        # not a schedulable dev process: no slot charged, no auto retry
        self.assertEqual((job['state'], job['merge_in_progress'], job['holds_slot']),
                         ('reconcile', 1, 0))
        self.assertEqual(task['state'], 'unknown')
        # candidate stays 'merging': no duplicate approval until reconciliation
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'merging')
        with self.assertRaises(ActionError):
            self._actions(FakeGitHub(checks=GREEN), FakeRunner())

    def test_poll_during_live_merge_cannot_unblock_duplicate_approval(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.assertIsNotNone(self.store.claim_manual_merge(self.ident, EVIDENCE))
        # A live merge request is in flight; GitHub still reports OPEN/same refs.
        poll_manual_candidates(self.store, FakeGitHub(checks=GREEN))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'merging')
        with self.assertRaises(ActionError):
            self._actions(FakeGitHub(checks=GREEN), FakeRunner())

    def test_crash_recovery_only_after_reconcile_and_remote_merged(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.store.claim_manual_merge(self.ident, EVIDENCE)
        # Crash: reconciliation conservatively owns the attempt first.
        with self.store.connection() as db:
            db.execute("UPDATE jobs SET state='reconcile',merge_in_progress=1 WHERE id=1")
        # Remote still OPEN: untouched (never auto re-armed).
        poll_manual_candidates(self.store, FakeGitHub(checks=GREEN))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'merging')
        # Remote confirmed merged: settled done without a second execution.
        poll_manual_candidates(self.store, FakeGitHub(state='MERGED'))
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'done')
        self.assertEqual(self.task()['state'], 'merged')

    def test_real_claim_registration_and_merge_guard(self):
        """Exercises the real claim, real Store.process registration keyed on
        the exact claimed worker, and the real merge_if_current guard."""
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        self.store.mark_ready_to_merge(self.ident, EVIDENCE)
        writes = []
        class GuardRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                assert worker and worker.startswith('approve-merge:')
                if register_process:
                    register_process(job_id, worker, 4242, 'stamp', 'events', 'log')
                from pipeline.merge_guard import merge_if_current
                if not merge_if_current(db_path, job_id, lambda: writes.append(1) or True,
                                        expected_repo='acme/app'):
                    raise RunnerError('guard rejected', known_stopped=True)
                return {'status': 'merged', 'pr': 91}
        status, payload = self._actions(FakeGitHub(checks=GREEN), GuardRunner())
        self.assertEqual(status, 200)
        self.assertEqual(payload['pr'], 91)
        self.assertEqual(writes, [1])  # exactly one simulated remote write
        job, task = self.job(), self.task()
        self.assertEqual((job['state'], job['holds_slot'], job['pid']), ('finished', 0, None))
        self.assertEqual(task['state'], 'merged')
        with self.assertRaises(ActionError):
            self._actions(FakeGitHub(checks=GREEN), FakeRunner())

    def test_known_stopped_with_durable_remote_intent_is_ambiguous_even_open(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        store = self.store
        class LateFailureRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                # Durable guard intent recorded before the refusal: decisive barrier.
                with store.connection() as db:
                    db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?', (job_id,))
                raise RunnerError('manual merge refused by gate: exit 1', known_stopped=True)
        github = FakeGitHub(checks=GREEN)  # remote reports OPEN (not merged)
        github.is_merged = lambda project, repo, pr: False
        status, payload = self._actions(github, LateFailureRunner())
        self.assertEqual(status, 202)
        self.assertTrue(payload['reconcile'])
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'merging')
        with self.store.connection() as db:
            job = dict(db.execute('SELECT * FROM jobs').fetchone())
        self.assertEqual((job['state'], job['holds_slot']), ('reconcile', 0))

    def test_registration_wrapper_binds_claimed_worker(self):
        """The action's _register callback must substitute the exact claimed
        worker; a runner-side literal worker can no longer corrupt ownership."""
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        seen = {}
        class LiteralWorkerRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                assert worker and worker.startswith('approve-merge:'), worker
                if register_process:
                    # Runner-side calls with a wrong worker are corrected by the
                    # wrapper, so ownership never breaks.
                    register_process(job_id, 'approve-merge', 4242, 'stamp', 'e', 'l')
                seen['registered'] = True
                return {'status': 'merged', 'pr': 91}
        status, _ = self._actions(FakeGitHub(checks=GREEN), LiteralWorkerRunner())
        self.assertEqual(status, 200)
        self.assertTrue(seen.get('registered'))
        with self.store.connection() as db:
            job = dict(db.execute('SELECT * FROM jobs').fetchone())
        self.assertEqual((job['pid'], job['state']), (None, 'finished'))

    def test_nonzero_exit_with_remote_merged_is_not_an_early_refusal(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        class LateFailureRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                raise RunnerError('manual merge refused by gate: exit 1', known_stopped=True)
        github = FakeGitHub(checks=GREEN)
        github.is_merged = lambda project, repo, pr: True  # remote write happened
        status, payload = self._actions(github, LateFailureRunner())
        self.assertEqual(status, 200)
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'done')
        self.assertEqual(self.task()['state'], 'merged')

    def test_nonzero_exit_with_unobservable_outcome_is_202_reconcile(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        class LateFailureRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                raise RunnerError('manual merge refused by gate: exit 1', known_stopped=True)
        github = FakeGitHub(checks=GREEN)
        def unobservable(project, repo, pr):
            raise RuntimeError('gh down')
        github.is_merged = unobservable
        status, payload = self._actions(github, LateFailureRunner())
        self.assertEqual(status, 202)
        self.assertTrue(payload['reconcile'])
        # ambiguous: no re-arm, no second merge while unreconciled
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'merging')

    def test_conclusive_no_write_refusal_restores_candidate(self):
        self.store.record_manual_candidate(self.ident, 1, EVIDENCE)
        class LateFailureRunner(FakeRunner):
            def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
                       scope=None, evidence=None, register_process=None, worker=None):
                raise RunnerError('manual merge refused by gate: exit 2', known_stopped=True)
        with self.assertRaises(ActionError) as ctx:
            self._actions(FakeGitHub(checks=GREEN), LateFailureRunner())
        self.assertEqual(ctx.exception.status, 409)
        self.assertEqual(self.store.manual_candidate(self.ident)['state'], 'candidate')
        self.assertEqual(self.task()['state'], 'waiting')

    def test_runner_finish_binds_scope_evidence_and_force_zero(self):
        with tempfile.TemporaryDirectory() as tmp:
            db = str(Path(tmp) / 'daemon.db')
            Store(db)
            project_cfg = {'repo': 'acme/app', 'config': str(Path(tmp) / 'c.json'),
                           'gh_config_dir': '/tmp/gh', 'identity': 'i'}
            Path(project_cfg['config']).write_text('{}', encoding='utf-8')
            from pipeline.runner import PipelineRunner
            captured = {}
            def run(command, env=None, **kwargs):
                captured['command'] = command
                captured['env'] = env
                events = Path(env['PIPELINE_EVENT_FILE'])
                events.parent.mkdir(parents=True, exist_ok=True)
                events.write_text(json.dumps({'stage': 'merge', 'status': 'merged',
                                              'detail': '91'}) + '\n', encoding='utf-8')
                return mock.Mock(returncode=0, stdout='', stderr='')
            runner = PipelineRunner('run.sh', {'p': project_cfg},
                                    lambda project: None, run=run)
            result = runner.finish('p', 'acme/app#7', db, 1, '/bin/merge-guard',
                                   lambda repo, pr: True, 2,
                                   scope={'workspace': 'r', 'session': 'th'},
                                   evidence=EVIDENCE)
            self.assertEqual(result, {'status': 'merged', 'pr': '91'})
            env = captured['env']
            self.assertEqual(captured['command'],
                             ['run.sh', '-c', project_cfg['config'], 'finish',
                              'acme/app#7', '2'])
            self.assertEqual(env['FORCE'], '0')  # no bypass from API
            self.assertEqual(env['PIPELINE_MERGE_GUARD'], '/bin/merge-guard')
            self.assertEqual(env['PIPELINE_WORK_KEY'], 'r')
            self.assertEqual(env['PIPELINE_SESSION_SCOPE'], 'th')
            self.assertEqual(env['PIPELINE_APPROVED_PR'], '91')
            self.assertEqual(env['PIPELINE_APPROVED_HEAD'], EVIDENCE['head'])
            self.assertEqual(env['PIPELINE_APPROVED_BASE'], EVIDENCE['base'])
            self.assertEqual(env['PIPELINE_APPROVED_CONTRACT'], 'fp-1')
            self.assertEqual(env['PIPELINE_APPROVED_ROUND'], '2')

    def test_runner_finish_registers_live_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            db = str(Path(tmp) / 'daemon.db')
            Store(db)
            project_cfg = {'repo': 'acme/app', 'config': str(Path(tmp) / 'c.json'),
                           'gh_config_dir': '/tmp/gh', 'identity': 'i'}
            Path(project_cfg['config']).write_text('{}', encoding='utf-8')
            from pipeline.runner import PipelineRunner
            registered = {}
            def register(job_id, worker, pid, stamp, events, log):
                registered.update(job_id=job_id, worker=worker, pid=pid)
            proc = mock.Mock(pid=4242, wait=mock.Mock(return_value=0))
            with mock.patch('pipeline.process_identity.marker', return_value='stamp'), \
                    mock.patch('pipeline.runner.subprocess.Popen', return_value=proc):
                runner = PipelineRunner('run.sh', {'p': project_cfg},
                                        lambda project: None,
                                        run=mock.Mock(returncode=0, stdout=''),
                                        register_process=register)
                with self.assertRaises(RunnerError):
                    runner.finish('p', 'acme/app#7', db, 1, '/bin/merge-guard',
                                  lambda repo, pr: False, 2, register_process=register,
                                  worker='approve-merge:abc')
            self.assertEqual(registered, {'job_id': 1, 'worker': 'approve-merge:abc',
                                          'pid': 4242})

    def test_runner_finish_refuses_unverified_merge_event(self):
        with tempfile.TemporaryDirectory() as tmp:
            db = str(Path(tmp) / 'daemon.db')
            Store(db)
            project_cfg = {'repo': 'acme/app', 'config': str(Path(tmp) / 'c.json'),
                           'gh_config_dir': '/tmp/gh', 'identity': 'i'}
            Path(project_cfg['config']).write_text('{}', encoding='utf-8')
            from pipeline.runner import PipelineRunner
            def run(command, env=None, **kwargs):
                events = Path(env['PIPELINE_EVENT_FILE'])
                events.parent.mkdir(parents=True, exist_ok=True)
                events.write_text(json.dumps({'stage': 'merge', 'status': 'merged',
                                              'detail': '91'}) + '\n', encoding='utf-8')
                return mock.Mock(returncode=0, stdout='', stderr='')
            runner = PipelineRunner('run.sh', {'p': project_cfg},
                                    lambda project: None, run=run)
            with self.assertRaises(RunnerError):
                runner.finish('p', 'acme/app#7', db, 1, '/bin/merge-guard',
                              lambda repo, pr: False, 2)


if __name__ == '__main__':
    unittest.main()
