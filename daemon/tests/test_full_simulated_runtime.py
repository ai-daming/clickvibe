import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from pipeline.core import Store as Tasks,Pipeline
from pipeline.store import Store as Events
from pipeline.github import GitHub
from pipeline.runner import PipelineRunner
from pipeline.dispatch import Dispatcher
from pipeline.event_worker import process_one
from pipeline.spec_worker import SpecWorker
from pipeline.development import DevelopmentWorker
from pipeline.delivery import deliver_one
from pipeline.channels.feishu.listener import EventReceiver
from pipeline.channels.feishu.client import FeishuClient
from pipeline.channels.feishu.channel import FeishuChannel
from pipeline.scope import workspace_scope

ROOT=Path(__file__).resolve().parents[1]
spec=importlib.util.spec_from_file_location('pipeline_fixture',ROOT/'skills/issue-pr-pipeline/tests/test_pipeline.py')
fixture_module=importlib.util.module_from_spec(spec); spec.loader.exec_module(fixture_module)

def raw_event(e,m,user,text,thread=None,mention=False):
    return {'schema':'2.0','header':{'event_id':e,'tenant_key':'t','event_type':'im.message.receive_v1'},
      'event':{'sender':{'sender_type':'user','sender_id':{'open_id':user}},
               'message':{'chat_id':'g','message_id':m,'thread_id':thread,'message_type':'text',
                          'content':json.dumps({'text':text}),
                          'mentions':[{'key':'@_user_1','id':{'open_id':'bot'}}] if mention else []}}}

@unittest.skipUnless(importlib.util.find_spec('lark_oapi'),'飞书 SDK 未安装')
class FullSimulatedRuntimeTest(unittest.TestCase):
    def test_external_issue_through_sdk_spec_shell_and_guarded_merge(self):
        import lark_oapi as lark
        from lark_oapi.api.im.v1 import P2ImMessageReceiveV1
        from pipeline.discovery import Discovery
        from pipeline.issue_watch import IssueWatch
        fixture=fixture_module.PipelineTest('runTest'); fixture.setUp()
        try:
            old=fixture.gh.read_text()
            issue=json.dumps({'number':1,'created_at':'2026-11-13T00:01:00Z','updated_at':'2026-11-13T00:01:00Z',
                              'state':'open','title':'导出','body':'请实现导出','user':{'login':'alice'}},ensure_ascii=False)
            extra='''if [[ "$1" == "api" && "$2" == "user" ]]; then echo dev; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues/1/comments?"* ]]; then echo '[]'; exit 0; fi
if [[ "$1" == "api" && "$2" == "repos/owner/repo/issues/1" ]]; then cat "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "api" && "$2" == *"/issues?"* ]]; then jq -s . "$ISSUE_JSON"; exit 0; fi
if [[ "$1" == "pr" && "$2" == "view" && "$*" == *"--json state"* ]]; then echo MERGED; exit 0; fi
'''
            fixture.gh.write_text(old.replace('echo "$*" >> "$CALLS"','echo "$*" >> "$CALLS"\n'+extra,1))
            issue_file=fixture.root/'external-issue.json'; issue_file.write_text(issue)
            fixture.env['ISSUE_JSON']=str(issue_file)
            fixture.initialize_repo(); remote=fixture.root/'remote.git'
            subprocess.run(['git','clone','-q','--bare',str(fixture.repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'remote','add','origin',str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'push','-q','origin','HEAD:dev'],check=True)
            with tempfile.TemporaryDirectory() as tmp:
                path=Path(tmp)/'state.db'; tasks=Tasks(path); events=Events(path); sent=[]
                def post(url,headers,body):
                    sent.append((url,body))
                    return {'code':0,'data':{'message_id':'root' if 'receive_id_type=' in url else f'sent-{len(sent)}',
                                              'root_id':'root','thread_id':'thread'}}
                channel=FeishuChannel({('b','t'):FeishuClient('https://open.feishu.cn',lambda:'token',post)},events)
                projects={'p':{'repositories':['owner/repo'],'default_repository':'owner/repo','identity':'dev',
                               'gh_config_dir':str(fixture.root/'gh'),'config':str(fixture.config)}}
                config={'bots':{'b':{'tenant':'t','open_id':'bot','groups':{'g':'p'}}},'projects':projects}
                github=GitHub(projects); watch=IssueWatch(tasks,github,projects)
                route={'project':'p','repo':'owner/repo','bot':'b','tenant':'t','chat':'g'}
                now=['2026-11-13T00:00:00Z']
                discovery=Discovery(tasks,github,channel,[route],clock=lambda:now[0],watch=watch)
                runner=PipelineRunner(fixture_module.SCRIPT,projects,github._verify,register_process=tasks.register_process,
                                      register_spec_process=tasks.register_spec_process,state_dir=tmp)
                pipeline=Pipeline(tasks,github,channel); dispatcher=Dispatcher(config,pipeline,channel)
                receiver=EventReceiver(events,config['bots']); spec_worker=SpecWorker(tasks,pipeline,runner,2,watch)
                dev=DevelopmentWorker(tasks,events,runner,ROOT/'bin/merge-guard',github.is_merged,2,watch=watch)
                with patch.dict(os.environ,fixture.env,clear=True):
                    now[0]='2026-11-13T00:05:00Z'; discovery.scan(route); task=discovery.admit_one()
                    self.assertEqual(task['issue'],'owner/repo#1'); self.assertEqual(task['thread'],'thread')
                    work=fixture.work/workspace_scope(task)/'issue-1'; (work/'logs').mkdir(parents=True,exist_ok=True)
                    os.environ.update(AGENT_TEXT='SPEC_RESULT: QUESTION',AGENT_WRITE_OUTPUT=str(work/'.dialogue-question.md'),AGENT_WRITE_CONTENT='历史记录也需要吗？')
                    self.assertEqual(spec_worker.run_one('spec'),'question')
                    self.assertEqual(deliver_one(events,'delivery',channel.send),'sent')
                    event=raw_event('e2','m2','u2','需要历史','thread')
                    receiver.callback('b',lark)(lark.JSON.unmarshal(json.dumps(event),P2ImMessageReceiveV1))
                    self.assertEqual(process_one(events,'event',dispatcher.receive),'done')
                    os.environ.update(AGENT_TEXT='SPEC_RESULT: READY',AGENT_WRITE_OUTPUT=str(work/'.dialogue-contract.md'),AGENT_WRITE_CONTENT='导出历史记录')
                    self.assertEqual(spec_worker.run_one('spec'),'ready')
                    os.environ.pop('AGENT_WRITE_OUTPUT'); os.environ.pop('AGENT_WRITE_CONTENT')
                    os.environ.update(AGENT_FLOW='1',REMOTE_GIT=str(remote),HEAD_FROM=str(work/'wt'))
                    self.assertEqual(dev.run_one('dev'),'merged')
                    while deliver_one(events,'delivery',channel.send): pass
                self.assertEqual(tasks.task(task['id'])['state'],'merged')
                self.assertTrue(any('receive_id_type=chat_id' in url for url,_ in sent))
                self.assertIn('pr merge',fixture.calls.read_text())
        finally: fixture.tearDown()

    def test_sdk_event_real_shell_fake_external_services_to_merge_feedback(self):
        import lark_oapi as lark
        from lark_oapi.api.im.v1 import P2ImMessageReceiveV1
        fixture=fixture_module.PipelineTest('runTest'); fixture.setUp()
        try:
            old=fixture.gh.read_text()
            extra='''if [[ "$1" == "api" && "$2" == "user" ]]; then echo dev; exit 0; fi
if [[ "$1" == "issue" && "$2" == "create" ]]; then
  title= body=
  while [ "$#" -gt 0 ]; do
    case "$1" in --title) title="$2"; shift 2;; --body) body="$2"; shift 2;; *) shift;; esac
  done
  jq -n --arg title "$title" --arg body "$body" '{number:1,title:$title,body:$body}' > "${TMPDIR}/created-issue.json"
  echo https://github.com/owner/repo/issues/1; exit 0
fi
if [[ "$1" == "issue" && "$2" == "view" && "$*" == *"number,title,body"* ]]; then cat "${TMPDIR}/created-issue.json"; exit 0; fi
if [[ "$1" == "pr" && "$2" == "view" && "$*" == *"--json state"* ]]; then echo MERGED; exit 0; fi
'''
            fixture.gh.write_text(old.replace('echo "$*" >> "$CALLS"','echo "$*" >> "$CALLS"\n'+extra,1))
            fixture.initialize_repo(); remote=fixture.root/'remote.git'
            subprocess.run(['git','clone','-q','--bare',str(fixture.repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'remote','add','origin',str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'push','-q','origin','HEAD:dev'],check=True)
            with tempfile.TemporaryDirectory() as tmp:
                path=Path(tmp)/'state.db'; tasks=Tasks(path); events=Events(path); sent=[]
                def post(url,headers,body):
                    sent.append((url,body))
                    return {'code':0,'data':{'message_id':f'sent-{len(sent)}','root_id':'m1','thread_id':'thread'}}
                client=FeishuClient('https://open.feishu.cn',lambda:'fake-token',post)
                channel=FeishuChannel({('b','t'):client},events)
                projects={'p':{'repositories':['owner/repo'],'default_repository':'owner/repo','identity':'dev',
                               'gh_config_dir':str(fixture.root/'gh'),'config':str(fixture.config)}}
                config={'bots':{'b':{'tenant':'t','open_id':'bot','groups':{'g':'p'}}},'projects':projects}
                gh=GitHub(projects); runner=PipelineRunner(fixture_module.SCRIPT,projects,gh._verify,register_process=tasks.register_process)
                pipeline=Pipeline(tasks,gh,channel); dispatcher=Dispatcher(config,pipeline,channel)
                receiver=EventReceiver(events,config['bots']); spec_worker=SpecWorker(tasks,pipeline,runner)
                dev=DevelopmentWorker(tasks,events,runner,ROOT/'bin/merge-guard',gh.is_merged)
                def ingest(raw): receiver.callback('b',lark)(lark.JSON.unmarshal(json.dumps(raw),P2ImMessageReceiveV1))
                with patch.dict(os.environ,fixture.env,clear=True):
                    ingest(raw_event('e1','m1','u1','@_user_1 导出',mention=True))
                    self.assertEqual(process_one(events,'event',dispatcher.receive),'done')
                    task=tasks.task_by_thread('feishu','b','t','g','thread')
                    work=fixture.work/workspace_scope(task)/'issue-1'; (work/'logs').mkdir(parents=True,exist_ok=True)
                    os.environ.update(AGENT_TEXT='SPEC_RESULT: QUESTION',AGENT_WRITE_OUTPUT=str(work/'.dialogue-question.md'),AGENT_WRITE_CONTENT='历史记录也需要吗？')
                    self.assertEqual(spec_worker.run_one('spec'),'question')
                    self.assertEqual(deliver_one(events,'delivery',channel.send),'sent')
                    ingest(raw_event('e2','m2','u2','需要历史','thread'))
                    self.assertEqual(process_one(events,'event',dispatcher.receive),'done')
                    os.environ.update(AGENT_TEXT='SPEC_RESULT: READY',AGENT_WRITE_OUTPUT=str(work/'.dialogue-contract.md'),AGENT_WRITE_CONTENT='导出历史记录')
                    self.assertEqual(spec_worker.run_one('spec'),'ready')
                    os.environ.pop('AGENT_WRITE_OUTPUT'); os.environ.pop('AGENT_WRITE_CONTENT')
                    os.environ.update(AGENT_FLOW='1',REMOTE_GIT=str(remote),HEAD_FROM=str(work/'wt'))
                    self.assertEqual(dev.run_one('dev'),'merged')
                    while deliver_one(events,'delivery',channel.send): pass
                self.assertEqual(tasks.task(task['id'])['state'],'merged')
                def body_text(item):
                    payload=json.loads(item[1]['content'])
                    return payload['text'] if item[1]['msg_type']=='text' else payload['zh_cn']['content'][0][0]['text']
                bodies=[body_text(item) for item in sent]
                self.assertTrue(any('历史记录也需要吗' in x for x in bodies))
                self.assertTrue(any('已合并' in x for x in bodies))
                self.assertIn('pr merge',fixture.calls.read_text())
        finally: fixture.tearDown()

if __name__=='__main__': unittest.main()
