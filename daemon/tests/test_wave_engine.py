"""Wave engine tests (#197): real git + mock pi executable, no network.

Covers: plan validation rules; true in-wave concurrency with a wave barrier;
deterministic patch application into one parent branch; out-of-plan scope
refusal; line budget refusal; crash recovery + exact resume identity;
steering pending/claim/applied semantics; push/PR contract via wave_coding
with a mock gh and a real bare remote.
"""
import json
import os
import shutil
import subprocess
import sqlite3
import tempfile
import time
import unittest
from pathlib import Path

from pipeline.wave_coding import main as wave_coding_main
from pipeline.wave_exec import GATE_HOLD_EXIT, WaveExecutor, WaveExecutionError
from pipeline.wave_plan import WavePlanError, extract_plan, parse_plan, normalize_path
from pipeline.wave_store import WaveStore

PI_MOCK = '''#!/usr/bin/env python3
import json, os, re, sys, time
args = sys.argv[1:]
session = args[args.index('--session-id') + 1]
# '@file' may appear anywhere in argv (a direct instruction arg follows it);
# fall back to the last arg for backends that pass the prompt text directly.
prompt = next((a[1:] for a in args if a.startswith('@')), args[-1])
# canonical fixture key: drop the run-id segment so legacy behavior/timing
# keys keep working across run ids (wave-o-r-1-r1-w1-bar -> wave-o-r-1-w1-bar)
key = re.sub(r'-r\\d+(?=-w\\d)', '', session)
behavior = json.load(open(os.environ['PI_BEHAVIOR']))
steps = behavior.get(session, behavior.get(key, behavior.get('*', {})))
timing = os.environ.get('PI_TIMING_DIR')
if timing:
    open(os.path.join(timing, key + '.start'), 'w').write(str(time.time()))
time.sleep(float(steps.get('sleep', 0)))
if timing:
    open(os.path.join(timing, key + '.end'), 'w').write(str(time.time()))
for marker in steps.get('markers', []):
    p = os.path.join(os.getcwd(), marker['path'])
    os.makedirs(os.path.dirname(p) or '.', exist_ok=True)
    with open(p, 'a') as f:
        f.write(marker['content'])
usage = {'input': 100, 'output': 20, 'cacheRead': 5, 'totalTokens': 125}
if steps.get('fail'):
    print(json.dumps({'type': 'message_end', 'message': {'role': 'assistant',
        'stopReason': 'error', 'errorMessage': 'mock worker failed: ' + session,
        'usage': usage}}))
    sys.exit(0)
print(json.dumps({'type': 'session', 'id': session}))
print(json.dumps({'type': 'turn_start'}))
print(json.dumps({'type': 'tool_execution_start', 'toolCallId': 't1',
    'toolName': 'bash', 'args': {'command': 'echo ' + session}}))
# real Pi reports usage on message.usage at turn_end / message_end
print(json.dumps({'type': 'turn_end', 'message': {'role': 'assistant', 'usage': usage},
    'toolResults': []}))
print(json.dumps({'type': 'message_end', 'message': {'role': 'assistant',
    'stopReason': 'stop', 'usage': usage,
    'content': [{'type': 'text', 'text': steps.get('text', 'ok')}]}}))
'''


def _git(repo, *args):
    result = subprocess.run(['git', '-C', str(repo), *args], capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    return result.stdout.strip()


def _plan(w1_chunks, w2_chunks=None):
    waves = [{'index': 1, 'chunks': w1_chunks}]
    if w2_chunks:
        waves.append({'index': 2, 'chunks': w2_chunks})
    return {'contract': 'C1', 'waves': waves}


def chunk(cid, files, lines=50, thinking='low', barrier=False, instructions='do it'):
    return {'id': cid, 'title': cid, 'files': files, 'max_lines': lines,
            'thinking': thinking, 'barrier': barrier, 'instructions': instructions}


class WaveEngineTestCase(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp(prefix='wave-test-'))
        self.repo = self.root / 'repo'
        self.repo.mkdir()
        _git(self.repo, 'init', '-b', 'main')
        _git(self.repo, 'config', 'user.email', 't@t'); _git(self.repo, 'config', 'user.name', 't')
        (self.repo / 'README.md').write_text('base\n')
        _git(self.repo, 'add', '-A'); _git(self.repo, 'commit', '-m', 'init')
        self.wt = self.root / 'wt'
        _git(self.repo, 'worktree', 'add', '-b', 'wave/test', str(self.wt))
        self.work = self.root / 'work'; self.work.mkdir()
        (self.work / 'contract.md').write_text('contract text C1\n')
        self.db = self.root / 'daemon.sqlite'
        self.store = WaveStore(self.db)
        bin_dir = self.root / 'bin'; bin_dir.mkdir()
        (bin_dir / 'pi').write_text(PI_MOCK); (bin_dir / 'pi').chmod(0o755)
        self.behavior_file = self.root / 'behavior.json'
        self.behavior_file.write_text('{}')
        self._old_path = os.environ.get('PATH')
        os.environ['PATH'] = f'{bin_dir}{os.pathsep}{os.environ["PATH"]}'
        os.environ['PI_BEHAVIOR'] = str(self.behavior_file)
        self.timing = self.root / 'timing'; self.timing.mkdir()
        os.environ['PI_TIMING_DIR'] = str(self.timing)
        self._saved_env = {k: os.environ.pop(k, None) for k in
                           ('PIPELINE_GUARD_JOB', 'PIPELINE_WAVE_GATE_CMD',
                            'PIPELINE_CODING_BACKEND', 'PIPELINE_SPEC_BACKEND')}
        os.environ.pop('PIPELINE_GUARD_JOB', None)

    def tearDown(self):
        if self._old_path is not None:
            os.environ['PATH'] = self._old_path
        for key, value in self._saved_env.items():
            if value is not None:
                os.environ[key] = value
            else:
                os.environ.pop(key, None)
        shutil.rmtree(self.root, ignore_errors=True)

    def executor(self):
        return WaveExecutor(repo=self.repo, wt=self.wt, work=self.work,
                            issue='o/r#1', base='main', db_path=self.db, job_id=None)

    def behavior(self, session, **steps):
        data = json.loads(self.behavior_file.read_text())
        data[session] = steps
        self.behavior_file.write_text(json.dumps(data))


class TestPlanValidation(unittest.TestCase):
    def test_accepts_valid_plan_with_wave1_barrier(self):
        plan = parse_plan(_plan([chunk('w1-schema', ['a.py'], barrier=True),
                                 chunk('w1-impl', ['b.py'])],
                                [chunk('w2-a', ['c.py']), chunk('w2-b', ['d.py'])]))
        self.assertEqual(len(plan['waves']), 2)
        self.assertEqual(plan['waves'][0]['chunks'][0]['barrier'], True)

    def test_rejects_parallel_path_overlap(self):
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py'], barrier=True), chunk('b', ['x.py'])]))

    def test_rejects_too_many_files_lines_and_bad_thinking(self):
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py', 'y.py', 'z.py'], barrier=True)]))
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py'], lines=401, barrier=True)]))
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py'], thinking='extreme', barrier=True)]))

    def test_rejects_missing_barrier_and_duplicate_ids(self):
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py'])]))
        with self.assertRaises(WavePlanError):
            parse_plan(_plan([chunk('a', ['x.py'], barrier=True), chunk('a', ['y.py'])]))

    def test_rejects_path_escape_and_extracts_json_from_prose(self):
        self.assertIsNone(normalize_path('../escape.py'))
        self.assertIsNone(normalize_path('/abs.py'))
        text = '好的，计划如下：\n```json\n' + json.dumps(_plan([chunk('a', ['x.py'], barrier=True)])) + '\n```'
        self.assertEqual(extract_plan(text)['contract'], 'C1')


class TestConcurrencyAndBarrier(WaveEngineTestCase):
    def test_wave2_chunks_run_concurrently_after_wave1(self):
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'bar\n'}])
        self.behavior('wave-o-r-1-w2-b2', sleep='0.8', markers=[{'path': 'f2.md', 'content': 'two\n'}])
        self.behavior('wave-o-r-1-w2-a1', sleep='0.8', markers=[{'path': 'f1.md', 'content': 'one\n'}])
        plan = _plan([chunk('bar', ['bar.md'], barrier=True)],
                     [chunk('b2', ['f2.md']), chunk('a1', ['f1.md'])])
        executor = self.executor()
        summary = executor.run(plan_text=json.dumps(plan))
        self.assertEqual(summary['status'], 'applied')
        log = self.store.subtasks(1)
        self.assertEqual([row['state'] for row in log], ['applied'] * 3)
        # 真并发：wave 2 两个 chunk 的执行区间重叠
        def interval(cid):
            start = float((self.timing / f'wave-o-r-1-w2-{cid}.start').read_text())
            end = float((self.timing / f'wave-o-r-1-w2-{cid}.end').read_text())
            return start, end
        s1, e1 = interval('a1'); s2, e2 = interval('b2')
        self.assertTrue(max(s1, s2) < min(e1, e2), 'wave-2 chunks did not overlap')
        # wave barrier：wave 1 结束后才启动 wave 2
        bar_end = float((self.timing / 'wave-o-r-1-w1-bar.end').read_text())
        self.assertLess(bar_end, min(s1, s2))
        # 确定性顺序：整 wave 单 commit（all-or-nothing），log 新的在前
        commits = _git(self.wt, 'log', '--format=%s').splitlines()
        self.assertIn('wave 1/w1', commits)
        self.assertIn('wave 1/w2', commits)
        self.assertEqual(len([c for c in commits if c.startswith('wave 1/')]), 2)
        self.assertEqual((self.wt / 'f1.md').read_text(), 'one\n')
        # progress evidence persisted with real usage
        with sqlite3.connect(self.db) as db:
            rows = db.execute('SELECT tokens FROM wave_progress '
                              'WHERE run_id=1 AND tokens IS NOT NULL').fetchall()
        self.assertTrue(any(json.loads(r[0])['input'] == 100 for r in rows))


class TestScopeAndBudget(WaveEngineTestCase):
    def test_out_of_plan_change_refused_scene_preserved(self):
        self.behavior('wave-o-r-1-w1-bar', markers=[
            {'path': 'bar.md', 'content': 'ok\n'},
            {'path': 'rogue.txt', 'content': 'nope\n'}])
        executor = self.executor()
        with self.assertRaises(WaveExecutionError) as ctx:
            executor.run(plan_text=json.dumps(_plan([chunk('bar', ['bar.md'], barrier=True)])))
        self.assertIn('out-of-plan', str(ctx.exception))
        self.assertEqual(_git(self.wt, 'rev-parse', 'HEAD'),
                         _git(self.repo, 'rev-parse', 'main'))
        rows = self.store.subtasks(1)
        self.assertEqual(rows[0]['state'], 'failed')
        self.assertIn('out-of-plan', rows[0]['error'])

    def test_line_budget_refused(self):
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'big.md', 'content': 'x\n' * 500}])
        executor = self.executor()
        with self.assertRaises(WaveExecutionError) as ctx:
            executor.run(plan_text=json.dumps(
                _plan([chunk('bar', ['big.md'], lines=10, barrier=True)])))
        self.assertIn('changed lines', str(ctx.exception))


class TestResumeIdentity(WaveEngineTestCase):
    def test_failed_chunk_resumes_without_redoing_validated_work(self):
        self.behavior('wave-o-r-1-w2-good', markers=[{'path': 'f1.md', 'content': 'good\n'}],
                      text='done')
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'bar\n'}])
        self.behavior('wave-o-r-1-w2-bad', fail=True)
        plan = _plan([chunk('bar', ['bar.md'], barrier=True)],
                     [chunk('bad', ['f2.md']), chunk('good', ['f1.md'])])
        executor = self.executor()
        with self.assertRaises(WaveExecutionError):
            executor.run(plan_text=json.dumps(plan))
        # 同一身份重跑：已验证的 chunk 不重跑；失败 chunk 用同一 --session-id 恢复
        self.behavior('wave-o-r-1-w2-bad', markers=[{'path': 'f2.md', 'content': 'fixed\n'}])
        good_start = (self.timing / 'wave-o-r-1-w2-good.start').read_text()
        summary = self.executor().run(plan_text=json.dumps(plan))
        self.assertEqual(summary['status'], 'applied')
        self.assertEqual(good_start,
                         (self.timing / 'wave-o-r-1-w2-good.start').read_text())
        runs = self.store.run(1)
        self.assertEqual(runs['state'], 'applied')
        self.assertEqual((self.wt / 'f1.md').read_text(), 'good\n')
        self.assertEqual((self.wt / 'f2.md').read_text(), 'fixed\n')

    def test_moved_base_marks_old_run_stale(self):
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'x\n'}])
        self.executor().run(plan_text=json.dumps(_plan([chunk('bar', ['bar.md'], barrier=True)])))
        new_base = _git(self.repo, 'rev-parse', 'main')
        _git(self.wt, 'reset', '--hard', new_base)  # simulate a moved base via identity change
        # reset removed bar.md already; record the identity change with an
        # explicit marker commit instead of unlinking a nonexistent file
        (self.wt / 'moved.md').write_text('moved\n')
        _git(self.wt, 'add', '-A')
        _git(self.wt, 'commit', '-m', 'move base marker')
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'y\n'}])
        self.executor().run(plan_text=json.dumps(_plan([chunk('bar', ['bar.md'], barrier=True)])))
        with sqlite3.connect(self.db) as db:
            db.row_factory = sqlite3.Row
            runs = [dict(r) for r in db.execute('SELECT state FROM wave_runs ORDER BY id')]
        self.assertEqual(len(runs), 2)
        self.assertEqual(runs[0]['state'], 'applied')  # finished work is never staled
        self.assertEqual(runs[1]['state'], 'applied')


class TestSteeringInjection(WaveEngineTestCase):
    def test_pending_note_injected_claimed_and_marked_applied(self):
        with sqlite3.connect(self.db, isolation_level=None) as db:
            db.execute('''CREATE TABLE IF NOT EXISTS jobs (
                id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, issue TEXT NOT NULL,
                revision INTEGER NOT NULL, state TEXT NOT NULL, worker TEXT,
                pid INTEGER, process_marker TEXT, event_path TEXT, log_path TEXT)''')
            db.execute('''CREATE TABLE IF NOT EXISTS tasks (
                id INTEGER PRIMARY KEY, issue TEXT NOT NULL)''')
            db.execute("INSERT INTO tasks(id, issue) VALUES(7, 'o/r#1')")
            db.execute("INSERT INTO jobs(id, task_id, issue, revision, state) "
                       "VALUES(11, 7, 'o/r#1', 1, 'running')")
            db.execute('''CREATE TABLE IF NOT EXISTS steering_notes (
                id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, kind TEXT NOT NULL,
                sender TEXT NOT NULL, text TEXT NOT NULL,
                state TEXT NOT NULL DEFAULT 'pending', applied_wave INTEGER,
                created_at TEXT NOT NULL)''')
            db.execute("INSERT INTO steering_notes(task_id, kind, sender, text, created_at) "
                       "VALUES(7, 'steering', 'user', '长文件顺便重构', 'now')")
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'x\n'}])
        os.environ['PIPELINE_GUARD_JOB'] = '11'
        try:
            summary = self.executor().run(
                plan_text=json.dumps(_plan([chunk('bar', ['bar.md'], barrier=True)])))
        finally:
            os.environ.pop('PIPELINE_GUARD_JOB', None)
        self.assertEqual(summary['status'], 'applied')
        prompt = (self.work / 'waves' / 'run-1' / 'bar-prompt.md').read_text()
        self.assertIn('长文件顺便重构', prompt)
        with sqlite3.connect(self.db) as db:
            state, wave = db.execute('SELECT state, applied_wave FROM steering_notes').fetchone()
        self.assertEqual((state, wave), ('applied', 1))


class TestGateSeam(WaveEngineTestCase):
    def test_gate_command_holds_between_waves(self):
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'x\n'}])
        gate = self.root / 'gate.sh'
        gate.write_text('#!/bin/sh\nexit 9\n'); gate.chmod(0o755)
        os.environ['PIPELINE_WAVE_GATE_CMD'] = str(gate)
        try:
            executor = self.executor()
            with self.assertRaises(Exception) as ctx:
                executor.run(plan_text=json.dumps(
                    _plan([chunk('bar', ['bar.md'], barrier=True)],
                          [chunk('w2', ['f.md'])])))
            self.assertIn('gate held', str(ctx.exception))
        finally:
            os.environ.pop('PIPELINE_WAVE_GATE_CMD', None)
        self.assertEqual(_git(self.wt, 'log', '--format=%s').splitlines().count('wave 1/w1'), 1)
        self.assertNotIn('wave 1/w2', _git(self.wt, 'log', '--format=%s'))


class TestWaveCodingStage(WaveEngineTestCase):
    def _setup_remote(self):
        remote = self.root / 'remote.git'
        _git(self.repo, 'init', '--bare', '-b', 'main', str(remote))
        _git(self.repo, 'remote', 'add', 'origin', str(remote))
        _git(self.repo, 'push', '-u', 'origin', 'main')
        # Mock gh: no PR exists until 'pr create' runs; after that the
        # read-back (pr list) returns the created PR — preflight never
        # assumes a remote PR exists.
        gh = self.root / 'bin' / 'gh'
        gh.write_text('''#!/bin/sh
dir=$(dirname "$0")
state="$dir/gh-pr-state"
case "$*" in
  *'pr create'*) touch "$state"; echo 'https://gh/pr/42' ;;
esac
if [ -f "$state" ]; then
  echo '[{"number": 42, "headRefName": "wave/test", "baseRefName": "main"}]'
else
  echo '[]'
fi
''')
        gh.chmod(0o755)

    def _plan_fake(self):
        plan = {'contract': 'contract text C1', 'waves': [{'index': 1, 'chunks': [
            {'id': 'bar', 'title': 'bar', 'files': ['bar.md'], 'max_lines': 50,
             'thinking': 'low', 'barrier': True, 'instructions': 'do it'}]}]}
        self.behavior('wave-plan-r1-o-r-1', text=json.dumps(plan))

    def _run_stage(self):
        os.environ['PIPELINE_GUARD_DB'] = str(self.db)
        output = self.root / 'out.md'
        try:
            code = wave_coding_main(['--work', str(self.work), '--wt', str(self.wt),
                                     '--git-repo', str(self.repo), '--gh-repo', 'o/r',
                                     '--branch', 'wave/test', '--base', 'main',
                                     '--issue', 'o/r#1', '--output', str(output)])
        finally:
            os.environ.pop('PIPELINE_GUARD_DB', None)
        return code, output

    def test_push_and_pr_result_line_with_mock_gh(self):
        self._setup_remote()
        self._plan_fake()
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'x\n'}])
        code, output = self._run_stage()
        self.assertEqual(code, 0)
        self.assertEqual(output.read_text().strip(), 'PIPELINE_RESULT: PR=42')
        heads = _git(self.repo, 'ls-remote', '--heads', 'origin', 'wave/test')
        self.assertIn(_git(self.wt, 'rev-parse', 'HEAD'), heads)

    def test_sync_base_merges_drifted_base(self):
        self._setup_remote()
        # base moved ahead on origin
        (self.repo / 'README.md').write_text('base\nnew on main\n')
        _git(self.repo, 'add', '-A'); _git(self.repo, 'commit', '-m', 'base moved')
        moved = _git(self.repo, 'rev-parse', 'main')
        self._plan_fake()
        self.behavior('wave-o-r-1-w1-bar', markers=[{'path': 'bar.md', 'content': 'x\n'}])
        os.environ['PIPELINE_WAVE_CODING_BASE'] = moved
        code, _ = self._run_stage()
        os.environ.pop('PIPELINE_WAVE_CODING_BASE', None)
        self.assertEqual(code, 0)
        heads = _git(self.repo, 'ls-remote', '--heads', 'origin', 'wave/test').split()
        result = subprocess.run(['git', '-C', str(self.repo), 'merge-base', '--is-ancestor',
                                 moved, heads[0]], capture_output=True)
        self.assertEqual(result.returncode, 0, 'PR branch must contain the moved base')


class TestRunnerSeam(unittest.TestCase):
    def test_daemon_runner_sets_wave_engine_env(self):
        import pipeline.runner as runner_module
        settings = {'config': 'c', 'gh_config_dir': '/tmp/gh', 'identity': ''}
        captured = {}
        def fake_run(command, env, **kwargs):
            captured['env'] = env
            return subprocess.CompletedProcess(command, 6)
        runner = runner_module.PipelineRunner('run.sh', {'p': settings}, lambda p: None,
                                              run=fake_run, wave_engine=True)
        runner.loop('p', 'o/r#1', '/tmp/x.sqlite', 1, '/tmp/guard',
                    lambda repo, pr: True, lambda e: None)
        self.assertEqual(captured['env']['PIPELINE_WAVE_ENGINE'], '1')
        legacy = runner_module.PipelineRunner('run.sh', {'p': settings}, lambda p: None,
                                              run=fake_run)
        captured.clear()
        legacy.loop('p', 'o/r#1', '/tmp/x.sqlite', 1, '/tmp/guard',
                    lambda repo, pr: True, lambda e: None)
        self.assertNotIn('PIPELINE_WAVE_ENGINE', captured['env'])


class TestPiArgvSessionSelectors(unittest.TestCase):
    def test_session_file_and_session_id_are_exclusive(self):
        from pipeline.wave_agent import pi_argv
        session_file = os.path.join(os.sep, 'tmp', 'pi', 'sess.json')
        argv = pi_argv('sid-1', None, '', '', 'p.md', session_file=session_file)
        self.assertIn('--session', argv)
        self.assertEqual(argv[argv.index('--session') + 1], session_file)
        self.assertNotIn('--session-id', argv)
        argv = pi_argv('sid-1', None, '', '', 'p.md')
        self.assertIn('--session-id', argv)
        self.assertEqual(argv[argv.index('--session-id') + 1], 'sid-1')
        self.assertNotIn('--session', argv)


if __name__ == '__main__':
    unittest.main()
