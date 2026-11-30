"""Focused #192 tests: idempotent migration over an old DB, fixed UTC windows,
stable dedupe/replay, mixed known/unknown prices, interval unions, UTC edges,
repo fallback scoping, legacy runner -> event -> persistence, and the live
/stats route (401/400/schema).
"""
import http.client
import json
import sqlite3
import subprocess
import tempfile
import time
import unittest
from datetime import datetime, timezone
from pathlib import Path

from pipeline.core import Store
from pipeline.runner import PipelineRunner
from pipeline.stats import StatsRecorder, StatsAggregator, ensure_schema

TOKEN = 'sekret-token'
NODE = 'stats-node'

try:
    from pipeline.api import start_control_api
except Exception:  # pragma: no cover - control API prerequisites missing
    start_control_api = None


def request(port, path, token=TOKEN):
    conn = http.client.HTTPConnection('127.0.0.1', port, timeout=8)
    headers = {'Authorization': f'Bearer {token}'} if token is not None else {}
    conn.request('GET', path, None, headers)
    response = conn.getresponse()
    data = response.read()
    status = response.status
    conn.close()
    return status, (json.loads(data) if data else None)


# 2026-02-14 00:00:00 UTC is the exclusive window boundary used throughout.
NOW = datetime(2026, 2, 14, tzinfo=timezone.utc).timestamp()
DAY = 86400.0


class MigrationTest(unittest.TestCase):
    def test_old_database_migrates_without_loss(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = str(Path(tmp) / 'db')
            # Old-style tasks table: pre-#192 columns only, plus one existing row.
            db = sqlite3.connect(path)
            db.execute('''CREATE TABLE tasks (
                id INTEGER PRIMARY KEY, channel TEXT NOT NULL, bot TEXT NOT NULL,
                tenant TEXT NOT NULL, chat TEXT NOT NULL, request_message TEXT NOT NULL,
                requester TEXT NOT NULL, initiator TEXT NOT NULL, project TEXT NOT NULL,
                request_text TEXT NOT NULL, state TEXT NOT NULL,
                revision INTEGER NOT NULL DEFAULT 1, spec_order INTEGER NOT NULL DEFAULT 0)''')
            db.execute("INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,"
                       "project,request_text,state) VALUES('feishu','b','t','c','m','u','u','p','需求','spec')")
            db.commit()
            db.close()
            store = Store(path)
            row = store.task(1)
            self.assertEqual(row['request_text'], '需求')
            with store.connection() as db:
                columns = {r['name'] for r in db.execute('PRAGMA table_info(tasks)')}
                for name in ('intake_started_at', 'promoted_at', 'merged_at',
                             'waiting_human_seconds', 'running_seconds'):
                    self.assertIn(name, columns)
                for table in ('stats_stage_events', 'stats_usage_events',
                              'stats_intervals', 'stats_state_log'):
                    self.assertIsNotNone(db.execute(
                        "SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", (table,)).fetchone())
            db.close()
            # Reopening is idempotent and keeps the row.
            store = Store(path)
            self.assertIsNotNone(store.task(1))

    def test_state_log_triggers_capture_exact_transitions(self):
        with tempfile.TemporaryDirectory() as tmp:
            store = Store(Path(tmp) / 'db')
            req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
                   'message': 'm', 'sender': 'u', 'project': 'p', 'text': '需求'}
            task, _ = store.begin(req)
            store.attach_issue(task['id'], 'acme/app#7')
            store.ready(task['id'], 'contract', 1)
            with store.connection() as db:
                states = [r['state'] for r in db.execute(
                    'SELECT state FROM stats_state_log WHERE task_id=? ORDER BY occurred_at, rowid',
                    (task['id'],))]
            self.assertIn('creating', states)
            self.assertIn('queued', states)


class RecorderAndAggregationTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.store = Store(Path(self.tmp.name) / 'db')
        self.recorder = StatsRecorder(self.store)
        self.aggregator = StatsAggregator(self.store, NODE, capacity=2)
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
               'message': 'm-1', 'sender': 'u', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        self.store.attach_issue(task['id'], 'acme/app#7')
        self.task_id = task['id']

    def tearDown(self):
        self.tmp.cleanup()

    def stats(self, range_='7d', repo=None):
        return self.aggregator.compute(range_, repo=repo, now=NOW)

    def seed_state(self, task_id, state, occurred_at, revision=1):
        with self.store.connection() as db:
            db.execute('INSERT OR IGNORE INTO stats_state_log(task_id,state,revision,occurred_at) '
                       'VALUES(?,?,?,?)', (task_id, state, revision, occurred_at))

    def test_window_is_utc_complete_days_excluding_today(self):
        body = self.stats('7d')
        self.assertEqual(body['window']['to'], '2026-02-14T00:00:00Z')
        self.assertEqual(body['window']['from'], '2026-02-07T00:00:00Z')
        self.assertEqual(body['window']['days'], 7)
        self.assertEqual(len(body['throughput']['daily']), 7)
        with self.assertRaises(ValueError):
            self.stats('5d')

    def test_usage_dedup_and_known_vs_unknown_calls(self):
        self.recorder.usage(self.task_id, 'worker', model='m1', input_tokens=100, output_tokens=10,
                            cost_usd=0.0, cost_known=True,  # explicit zero is a known fee
                            occurred_at=NOW - DAY, event_id='u1')
        self.recorder.usage(self.task_id, 'worker', model='m1', input_tokens=100, output_tokens=10,
                            cost_usd=0.0, cost_known=True,
                            occurred_at=NOW - DAY, event_id='u1')  # replay: same id
        self.recorder.usage(self.task_id, 'reviewer', model='m2', input_tokens=5, output_tokens=1,
                            occurred_at=NOW - DAY, event_id='u2')  # price unknown
        body = self.stats()
        self.assertEqual(body['cost']['known_count'], 1)
        self.assertEqual(body['cost']['unknown_count'], 1)
        self.assertEqual(body['cost']['known_usd'], 0.0)
        self.assertEqual(len([e for e in body['breakdown'] if e['model'] == 'm1']), 1)

    def test_mixed_price_same_group_reports_null_not_subtotal(self):
        self.recorder.usage(self.task_id, 'worker', model='m1', input_tokens=10, output_tokens=1,
                            cost_usd=2.5, cost_known=True, occurred_at=NOW - DAY, event_id='a')
        self.recorder.usage(self.task_id, 'worker', model='m1', input_tokens=20, output_tokens=2,
                            occurred_at=NOW - DAY, event_id='b')  # unknown price, same group
        body = self.stats()
        entry = next(e for e in body['breakdown'] if e['model'] == 'm1')
        self.assertEqual(entry['input_tokens'], 30)
        self.assertIsNone(entry['cost_usd'])  # mixed group: no falsely complete number
        self.assertEqual(body['cost']['known_usd'], 2.5)   # known invocation still counted
        self.assertEqual(body['cost']['known_count'], 1)
        self.assertEqual(body['cost']['unknown_count'], 1)

    def test_pi_usage_keys_and_provider_zero(self):
        records = [
            {'stage': 'coding', 'status': 'started', 'detail': '1', 'ts': NOW - DAY},
            {'stage': 'usage', 'status': 'coding', 'ts': NOW - DAY,
             'detail': json.dumps({'model': 'pi-1', 'usage': {
                 'input': 10, 'output': 2, 'cacheRead': 3, 'cacheWrite': 1,
                 'cost': {'total': 0.5, 'totalFromProvider': True}}})},
            {'stage': 'usage', 'status': 'coding', 'ts': NOW - DAY,
             'detail': json.dumps({'usage': {
                 'input': 1, 'output': 1, 'cost': {'total': 0, 'totalFromProvider': True}}})},
            {'stage': 'usage', 'status': 'coding', 'ts': NOW - DAY,
             'detail': json.dumps({'usage': {
                 'input': 1, 'output': 1, 'cost': {'total': 0}}})},  # legacy zero: unknown
            {'stage': 'usage', 'status': 'coding', 'ts': NOW - DAY,
             'detail': json.dumps({'message': 'no usage object'})},  # skipped, not synthesized
            {'stage': 'coding', 'status': 'pr', 'detail': '42', 'ts': NOW - DAY + 600},
        ]
        self.recorder.observe_loop(self.task_id, records, source='run-a')
        body = self.stats()
        self.assertEqual(body['cost']['known_usd'], 0.5)
        self.assertEqual(body['cost']['known_count'], 2)  # positive + provider-confirmed zero
        self.assertEqual(body['cost']['unknown_count'], 1)
        pi = next(e for e in body['breakdown'] if e['model'] == 'pi-1')
        self.assertEqual((pi['input_tokens'], pi['cache_tokens']), (10, 4))

    def test_loop_evidence_records_rounds_intervals_and_merge(self):
        base = NOW - 3 * DAY
        records = [
            {'stage': 'coding', 'status': 'started', 'detail': '1', 'ts': base},
            {'stage': 'coding', 'status': 'pr', 'detail': '42', 'ts': base + 600},
            {'stage': 'review', 'status': 'started', 'detail': '1', 'ts': base + 700},
            {'stage': 'review', 'status': 'CHANGES_REQUIRED', 'detail': '1', 'ts': base + 800},
            {'stage': 'coding', 'status': 'started', 'detail': '2', 'ts': base + 900},
            {'stage': 'review', 'status': 'started', 'detail': '2', 'ts': base + 1000},
            {'stage': 'review', 'status': 'APPROVE', 'detail': '2', 'ts': base + 1100},
            {'stage': 'merge', 'status': 'merged', 'detail': '42', 'ts': base + 1200},
        ]
        self.recorder.observe_loop(self.task_id, records, source='run-a')
        self.seed_state(self.task_id, 'queued', base - 3600)
        self.seed_state(self.task_id, 'merged', base + 1200)
        body = self.stats()
        self.assertEqual(body['review']['total_rounds'], 2)
        self.assertEqual(body['review']['reviewed_count'], 1)
        self.assertEqual(body['review']['first_pass_count'], 0)  # round 1 required changes
        self.assertEqual(body['throughput']['merged_count'], 1)
        self.assertEqual(body['throughput']['completed_count'], 1)
        self.assertEqual(body['throughput']['per_day'], round(1 / 7, 4))  # completed/days
        # union of coding1 [0,600], review1 [700,800], coding2+review2 [900,1100]
        self.assertEqual(body['human_machine']['machine_run_seconds'], 900)
        self.assertEqual(body['blocked']['reason_counts'].get('review_failed'), 1)
        self.assertEqual(body['lead_time']['sample_count'], 1)
        self.assertEqual(body['lead_time']['avg_seconds'], 3600 + 1200)

    def test_stable_replay_of_same_run_file(self):
        records = [
            {'stage': 'coding', 'status': 'started', 'detail': '1', 'ts': NOW - 2 * DAY},
            {'stage': 'coding', 'status': 'pr', 'detail': '9', 'ts': NOW - 2 * DAY + 60},
            {'stage': 'usage', 'status': 'coding', 'ts': NOW - 2 * DAY,
             'detail': json.dumps({'usage': {'input': 5, 'output': 1}})},
        ]
        self.recorder.observe_loop(self.task_id, records, source='run-a')
        self.recorder.observe_loop(self.task_id, records, source='run-a')  # replay
        body = self.stats()
        self.assertEqual(body['breakdown'][0]['input_tokens'], 5)
        self.assertEqual(body['human_machine']['machine_run_seconds'], 60)
        with self.store.connection() as db:
            self.assertEqual(db.execute('SELECT count(*) c FROM stats_stage_events').fetchone()['c'], 2)

    def test_distinct_attempts_persist_distinctly(self):
        records = [{'stage': 'coding', 'status': 'started', 'detail': '1', 'ts': NOW - DAY}]
        self.recorder.observe_loop(self.task_id, records, source='attempt-1')
        self.recorder.observe_loop(self.task_id, records, source='attempt-2')
        with self.store.connection() as db:
            self.assertEqual(db.execute(
                "SELECT count(*) c FROM stats_stage_events WHERE stage='coding'").fetchone()['c'], 2)

    def test_overlapping_machine_intervals_are_unioned_and_columns_match(self):
        t = NOW - 2 * DAY
        # coding round overlaps the next round's start: union counts the overlap once.
        self.recorder.interval(self.task_id, 'machine_run', t, t + 3600)
        self.recorder.interval(self.task_id, 'machine_run', t + 1800, t + 7200)
        # overlapping ended human waits union the same way
        self.recorder.interval(self.task_id, 'human_wait', t, t + 600)
        self.recorder.interval(self.task_id, 'human_wait', t + 300, t + 1500)
        body = self.stats()
        self.assertEqual(body['human_machine']['machine_run_seconds'], 7200)
        with self.store.connection() as db:
            row = db.execute('SELECT waiting_human_seconds,running_seconds '
                             'FROM tasks WHERE id=?', (self.task_id,)).fetchone()
        # task columns equal the exact completed union of persisted intervals
        self.assertEqual(row['running_seconds'], 7200)
        self.assertEqual(row['waiting_human_seconds'], 1500)

    def test_task_columns_null_before_observed_and_slot_independent(self):
        with self.store.connection() as db:
            row = db.execute('SELECT waiting_human_seconds,running_seconds '
                             'FROM tasks WHERE id=?', (self.task_id,)).fetchone()
        self.assertIsNone(row['running_seconds'])
        self.assertIsNone(row['waiting_human_seconds'])
        self.recorder.interval(self.task_id, 'machine_run', NOW - DAY, NOW - DAY + 600)
        # Durable scheduler slot lifecycle must never move running_seconds.
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET root='r',thread='th' WHERE id=?", (self.task_id,))
        claim = self.store.claim_spec('worker1', 2)
        self.assertIsNotNone(claim)
        self.store.finish_spec(claim['id'], 'worker1', claim['revision'])
        with self.store.connection() as db:
            row = db.execute('SELECT running_seconds FROM tasks WHERE id=?',
                             (self.task_id,)).fetchone()
            slot = db.execute("SELECT ended_at FROM stats_intervals WHERE task_id=? "
                              "AND kind='slot'", (self.task_id,)).fetchone()
        self.assertEqual(row['running_seconds'], 600)
        self.assertIsNotNone(slot['ended_at'])

    def test_node_utilization_unions_same_issue_and_sums_distinct_issues(self):
        t = NOW - 2 * DAY
        # Scheduler counts distinct issues: overlapping holders of one issue
        # union, parallel holders of distinct issues sum.
        other, _ = self.store.begin({'channel': 'feishu', 'bot': 'b', 'tenant': 't',
                                     'chat': 'c-u', 'message': 'm-u', 'sender': 'u',
                                     'project': 'p', 'text': '需求u'})
        # A genuinely distinct issue holder: overlaps the s1/s2 same-issue
        # union but adds its own 300s (scheduler counts distinct issues).
        self.store.attach_issue(other['id'], 'acme/app#8')
        self.recorder.interval(self.task_id, 'slot', t, t + 600, event_id='s1')
        self.recorder.interval(self.task_id, 'slot', t, t + 900, event_id='s2')
        self.recorder.interval(other['id'], 'slot', t, t + 300, event_id='s3')
        body = self.stats()
        self.assertEqual(body['nodes'][0]['slot_used_seconds'], 1200)

    def test_intervals_clip_to_fixed_window_and_close_on_next_state(self):
        # Human wait fully before the window plus one overlapping it.
        self.recorder.interval(self.task_id, 'human_wait', NOW - 10 * DAY, NOW - 9 * DAY)
        self.recorder.interval(self.task_id, 'human_wait', NOW - DAY - 3600, NOW - DAY + 3600)
        self.recorder.interval(self.task_id, 'machine_run', NOW - 2 * DAY, None)  # still running
        # Open human wait of another task closes at its next evidenced transition.
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c2',
               'message': 'm-9', 'sender': 'u', 'project': 'p', 'text': '需求9'}
        other, _ = self.store.begin(req)
        # Seed the historical next-state BEFORE the delayed wait record so the
        # late insert clips to the next evidenced timestamp (not the task's
        # real-clock bootstrap state log event).
        self.seed_state(other['id'], 'queued', NOW - DAY)  # reply / next state evidence
        self.recorder.interval(other['id'], 'human_wait', NOW - DAY - 100, None)
        body = self.stats('7d')
        self.assertEqual(body['human_machine']['human_wait_seconds'], 7200 + 100)
        self.assertEqual(body['human_machine']['machine_run_seconds'], 2 * DAY)

    def test_utc_window_edges_are_half_open(self):
        self.seed_state(self.task_id, 'merged', NOW - 7 * DAY)  # exactly lo: included
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c3',
               'message': 'm-8', 'sender': 'u', 'project': 'p', 'text': '需求8'}
        other, _ = self.store.begin(req)
        self.seed_state(other['id'], 'merged', NOW)  # exactly hi: excluded
        body = self.stats('7d')
        self.assertEqual(body['throughput']['merged_count'], 1)
        self.assertEqual(body['throughput']['daily'][0]['merged'], 1)

    def test_repo_filter_scopes_with_issue_prefix_fallback(self):
        self.recorder.usage(self.task_id, 'worker', model='m', input_tokens=7,
                            occurred_at=NOW - DAY, event_id='r1')
        self.assertEqual(self.stats(repo='ACME/app')['breakdown'],
                         self.stats(repo='acme/app')['breakdown'])
        body = self.stats(repo='acme/app')  # no repository column: owner/repo#7 prefix used
        self.assertEqual([e['input_tokens'] for e in body['breakdown']], [7])
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c4',
               'message': 'm-7', 'sender': 'u', 'project': 'p', 'text': '需求7'}
        other, _ = self.store.begin(req)
        self.store.attach_issue(other['id'], 'other/repo#3')
        self.recorder.usage(other['id'], 'worker', model='m', input_tokens=99,
                            occurred_at=NOW - DAY, event_id='r2')
        body = self.stats(repo='acme/app')
        self.assertEqual([e['input_tokens'] for e in body['breakdown']], [7])
        self.assertEqual(self.stats()['breakdown'][0]['input_tokens'], 106)

    def test_lead_time_requires_queue_and_verified_merge(self):
        # Merge without queue evidence: no sample, nothing invented.
        self.seed_state(self.task_id, 'merged', NOW - DAY)
        body = self.stats()
        self.assertEqual(body['lead_time']['sample_count'], 0)
        self.assertIsNone(body['lead_time']['avg_seconds'])
        self.seed_state(self.task_id, 'queued', NOW - 3 * DAY)
        body = self.stats()
        self.assertEqual(body['lead_time']['sample_count'], 1)
        self.assertEqual(body['lead_time']['avg_seconds'], 2 * DAY)

    def test_first_pass_not_upgraded_from_pre_window_failure(self):
        base = NOW - DAY
        records = [
            {'stage': 'review', 'status': 'CHANGES_REQUIRED', 'detail': '1', 'ts': NOW - 9 * DAY},
            {'stage': 'review', 'status': 'APPROVE', 'detail': '2', 'ts': base},
        ]
        self.recorder.observe_loop(self.task_id, records, source='run-x')
        body = self.stats()
        self.assertEqual(body['review']['total_rounds'], 1)  # only in-window round
        self.assertEqual(body['review']['reviewed_count'], 1)
        self.assertEqual(body['review']['first_pass_count'], 0)  # earlier failure kept

    def test_spec_runtime_interval_recorded(self):
        contract = Path(self.tmp.name) / 'contract.md'
        contract.write_text('契约', encoding='utf-8')

        def fake_run(command, env=None, **kwargs):
            Path(env['PIPELINE_EVENT_FILE']).write_text(
                json.dumps({'stage': 'spec', 'status': 'ready', 'detail': str(contract)}) + '\n',
                encoding='utf-8')
            return subprocess.CompletedProcess(command, 0)

        runner = PipelineRunner('unused.sh', {'p': {'config': 'x', 'gh_config_dir': 'gh'}},
                                lambda *a: None, run=fake_run, stats=self.recorder)
        result = runner.spec('p', 'acme/app#7', 'transcript', task_id=self.task_id)
        self.assertEqual(result['status'], 'ready')
        with self.store.connection() as db:
            row = db.execute("SELECT started_at,ended_at FROM stats_intervals "
                             "WHERE task_id=? AND kind='machine_run'",
                             (self.task_id,)).fetchone()
        self.assertIsNotNone(row)
        self.assertGreater(row['ended_at'], row['started_at'])


class LegacyRunnerPersistenceTest(unittest.TestCase):
    """Real PipelineRunner loop with a fake subprocess writing the legacy
    timestamped event stream; evidence must reach the recorder durably."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.store = Store(Path(self.tmp.name) / 'db')
        self.recorder = StatsRecorder(self.store)
        self.aggregator = StatsAggregator(self.store, NODE, 2)
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
               'message': 'm-r', 'sender': 'u', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        self.store.attach_issue(task['id'], 'acme/app#7')
        self.store.ready(task['id'], 'contract', 1)
        job = self.store.claim('worker', 2)
        self.task_id = task['id']
        self.job_id = job['id']
        base = NOW - 2 * DAY
        self.records = [
            {'version': 1, 'ts': int(base), 'issue': 'acme/app#7', 'stage': 'coding',
             'status': 'started', 'detail': '1'},
            {'version': 1, 'ts': int(base) + 120, 'issue': 'acme/app#7', 'stage': 'usage',
             'status': 'coding',
             'detail': json.dumps({'model': 'codex', 'usage': {
                 'input': 7, 'output': 3, 'cacheRead': 2,
                 'cost': {'total': 1.25, 'totalFromProvider': True}}})},
            {'version': 1, 'ts': int(base) + 240, 'issue': 'acme/app#7', 'stage': 'coding',
             'status': 'pr', 'detail': '42'},
            {'version': 1, 'ts': int(base) + 300, 'issue': 'acme/app#7', 'stage': 'review',
             'status': 'started', 'detail': '1'},
            {'version': 1, 'ts': int(base) + 360, 'issue': 'acme/app#7', 'stage': 'review',
             'status': 'APPROVE', 'detail': '1'},
            {'version': 1, 'ts': int(base) + 420, 'issue': 'acme/app#7', 'stage': 'merge',
             'status': 'merged', 'detail': '42'},
        ]

    def tearDown(self):
        self.tmp.cleanup()

    def test_loop_persists_events_usage_and_intervals(self):
        def fake_run(command, env=None, **kwargs):
            Path(env['PIPELINE_EVENT_FILE']).write_text(
                '\n'.join(json.dumps(r) for r in self.records) + '\n', encoding='utf-8')
            return subprocess.CompletedProcess(command, 0)

        runner = PipelineRunner('unused.sh', {'p': {'config': 'x', 'gh_config_dir': 'gh'}},
                                lambda *a: None, run=fake_run, stats=self.recorder)
        result = runner.loop('p', 'acme/app#7', self.store.path, self.job_id,
                             None, lambda repo, pr: True)
        self.assertEqual(result['status'], 'merged')
        body = self.aggregator.compute('30d', now=NOW)
        self.assertEqual(body['throughput']['merged_count'], 0)  # merge count needs verified state
        worker = [e for e in body['breakdown'] if e['model'] == 'codex']
        self.assertEqual(worker[0]['input_tokens'], 7)
        self.assertEqual(worker[0]['cache_tokens'], 2)
        self.assertEqual(body['cost']['known_usd'], 1.25)
        self.assertEqual(body['review']['total_rounds'], 1)
        # machine run = union of coding [0,240] + review [300,360] spans
        self.assertEqual(body['human_machine']['machine_run_seconds'], 300)
        # old runner signature without task_id still works (job-derived task)
        self.assertIsNotNone(self.recorder.task_id_for_job(self.job_id))


class SchedulerSlotLifecycleTest(unittest.TestCase):
    """True Store scheduler holder lifecycle driving durable slot intervals."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dbpath = Path(self.tmp.name) / 'db'
        self.store = Store(self.dbpath)
        self.recorder = StatsRecorder(self.store)
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c-s',
               'message': 'm-s', 'sender': 'u', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        self.store.attach_issue(task['id'], 'acme/app#7')
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET root='r',thread='th' WHERE id=?", (task['id'],))
        self.task_id = task['id']

    def tearDown(self):
        self.tmp.cleanup()

    def slots(self, store=None):
        with (store or self.store).connection() as db:
            return [dict(r) for r in db.execute(
                "SELECT task_id,started_at,ended_at FROM stats_intervals "
                "WHERE kind='slot' ORDER BY rowid")]

    def holders(self, store=None):
        with (store or self.store).connection() as db:
            return db.execute('SELECT count(*) c FROM stats_slot_holders').fetchone()['c']

    def test_spec_claim_holds_slot_from_claim_to_finish(self):
        claim = self.store.claim_spec('worker1', 2)  # claimed before worker executes
        self.assertIsNotNone(claim)
        open_slots = [s for s in self.slots() if s['ended_at'] is None]
        self.assertEqual(len(open_slots), 1)
        self.assertEqual(open_slots[0]['task_id'], self.task_id)
        self.store.finish_spec(claim['id'], 'worker1', claim['revision'])
        rows = self.slots()
        self.assertEqual(len(rows), 1)  # closed, not duplicated
        self.assertIsNotNone(rows[0]['ended_at'])
        self.assertEqual(self.holders(), 0)

    def test_job_claim_release_and_db_reopen_adds_nothing(self):
        self.store.ready(self.task_id, 'contract', 1)
        job = self.store.claim('worker', 2)
        self.assertIsNotNone(job)
        self.assertEqual(len([s for s in self.slots() if s['ended_at'] is None]), 1)
        self.store.finish_job(job['id'], 'worker', 'merged', pr='1')
        rows = self.slots()
        self.assertEqual(len(rows), 1)
        self.assertIsNotNone(rows[0]['ended_at'])
        self.assertEqual(self.holders(), 0)
        # Reopening the database creates no extra slot rows or holders.
        reopened = Store(self.dbpath)
        self.assertEqual(len(self.slots(reopened)), 1)
        self.assertEqual(self.holders(reopened), 0)
        with reopened.connection() as db:
            self.assertEqual(Store._capacity_used(db), 0)

    def test_no_slot_fabricated_for_holder_without_recorded_start(self):
        # A legacy slot interval predating the triggers must not gain an open
        # holder on migration or reopen: no synthesized prior occupancy.
        self.recorder.interval(self.task_id, 'slot', NOW - DAY, NOW - DAY + 60,
                               event_id='legacy')
        reopened = Store(self.dbpath)
        self.assertEqual(len(self.slots(reopened)), 1)
        self.assertEqual(self.holders(reopened), 0)


@unittest.skipIf(start_control_api is None, 'control API unavailable')
class StatsHttpTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.database = Path(self.tmp.name) / 'db'
        self.store = Store(self.database)
        config = {'database': str(self.database),
                  'projects': {'p': {'repo': 'acme/app'}},
                  'control_api': {'node_id': NODE, 'host': '127.0.0.1', 'port': 0,
                                  'token_env': 'STATS_TEST_TOKEN', 'event_retention': 100}}
        # Prior-day mixed known/unknown usage for the default live window.
        recorder = StatsRecorder(self.store)
        req = {'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'chat': 'c',
               'message': 'm-h', 'sender': 'u', 'project': 'p', 'text': '需求'}
        task, _ = self.store.begin(req)
        self.store.attach_issue(task['id'], 'acme/app#7')
        yesterday = time.time() - DAY
        recorder.usage(task['id'], 'worker', model='m1', input_tokens=3, output_tokens=1,
                       cost_usd=0.0, cost_known=True,  # explicit known zero
                       occurred_at=yesterday, event_id='h1')
        recorder.usage(task['id'], 'worker', model='m1', input_tokens=4, output_tokens=1,
                       occurred_at=yesterday, event_id='h2')  # unknown price
        self.server, self.port = start_control_api(
            config, {'STATS_TEST_TOKEN': TOKEN}, {'workers': 2, 'github': None}, self.store)

    def tearDown(self):
        self.server.shutdown()
        self.tmp.cleanup()

    def test_live_stats_route(self):
        status, body = request(self.port, '/api/v1/stats?range=7d')
        self.assertEqual(status, 200)
        for key in ('range', 'window', 'human_machine', 'throughput', 'lead_time',
                    'review', 'blocked', 'nodes', 'breakdown', 'cost'):
            self.assertIn(key, body)
        self.assertEqual(body['nodes'][0]['node_id'], NODE)
        self.assertIsInstance(body['cost']['known_count'], int)
        self.assertIsInstance(body['window']['days'], int)
        # prior-day mixed known/unknown evidence is live in the default window
        self.assertEqual(body['cost']['known_count'], 1)
        self.assertEqual(body['cost']['unknown_count'], 1)
        self.assertEqual(body['cost']['known_usd'], 0.0)
        m1 = next(e for e in body['breakdown'] if e['model'] == 'm1')
        self.assertEqual(m1['input_tokens'], 7)
        self.assertIsNone(m1['cost_usd'])  # mixed group: null, not a false subtotal
        status, scoped = request(self.port, '/api/v1/stats?repo=acme/app')
        self.assertEqual(status, 200)
        self.assertEqual([e['input_tokens'] for e in scoped['breakdown']], [7])
        status, _ = request(self.port, '/api/v1/stats?range=30d')
        self.assertEqual(status, 200)

    def test_live_stats_rejects_bad_params(self):
        for path in ('/api/v1/stats?range=5d', '/api/v1/stats?range=',
                     '/api/v1/stats?range=7d&range=30d', '/api/v1/stats?repo=unknown/repo',
                     '/api/v1/stats?repo=', '/api/v1/stats?repo=acme/app&repo=acme/app'):
            status, error = request(self.port, path)
            self.assertEqual(status, 400, path)
            self.assertEqual(error['error']['code'], 'bad_request', path)

    def test_live_stats_requires_token(self):
        status, _ = request(self.port, '/api/v1/stats', token=None)
        self.assertEqual(status, 401)
        status, _ = request(self.port, '/api/v1/stats', token='wrong')
        self.assertEqual(status, 401)


if __name__ == '__main__':
    unittest.main()
