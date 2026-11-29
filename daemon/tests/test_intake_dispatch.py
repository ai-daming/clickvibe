import json
import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline,Store
from pipeline.store import Store as EventStore
from pipeline.channels.feishu.listener import EventReceiver
from pipeline.dispatch import Dispatcher
from pipeline.event_worker import process_one
from pipeline.intake import IntakeStore
from pipeline.intake_flow import IntakeFlow


class GitHub:
    def __init__(self): self.created=[]; self.projects={'p':{'repositories':['a/r']}}
    def create_issue(self,*args,**kwargs): self.created.append(args); return 'a/r#1'
    def append_note(self,*args): pass


class Channel:
    def __init__(self): self.replies=[]
    def create_thread(self,bot,tenant,message,text,request): return message,'thread'
    def reply(self,*args): self.replies.append(args)


class IntakeDispatchTest(unittest.TestCase):
    def test_group_post_mention_creates_intake_and_replies_in_thread(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'db'
            events, tasks, intakes = EventStore(path), Store(path), IntakeStore(path)
            channel, github = Channel(), GitHub()
            flow = IntakeFlow(intakes, channel, lambda *args: 'supplement', lambda *args: None)
            bots = {'b': {'tenant': 't', 'open_id': 'bot', 'groups': {'g': 'p'}}}
            dispatcher = Dispatcher({'bots': bots, 'projects': {'p': {'repositories': ['a/r']}}},
                                    Pipeline(tasks, github, channel), channel, intake=flow)
            receiver = EventReceiver(events, bots)
            post = {'title': '', 'content': [
                [{'tag': 'at', 'user_id': '@_user_1', 'user_name': '小苹果'},
                 {'tag': 'text', 'text': ' 统一模型名'}],
                [{'tag': 'text', 'text': '1. 支持 GLM'}],
                [{'tag': 'text', 'text': '2. 识别图片能力'}],
            ]}
            raw = {'header': {'event_id': 'e', 'tenant_key': 't'}, 'event': {
                'sender': {'sender_type': 'user', 'sender_id': {'open_id': 'u'}},
                'message': {'message_id': 'root', 'chat_id': 'g', 'message_type': 'post',
                            'content': json.dumps(post),
                            'mentions': [{'id': {'open_id': 'bot'}, 'key': '@_user_1'}]},
            }}

            self.assertTrue(receiver.receive('b', raw))
            self.assertFalse(receiver.receive('b', raw))
            self.assertEqual(process_one(events, 'event', dispatcher.receive), 'done')
            intake = intakes.by_thread('feishu', 'b', 't', 'g', 'thread')
            self.assertEqual(intake['request_text'], '统一模型名\n1. 支持 GLM\n2. 识别图片能力')
            self.assertIn('继续补充', intake['initial_reply'])
            self.assertEqual(github.created, [])

    def test_log_waits_for_upload_after_issue_creation(self):
        from pipeline.intake_promotion import promote
        from pipeline.manual_attachments import check_manual
        from pipeline.intake_notes import sync_manual_notes
        from pipeline.store import Store as Events
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; gh=GitHub(); channel=Channel(); tasks=Store(path); EventStore(path); intake=IntakeStore(path); Events(path)
            pipeline=Pipeline(tasks,gh,channel); file=Path(tmp)/'server.log'; file.write_bytes(b'original log')
            url='https://github.com/user-attachments/files/1/server.log'
            def publish(item,files):
                for f in files: intake.require_manual_upload(item['id'],f['message_id'])
                return {'published':[],'manual':files}
            checks=[]
            def verify(i):
                checks.append(True)
                return check_manual(intake,i['id'],lambda issue:([url] if len(checks)>1 else []),lambda url,size:b'original log',
                                    sync_notes=lambda current:sync_manual_notes(intake,current,gh))
            flow=IntakeFlow(intake,channel,lambda i,t,h:'complete' if t=='说完了' else 'supplement',
                lambda i,items:promote(i,intake,pipeline,publish),save_resource=lambda *args:file,
                check_manual=verify)
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/r']}}}
            dispatcher=Dispatcher(config,pipeline,channel,intake=flow)
            request={'tenant':'t','chat':'g','message_id':'root','sender':'u','text':'修复错误','thread':None,'mentioned':True}
            dispatcher.receive('b',request)
            dispatcher.receive('b',{**request,'message_id':'file','thread':'thread','text':'','mentioned':False,
                                    'attachment':{'type':'file','key':'k','name':'server.log'}})
            self.assertEqual(len(gh.created),0)
            dispatcher.receive('b',{**request,'message_id':'done','thread':'thread','text':'说完了','mentioned':False})
            current=intake.by_thread('feishu','b','t','g','thread'); flow.promote_ready(current)
            self.assertEqual(len(gh.created),1)
            self.assertEqual(intake.get(current['id'])['state'],'manual_upload')
            self.assertIsNone(tasks.claim_spec('worker'))
            dispatcher.receive('b',{**request,'message_id':'more','thread':'thread','text':'另外保留历史','mentioned':False})
            dispatcher.receive('b',{**request,'message_id':'uploaded','thread':'thread','text':'上传好了','mentioned':False})
            self.assertEqual(intake.get(current['id'])['state'],'promoted')
            self.assertEqual(tasks.claim_spec('worker')['issue'],'a/r#1')
            self.assertIn('另外保留历史',tasks.transcript(1))
    def test_existing_bound_issue_redirects_without_new_intake(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; gh=GitHub(); channel=Channel(); tasks=Store(path); EventStore(path); intake=IntakeStore(path)
            old,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'old','sender':'u',
                               'project':'p','text':'old','issue':'a/r#8'})
            tasks.bind(old['id'],'old','old-thread')
            flow=IntakeFlow(intake,channel,lambda *args:'supplement',lambda *args:None)
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/r']}}}
            dispatcher=Dispatcher(config,Pipeline(tasks,gh,channel),channel,intake=flow)
            dispatcher.receive('b',{'tenant':'t','chat':'g','message_id':'new','sender':'u','text':'a/r#8','thread':None,'mentioned':True})
            self.assertEqual(len(channel.replies),1)
            self.assertIn('原话题',channel.replies[0][1])
            self.assertIsNone(intake.by_thread('feishu','b','t','g','thread'))
    def test_confirmation_creates_one_issue_and_starts_spec(self):
        from pipeline.intake_promotion import promote
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; gh=GitHub(); channel=Channel(); tasks=Store(path); EventStore(path); intake=IntakeStore(path)
            pipeline=Pipeline(tasks,gh,channel)
            flow=IntakeFlow(intake,channel,lambda i,text,h:'complete' if text=='说完了' else 'supplement',
                lambda i,items:promote(i,intake,pipeline,lambda intake,files:{'published':[],'manual':[]}))
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/r']}}}
            dispatcher=Dispatcher(config,pipeline,channel,intake=flow)
            request={'tenant':'t','chat':'g','message_id':'root','sender':'u','text':'加导出','thread':None,'mentioned':True}
            dispatcher.receive('b',request)
            dispatcher.receive('b',{**request,'message_id':'more','thread':'thread','text':'包括历史','mentioned':False})
            self.assertEqual(len(gh.created),0)
            dispatcher.receive('b',{**request,'message_id':'done','thread':'thread','text':'说完了','mentioned':False})
            flow.promote_ready(intake.by_thread('feishu','b','t','g','thread'))
            self.assertEqual(len(gh.created),1)
            self.assertIn('包括历史',gh.created[0][1])
            self.assertEqual(tasks.task(1)['thread'],'thread')
            self.assertEqual(tasks.claim_spec('worker')['issue'],'a/r#1')
            dispatcher.receive('b',{**request,'message_id':'done','thread':'thread','text':'说完了','mentioned':False})
            self.assertEqual(tasks.task(1)['revision'],1)
    def test_intake_owns_thread_until_explicit_completion(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; gh=GitHub(); channel=Channel(); tasks=Store(path); EventStore(path); intake=IntakeStore(path)
            flow=IntakeFlow(intake,channel,lambda intake,text,history:'complete' if text=='说完了' else 'supplement',lambda *args:None)
            config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/r']}}}
            dispatcher=Dispatcher(config,Pipeline(tasks,gh,channel),channel,intake=flow)
            request={'tenant':'t','chat':'g','message_id':'root','sender':'u','text':'加导出','thread':None,'mentioned':True}
            dispatcher.receive('b',request)
            self.assertEqual(gh.created,[])
            dispatcher.receive('b',{**request,'message_id':'more','thread':'thread','text':'历史也要','mentioned':False})
            item=intake.by_thread('feishu','b','t','g','thread')
            self.assertEqual(intake.messages(item['id'])[0]['text'],'历史也要')
            self.assertEqual(gh.created,[])
