"""Exercise the actual service process with isolated GitHub/Feishu/Wave fixtures."""
import datetime
import importlib.util
import json
import os
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from contextlib import closing
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from pipeline.scope import workspace_scope
from pipeline.store import Store as Events

ROOT = Path(__file__).resolve().parents[1]
MODEL_HELPER = Path(__file__).resolve().parent / 'auto_discovery_wave_model.py'
spec = importlib.util.spec_from_file_location('service_fixture', ROOT / 'skills/issue-pr-pipeline/tests/test_pipeline.py')
fixture_module = importlib.util.module_from_spec(spec); spec.loader.exec_module(fixture_module)


# Real bare-Git-backed GitHub fake: PR head/base/state derive from the actual
# remote refs; merge only with the reviewed --match-head-commit, verified
# fast-forward ancestry, and an atomic update-ref of dev (GitHub marks the PR
# MERGED only after that ref update succeeded).
GH_FAKE = r'''#!/bin/bash
echo "$*" >> "$CALLS"
if [[ "$1" == "api" && "$2" == "user" ]]; then echo dev; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues/1/comments?"* ]]; then echo '[]'; exit 0; fi
if [[ "$1" == "api" && "$2" == "--paginate" && "$3" == "--slurp" ]]; then
  if [ -s "$COMMENT_STORE" ]; then jq -sc '[.]' "$COMMENT_STORE"; else echo '[[]]'; fi
  exit 0
fi
if [[ "$1" == "api" && "$2" == "repos/owner/repo/issues/1" ]]; then cat "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues?"* ]]; then jq -s . "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "issue" && "$2" == "comment" ]]; then
  id="$(date +%s)$RANDOM"
  if [[ "$*" == *"--body-file -"* ]]; then
    body="$(cat)"
    jq -nc --arg id "$id" --arg body "$body" '{id:($id|tonumber),body:$body,user:{login:"dev"}}' >> "$COMMENT_STORE"
  elif [[ "$*" == *"--body-file"* ]]; then
    while [[ $# -gt 1 && "$1" != "--body-file" ]]; do shift; done
    jq -Rsc --arg id "$id" '{id:($id|tonumber),body:.,user:{login:"dev"}}' "$2" >> "$COMMENT_STORE"
  elif [[ "$*" == *"--body"* ]]; then
    while [[ $# -gt 1 && "$1" != "--body" ]]; do shift; done
    jq -nc --arg id "$id" --arg body "$2" '{id:($id|tonumber),body:$body,user:{login:"dev"}}' >> "$COMMENT_STORE"
  fi
  exit 0
fi
if [[ "$1" == "issue" && "$2" == "view" ]]; then exit 0; fi
if [[ "$1" == "pr" && "$2" == "checks" ]]; then
  echo '[{"name":"fixture-check","state":"SUCCESS","bucket":"pass"}]'; exit 0
fi
branch="$(git --git-dir "$REMOTE_GIT" for-each-ref --format='%(refname:short)' refs/heads/agent/ | head -n 1)"
if [[ "$1" == "pr" && "$2" == "create" ]]; then
  if [ -e "$PR_STATE_DIR/pr-number" ]; then echo "fixture: PR already exists" >&2; exit 1; fi
  echo 42 > "$PR_STATE_DIR/pr-number"
  echo "https://github.com/owner/repo/pull/42"; exit 0
fi
if [[ "$1" == "pr" && "$2" == "list" ]]; then
  if [ ! -e "$PR_STATE_DIR/pr-number" ]; then echo '[]'; exit 0; fi
  head="$(git --git-dir "$REMOTE_GIT" rev-parse "refs/heads/$branch")"
  jq -nc --arg head "$head" --arg branch "$branch" \
    '[{number:42,headRefName:$branch,baseRefName:"dev",headRefOid:$head}]'
  exit 0
fi
if [[ "$1" == "pr" && "$2" == "view" ]]; then
  if [ ! -e "$PR_STATE_DIR/pr-number" ]; then echo "fixture: no PR" >&2; exit 1; fi
  head="$(git --git-dir "$REMOTE_GIT" rev-parse "refs/heads/$branch")"
  base="$(git --git-dir "$REMOTE_GIT" rev-parse refs/heads/dev)"
  if [ -e "$PR_STATE_DIR/merged" ]; then state=MERGED; else state=OPEN; fi
  if [[ "$*" == *"--json state"* ]]; then echo "$state"; exit 0; fi
  if [[ "$*" == *"headRefOid,baseRefOid,state"* ]]; then
    jq -nc --arg h "$head" --arg b "$base" --arg s "$state" \
      '{headRefOid:$h,baseRefOid:$b,state:$s}'; exit 0
  fi
  if [[ "$*" == *"isCrossRepository"* ]]; then
    jq -nc --arg h "$head" --arg b "$base" --arg s "$state" --arg br "$branch" \
      '{number:42,headRefName:$br,baseRefName:"dev",headRefOid:$h,baseRefOid:$b,state:$s,isCrossRepository:false}'
    exit 0
  fi
  if [[ "$*" == *"headRefOid"* ]]; then echo "$head"; exit 0; fi
  if [[ "$*" == *"baseRefOid"* ]]; then echo "$base"; exit 0; fi
  if [[ "$*" == *"baseRefName"* ]]; then echo dev; exit 0; fi
  exit 0
fi
if [[ "$1" == "pr" && "$2" == "merge" ]]; then
  want=""
  while [[ $# -gt 1 ]]; do
    if [[ "$1" == "--match-head-commit" ]]; then want="$2"; fi
    shift
  done
  cur="$(git --git-dir "$REMOTE_GIT" rev-parse "refs/heads/$branch")"
  if [ "$want" != "$cur" ]; then echo "fixture: PR head moved" >&2; exit 1; fi
  git --git-dir "$REMOTE_GIT" merge-base --is-ancestor refs/heads/dev "refs/heads/$branch" \
    || { echo "fixture: merge is not a fast-forward of dev" >&2; exit 1; }
  old="$(git --git-dir "$REMOTE_GIT" rev-parse refs/heads/dev)"
  git --git-dir "$REMOTE_GIT" update-ref refs/heads/dev "$cur" "$old" || exit 1
  echo "$cur" > "$PR_STATE_DIR/merged"
  exit 0
fi
exit 0
'''


class SimulatedFeishu(BaseHTTPRequestHandler):
    sent = []
    def log_message(self, *args): pass
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        type(self).sent.append((self.path, body))
        if '/auth/v3/' in self.path:
            result = {'code': 0, 'tenant_access_token': 'test-token', 'expire': 3600}
        else:
            result = {'code': 0, 'data': {'message_id': f'm{len(type(self).sent)}', 'root_id': 'root', 'thread_id': 'thread'}}
        data = json.dumps(result).encode(); self.send_response(200); self.send_header('Content-Length', str(len(data)))
        self.end_headers(); self.wfile.write(data)


def dump_diagnostics(tmp, process, stderr_path, db_path):
    """Bounded, secret-free failure evidence; runs BEFORE any cleanup."""
    lines = [f'DIAGNOSTIC process rc={process.poll() if process else None}']
    if db_path and Path(db_path).exists():
        try:
            with closing(sqlite3.connect(f'file:{db_path}?mode=ro', uri=True, timeout=1)) as db:
                db.row_factory = sqlite3.Row
                for row in db.execute("SELECT state,revision,analyzed_revision,thread,retry_error"
                                      " FROM tasks WHERE issue='owner/repo#1'"):
                    lines.append(f'task {dict(row)}')
                for row in db.execute('SELECT state,pid,worker,revision FROM spec_claims'):
                    lines.append(f'spec_claim {dict(row)}')
                for row in db.execute('SELECT id,state,revision FROM jobs'):
                    lines.append(f'job {dict(row)}')
        except Exception as exc:
            lines.append(f'state read failed: {type(exc).__name__}')
    if stderr_path and Path(stderr_path).exists():
        tail = Path(stderr_path).read_text(errors='replace').splitlines()[-40:]
        lines.append('daemon stderr tail:\n' + '\n'.join(tail))
    for pattern in ('runs/job-*/execution.log', 'runs/spec-*/execution.log'):
        for log in sorted(Path(tmp).glob(pattern)):
            tail = log.read_text(errors='replace').splitlines()[-45:]
            lines.append(f'{log.parent.name}/{log.name} tail:\n' + '\n'.join(tail))
    print('\n'.join(lines))


class AutoDiscoveryServiceTest(unittest.TestCase):
    def test_service_polls_then_advances_reply_to_guarded_merge(self):
        fixture = fixture_module.PipelineTest('runTest'); fixture.setUp()
        server = ThreadingHTTPServer(('127.0.0.1', 0), SimulatedFeishu); SimulatedFeishu.sent = []
        thread = threading.Thread(target=server.serve_forever, daemon=True); thread.start()
        process = None
        tmp = tempfile.mkdtemp(prefix='auto-discovery-service-')
        stderr_path = Path(tmp) / 'daemon-stderr.log'
        path = Path(tmp) / 'state.db'
        try:
            fixture.initialize_repo()
            subprocess.run(['git', '-C', str(fixture.repo), 'config', 'user.name', 'Fixture identity'], check=True)
            subprocess.run(['git', '-C', str(fixture.repo), 'config', 'user.email', 'fixture@example.invalid'], check=True)
            # minimal tracked unittest the reviewers must execute at the
            # proposed candidate head: the Wave worker file with exact content
            tests = fixture.repo / 'tests'
            tests.mkdir()
            (tests / '__init__.py').touch()
            (tests / 'test_delivery.py').write_text(
                'from pathlib import Path\nimport unittest\n'
                'class DeliveryTest(unittest.TestCase):\n'
                '    def test_schema(self):\n'
                '        self.assertEqual(Path("schema.txt").read_text(), "schema\\n")\n')
            subprocess.run(['git', '-C', str(fixture.repo), 'add', 'tests'], check=True)
            subprocess.run(['git', '-C', str(fixture.repo), 'commit', '-qm', 'tracked fixture validation'], check=True)
            remote = fixture.root / 'remote.git'
            subprocess.run(['git', 'clone', '-q', '--bare', str(fixture.repo), str(remote)], check=True)
            subprocess.run(['git', '-C', str(fixture.repo), 'remote', 'add', 'origin', str(remote)], check=True)
            subprocess.run(['git', '-C', str(fixture.repo), 'push', '-q', 'origin', 'HEAD:dev'], check=True)
            issue = {'number': 1, 'created_at': (datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=3)).strftime('%Y-%m-%dT%H:%M:%SZ'),
                     'updated_at': '2026-11-13T00:00:00Z', 'state': 'open', 'title': '外部需求',
                     'body': '是否包含历史记录尚未确定', 'user': {'login': 'alice'}}
            issue_file = fixture.root / 'issue.json'; issue_file.write_text(json.dumps(issue))
            fixture.gh.write_text(GH_FAKE); fixture.gh.chmod(0o755)
            shutil.copy2(MODEL_HELPER, fixture.bin / 'pi')
            (fixture.bin / 'pi').chmod(0o755)
            fake_sdk = fixture.root / 'lark_oapi.py'
            fake_sdk.write_text('''import asyncio,time
class LogLevel: WARNING=30
class Builder:
 def register_p2_im_message_receive_v1(self, callback): return self
 def build(self): return self
class EventDispatcherHandler:
 @staticmethod
 def builder(*args): return Builder()
class Client:
 def __init__(self,*args,**kwargs): pass
 async def _connect(self): pass
 def start(self):
  asyncio.run(self._connect())
  while True: time.sleep(1)
class ws: Client=Client
''')
            cfg = Path(tmp) / 'config.json'
            cfg.write_text(json.dumps({'database': str(path), 'workers': 1, 'poll_interval_seconds': 1, 'enable_intake': False,
              'bots': {'b': {'tenant': 't', 'app_id': 'a', 'open_id': 'bot', 'app_secret_env': 'TEST_SECRET',
                             'domain': f'http://127.0.0.1:{server.server_port}', 'groups': {'g': 'p'}}},
              'merge_policy': 'auto-if-green',
              'projects': {'p': {'repositories': ['owner/repo'], 'identity': 'dev', 'gh_config_dir': str(fixture.root / 'gh'),
                                 'config': str(fixture.config), 'auto_discovery': {'bot': 'b', 'chat': 'g'}}}}))
            scope = workspace_scope({'channel': 'feishu', 'bot': 'b', 'tenant': 't', 'issue': 'owner/repo#1'})
            work = fixture.work / scope / 'issue-1'; question = work / '.dialogue-question.md'
            answer_flag = Path(tmp) / 'answered'
            env = {**fixture.env, 'TEST_SECRET': 'test', 'ISSUE_JSON': str(issue_file),
                   'COMMENT_STORE': str(fixture.root / 'comments.ndjson'),
                   'PR_STATE_DIR': str(fixture.root),
                   'PYTHONPATH': str(fixture.root) + os.pathsep + str(ROOT), 'ANSWER_FLAG': str(answer_flag),
                   'SPEC_QUESTION': str(question), 'SPEC_CONTRACT': str(work / '.dialogue-contract.md'),
                   'REMOTE_GIT': str(remote)}
            with stderr_path.open('wb') as handle:
                process = subprocess.Popen([sys.executable, '-m', 'pipeline', '--config', str(cfg)], cwd=ROOT, env=env,
                                           stdout=subprocess.DEVNULL, stderr=handle)
            deadline = time.monotonic() + 35; task = None
            while time.monotonic() < deadline and process.poll() is None:
                if path.exists():
                    try:
                        with closing(sqlite3.connect(f'file:{path}?mode=ro', uri=True, timeout=1)) as db:
                            db.row_factory = sqlite3.Row
                            task = db.execute("SELECT * FROM tasks WHERE issue='owner/repo#1'").fetchone()
                            if task and task['analyzed_revision'] == 1: break
                    except Exception:
                        pass  # database initialization is concurrent with the test
                time.sleep(.2)
            self.assertIsNotNone(task, 'service did not discover the issue')
            self.assertEqual(task['analyzed_revision'], 1,
                f"service did not analyze the issue; state={task['state']!r} retry_error={task['retry_error']!r}")
            self.assertEqual(task['thread'], 'thread')
            self.assertTrue(any('receive_id_type=chat_id' in url for url, _ in SimulatedFeishu.sent))
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline and not any('历史记录也需要吗' in str(body) for _, body in SimulatedFeishu.sent):
                time.sleep(.1)
            self.assertTrue(any('历史记录也需要吗' in str(body) for _, body in SimulatedFeishu.sent))
            answer_flag.write_text('answered')
            Events(path).receive_event('b', 't', 'answer-event', {'tenant': 't', 'chat': 'g', 'thread': 'thread', 'root': 'root',
                'event_id': 'answer-event', 'message_id': 'answer-message', 'sender': 'ou-user', 'text': '需要历史记录',
                'mentioned': False, 'attachment': None})
            deadline = time.monotonic() + 45
            while time.monotonic() < deadline and process.poll() is None:
                with closing(sqlite3.connect(f'file:{path}?mode=ro', uri=True, timeout=1)) as db:
                    db.row_factory = sqlite3.Row
                    task = db.execute("SELECT * FROM tasks WHERE issue='owner/repo#1'").fetchone()
                if task and task['state'] in ('merged', 'blocked', 'unknown'): break
                time.sleep(.2)
            self.assertIsNotNone(task, 'task row disappeared while waiting for the merge')
            self.assertEqual(task['state'], 'merged',
                f'task stuck at {task["state"]!r} with retry_error={task["retry_error"]!r}')
            calls = fixture.calls.read_text().splitlines()
            creates = [line for line in calls if line.startswith('pr create ')]
            merges = [line for line in calls if line.startswith('pr merge ')]
            checks = [line for line in calls if line.startswith('pr checks ') and '--required' in line]
            self.assertEqual(len(creates), 1, 'PR must be created exactly once')
            self.assertEqual(len(merges), 1, 'exactly one guarded merge attempt is allowed')
            self.assertTrue(checks, 'the required CI checks must be read')
            self.assertLess(calls.index(checks[0]), calls.index(merges[0]),
                            'CI checks must be read before the merge')
            deadline = time.monotonic() + 5
            while time.monotonic() < deadline and not any('已合并' in str(body) for _, body in SimulatedFeishu.sent):
                time.sleep(.1)
            self.assertTrue(any('已合并' in str(body) for _, body in SimulatedFeishu.sent))
            # the guarded merge actually advanced the bare dev ref to the
            # reviewed PR head, and that head contains the worker file
            pr_head = subprocess.check_output(['git', '--git-dir', str(remote), 'rev-parse', 'refs/heads/agent/issue-1'], text=True).strip()
            dev = subprocess.check_output(['git', '--git-dir', str(remote), 'rev-parse', 'refs/heads/dev'], text=True).strip()
            self.assertEqual(dev, pr_head, 'dev ref must equal the reviewed PR head after the guarded merge')
            content = subprocess.check_output(['git', '--git-dir', str(remote), 'show', f'{dev}:schema.txt'], text=True)
            self.assertEqual(content, 'schema\n')
        except Exception:
            dump_diagnostics(tmp, process, stderr_path, path)
            raise
        finally:
            # shut the fixture down BEFORE deleting its paths (cleanup races)
            if process and process.poll() is None:
                process.send_signal(signal.SIGTERM)
                try: process.communicate(timeout=10)
                except subprocess.TimeoutExpired: process.kill(); process.communicate(timeout=5)
            server.shutdown(); server.server_close(); fixture.tearDown()
            shutil.rmtree(tmp, ignore_errors=True)


if __name__ == '__main__':
    unittest.main()
