"""Exercise the actual service process with isolated GitHub/Feishu fixtures."""
import datetime
from contextlib import closing
import importlib.util
import json
import os
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
from pipeline.scope import workspace_scope
from pipeline.store import Store as Events

ROOT=Path(__file__).resolve().parents[1]
spec=importlib.util.spec_from_file_location('service_fixture',ROOT/'skills/issue-pr-pipeline/tests/test_pipeline.py')
fixture_module=importlib.util.module_from_spec(spec); spec.loader.exec_module(fixture_module)


class SimulatedFeishu(BaseHTTPRequestHandler):
    sent=[]
    def log_message(self,*args): pass
    def do_POST(self):
        body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        type(self).sent.append((self.path,body))
        if '/auth/v3/' in self.path:
            result={'code':0,'tenant_access_token':'test-token','expire':3600}
        else:
            result={'code':0,'data':{'message_id':f'm{len(type(self).sent)}','root_id':'root','thread_id':'thread'}}
        data=json.dumps(result).encode(); self.send_response(200); self.send_header('Content-Length',str(len(data)))
        self.end_headers(); self.wfile.write(data)


class AutoDiscoveryServiceTest(unittest.TestCase):
    def test_service_polls_then_advances_reply_to_guarded_merge(self):
        fixture=fixture_module.PipelineTest('runTest'); fixture.setUp()
        server=ThreadingHTTPServer(('127.0.0.1',0),SimulatedFeishu); SimulatedFeishu.sent=[]
        thread=threading.Thread(target=server.serve_forever,daemon=True); thread.start()
        process=None
        try:
            fixture.initialize_repo(); remote=fixture.root/'remote.git'
            subprocess.run(['git','clone','-q','--bare',str(fixture.repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'remote','add','origin',str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'push','-q','origin','HEAD:dev'],check=True)
            issue={'number':1,'created_at':(datetime.datetime.now(datetime.timezone.utc)+datetime.timedelta(seconds=3)).strftime('%Y-%m-%dT%H:%M:%SZ'),
                   'updated_at':'2026-11-13T00:00:00Z','state':'open','title':'外部需求',
                   'body':'是否包含历史记录尚未确定','user':{'login':'alice'}}
            issue_file=fixture.root/'issue.json'; issue_file.write_text(json.dumps(issue))
            extra='''if [[ "$1" == "api" && "$2" == "user" ]]; then echo dev; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues/1/comments?"* ]]; then echo '[]'; exit 0; fi
if [[ "$1" == "api" && "$2" == "repos/owner/repo/issues/1" ]]; then cat "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues?"* ]]; then jq -s . "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "pr" && "$2" == "view" && "$*" == *"--json state"* ]]; then echo MERGED; exit 0; fi
'''
            old=fixture.gh.read_text(); fixture.gh.write_text(old.replace('echo "$*" >> "$CALLS"','echo "$*" >> "$CALLS"\n'+extra,1))
            agent=fixture.bin/'pi'; old_agent=agent.read_text()
            spec_agent='''for arg in "$@"; do prompt="$arg"; done
if [[ "$prompt" == *"你负责 issue"* ]]; then
 if [ -e "$ANSWER_FLAG" ]; then
  printf '%s\\n' '导出历史记录' > "$SPEC_CONTRACT"
  jq -nc '{type:"message_end",message:{role:"assistant",content:[{type:"text",text:"SPEC_RESULT: READY"}]}}'
 else
  printf '%s\\n' '历史记录也需要吗？' > "$SPEC_QUESTION"
  jq -nc '{type:"message_end",message:{role:"assistant",content:[{type:"text",text:"SPEC_RESULT: QUESTION"}]}}'
 fi
 exit 0
fi
'''
            agent.write_text(old_agent.replace('#!/bin/bash\n','#!/bin/bash\n'+spec_agent,1))
            fake_sdk=fixture.root/'lark_oapi.py'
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
            with tempfile.TemporaryDirectory() as tmp:
                path=Path(tmp)/'state.db'; cfg=Path(tmp)/'config.json'
                cfg.write_text(json.dumps({'database':str(path),'workers':1,'poll_interval_seconds':1,'enable_intake':False,
                  'bots':{'b':{'tenant':'t','app_id':'a','open_id':'bot','app_secret_env':'TEST_SECRET',
                                'domain':f'http://127.0.0.1:{server.server_port}','groups':{'g':'p'}}},
                  'projects':{'p':{'repositories':['owner/repo'],'identity':'dev','gh_config_dir':str(fixture.root/'gh'),
                                   'config':str(fixture.config),'auto_discovery':{'bot':'b','chat':'g'}}}}))
                scope=workspace_scope({'channel':'feishu','bot':'b','tenant':'t','issue':'owner/repo#1'})
                work=fixture.work/scope/'issue-1'; question=work/'.dialogue-question.md'
                answer_flag=Path(tmp)/'answered'
                env={**fixture.env,'TEST_SECRET':'test','ISSUE_JSON':str(issue_file),
                     'PYTHONPATH':str(fixture.root)+os.pathsep+str(ROOT),'ANSWER_FLAG':str(answer_flag),
                     'SPEC_QUESTION':str(question),'SPEC_CONTRACT':str(work/'.dialogue-contract.md'),
                     'AGENT_FLOW':'1','REMOTE_GIT':str(remote),'HEAD_FROM':str(work/'wt')}
                process=subprocess.Popen([sys.executable,'-m','pipeline','--config',str(cfg)],cwd=ROOT,env=env,
                                         stdout=subprocess.DEVNULL,stderr=subprocess.PIPE,text=True)
                deadline=time.monotonic()+35; task=None
                while time.monotonic()<deadline and process.poll() is None:
                    if path.exists():
                        try:
                            with closing(sqlite3.connect(f'file:{path}?mode=ro',uri=True,timeout=1)) as db:
                                db.row_factory=sqlite3.Row
                                task=db.execute("SELECT * FROM tasks WHERE issue='owner/repo#1'").fetchone()
                                if task and task['analyzed_revision']==1: break
                        except Exception:
                            pass  # database initialization is concurrent with the test
                    time.sleep(.2)
                self.assertIsNotNone(task,'service did not discover the issue')
                self.assertEqual(task['analyzed_revision'],1)
                self.assertEqual(task['thread'],'thread')
                self.assertTrue(any('receive_id_type=chat_id' in url for url,_ in SimulatedFeishu.sent))
                deadline=time.monotonic()+5
                while time.monotonic()<deadline and not any('历史记录也需要吗' in str(body) for _,body in SimulatedFeishu.sent):
                    time.sleep(.1)
                self.assertTrue(any('历史记录也需要吗' in str(body) for _,body in SimulatedFeishu.sent))
                answer_flag.write_text('answered')
                Events(path).receive_event('b','t','answer-event',{'tenant':'t','chat':'g','thread':'thread','root':'root',
                    'event_id':'answer-event','message_id':'answer-message','sender':'ou-user','text':'需要历史记录',
                    'mentioned':False,'attachment':None})
                deadline=time.monotonic()+45
                while time.monotonic()<deadline and process.poll() is None:
                    with closing(sqlite3.connect(f'file:{path}?mode=ro',uri=True,timeout=1)) as db:
                        db.row_factory=sqlite3.Row
                        task=db.execute("SELECT * FROM tasks WHERE issue='owner/repo#1'").fetchone()
                    if task and task['state'] in ('merged','blocked','unknown'): break
                    time.sleep(.2)
                self.assertEqual(task['state'],'merged')
                self.assertIn('pr merge',fixture.calls.read_text())
                deadline=time.monotonic()+5
                while time.monotonic()<deadline and not any('已合并' in str(body) for _,body in SimulatedFeishu.sent):
                    time.sleep(.1)
                self.assertTrue(any('已合并' in str(body) for _,body in SimulatedFeishu.sent))
        finally:
            if process and process.poll() is None:
                process.send_signal(signal.SIGTERM)
                try: process.communicate(timeout=10)
                except subprocess.TimeoutExpired: process.kill(); process.communicate(timeout=5)
            server.shutdown(); server.server_close(); fixture.tearDown()
