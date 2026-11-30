import json
import tempfile
import unittest
from pathlib import Path
from pipeline.channels.feishu.client import FeishuClient
from pipeline.channels.feishu.channel import FeishuChannel
from pipeline.core import Pipeline, Store
from pipeline.discovery import Discovery
from pipeline.dispatch import Dispatcher
from pipeline.issue_watch import IssueWatch
from pipeline.spec_worker import SpecWorker
from pipeline.development import DevelopmentWorker
from pipeline.store import Store as Events
from pipeline.delivery import deliver_one
from tests.test_discovery import GitHubFake, item


class FlowGitHub(GitHubFake):
    def append_note(self,issue,text,sender,project): pass


class FlowTest(unittest.TestCase):
    def test_spec_receives_current_issue_snapshot_without_internal_traces(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            task,_=store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                                'project':'p','text':'需求','issue':'a/r#1'})
            store.bind(task['id'],'root','thread')
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            gh.items[0]['body']='真实需求正文'
            gh.items[0]['comments']=[{'id':1,'author':'alice','body':'重要补充'},
                                     {'id':2,'author':'robot','body':'🤖 流水线自动生成 · 阶段：state-snapshot\n内部快照'}]
            watch=IssueWatch(store,gh,{'p':{'identity':'robot'}}); watch.initialize(task['id'],gh.items[0]); seen=[]
            class Runner:
                def spec(self,project,issue,transcript,**kwargs):
                    seen.append(transcript); return {'status':'question','text':'请确认'}
            channel=type('Channel',(),{'reply':lambda *args:None})()
            SpecWorker(store,Pipeline(store,gh,channel),Runner(),1,watch).run_one('w')
            self.assertIn('真实需求正文',seen[0]); self.assertIn('重要补充',seen[0])
            self.assertNotIn('内部快照',seen[0])

    def test_external_issue_becomes_thread_spec_question_reply_and_development(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); events=Events(path); github=FlowGitHub(); sent=[]
            github.items=[item(12,'2026-11-13T00:01:00Z')]
            def post(url,headers,body):
                sent.append((url,body))
                if 'receive_id_type=chat_id' in url:
                    return {'code':0,'data':{'message_id':'root'}}
                return {'code':0,'data':{'message_id':f'm{len(sent)}','root_id':'root','thread_id':'thread'}}
            client=FeishuClient('https://open.feishu.cn',lambda:'token',post=post)
            channel=FeishuChannel({('b','t'):client},events)
            projects={'p':{'identity':'dev','repositories':['a/r']}}
            route={'project':'p','repo':'a/r','bot':'b','tenant':'t','chat':'g'}
            clock=['2026-11-13T00:00:00Z']; watch=IssueWatch(tasks,github,projects)
            discovery=Discovery(tasks,github,channel,[route],clock=lambda:clock[0],watch=watch)
            clock[0]='2026-11-13T00:05:00Z'; discovery.scan(route)
            task=discovery.admit_one(); self.assertEqual(task['thread'],'thread')
            pipeline=Pipeline(tasks,github,channel)
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':projects}
            dispatcher=Dispatcher(config,pipeline,channel)
            class Runner:
                def spec(self,project,issue,transcript,**kwargs):
                    if '包含历史' not in transcript:
                        return {'status':'question','text':'需要历史吗？'}
                    return {'status':'ready','contract':'包含历史'}
                def loop(self,*args,**kwargs): return {'status':'blocked','reason':'模拟完成'}
            runner=Runner(); spec=SpecWorker(tasks,pipeline,runner,2,watch)
            self.assertEqual(spec.run_one('spec'),'question')
            self.assertEqual(deliver_one(events,'outbox',channel.send),'sent')
            dispatcher.receive('b',{'tenant':'t','chat':'g','thread':'thread','message_id':'answer',
                                    'sender':'ou-user','text':'包含历史','mentioned':False})
            self.assertEqual(spec.run_one('spec'),'ready')
            dev=DevelopmentWorker(tasks,events,runner,None,None,2,watch=watch)
            self.assertEqual(dev.run_one('dev'),'blocked')
            while deliver_one(events,'outbox',channel.send): pass
            self.assertEqual(tasks.task(task['id'])['state'],'blocked')
            bodies=[json.loads(body['content']) for _,body in sent]
            self.assertTrue(any('需要历史吗' in str(body) for body in bodies))
            self.assertTrue(any('模拟完成' in str(body) for body in bodies))

    def test_unreadable_issue_before_spec_leaves_it_retryable(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); events=Events(path); github=FlowGitHub()
            github.items=[item(1,'2026-11-13T00:01:00Z')]
            from tests.test_discovery import ChannelFake
            channel=ChannelFake(); channel.reply=lambda *args:None
            route={'project':'p','repo':'a/r','bot':'b','tenant':'t','chat':'g'}
            clock=['2026-11-13T00:00:00Z']; watch=IssueWatch(tasks,github,{'p':{'identity':'dev'}})
            discovery=Discovery(tasks,github,channel,[route],clock=lambda:clock[0],watch=watch)
            clock[0]='2026-11-13T00:05:00Z'; discovery.scan(route); task=discovery.admit_one()
            github.issue_snapshot=lambda *args:(_ for _ in ()).throw(ConnectionError())
            runner=object(); worker=SpecWorker(tasks,Pipeline(tasks,github,channel),runner,1,watch)
            self.assertEqual(worker.run_one('s'),'retry')
            self.assertEqual(tasks.task(task['id'])['state'],'spec')
            self.assertEqual(tasks.running_specs(),[])
