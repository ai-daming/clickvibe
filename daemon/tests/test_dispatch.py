import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline, Store
from pipeline.dispatch import Dispatcher

class GH:
    def __init__(self): self.created=[]; self.notes=[]
    def create_issue(self,p,t,u,k,repository=None): self.created.append((p,t,u,repository)); return f'{repository or 'a/repo'}#1'
    def append_note(self,*args): self.notes.append(args)
class Channel:
    def __init__(self): self.sent=[]; self.replies=[]
    def create_thread(self, bot, tenant, message, text, request_id):
        self.sent.append((bot,tenant,message,text)); return ('root1','thread1')
    def reply(self,*args): self.replies.append(args)
class DispatchTest(unittest.TestCase):
    def test_messages_after_loop_do_not_change_task_or_post_comments(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); gh=GH(); channel=Channel(); app=Pipeline(db,gh,channel)
            task,_=db.begin({'channel':'feishu','bot':'bot','tenant':'t','chat':'group','message':'root','sender':'u',
                             'project':'p','text':'需求','issue':'a/repo#1'})
            db.bind(task['id'],'root','thread'); db.ready(task['id'],'contract',1); job=db.claim('dev',1)
            cfg={'bots':{'bot':{'tenant':'t','groups':{'group':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            d=Dispatcher(cfg,app,channel)
            msg={'tenant':'t','chat':'group','message_id':'reply','sender':'u','text':'继续','thread':'thread','mentioned':False}
            d.receive('bot',msg)
            self.assertEqual((db.task(task['id'])['state'],db.task(task['id'])['revision']),('running',1))
            self.assertEqual(gh.notes,[]); self.assertIn('新需求',channel.replies[-1][1])
            db.register_process(job['id'],'dev',123,'marker','events','log')
            db.finish_job(job['id'],'dev','blocked',known_stopped=True)
            d.receive('bot',{**msg,'message_id':'reply2','text':'新增需求'})
            self.assertEqual(gh.notes,[]); self.assertEqual(db.task(task['id'])['state'],'blocked')
            d.receive('bot',{**msg,'message_id':'file','text':'','attachment':{'type':'file','name':'a.txt'}})
            self.assertEqual(gh.notes,[]); self.assertIn('恢复',channel.replies[-1][1])

    def test_deferred_preflight_does_not_permanently_lock_spec_discussion(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            task,_=db.begin({'channel':'feishu','bot':'bot','tenant':'t','chat':'group','message':'root','sender':'u',
                             'project':'p','text':'需求','issue':'a/repo#1'})
            db.bind(task['id'],'root','thread'); db.ready(task['id'],'contract',1); job=db.claim('dev',1)
            db.defer_job(job['id'],'dev',True)
            self.assertFalse(db.delivery_started(task['id']))
            self.assertTrue(db.append_reply(task['id'],'m2','u','补充需求'))

    def test_blocked_delivery_can_be_resumed_without_recording_a_new_requirement(self):
        from pipeline.resume_intent import wants_resume
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); gh=GH(); channel=Channel(); app=Pipeline(db,gh,channel)
            task,_=db.begin({'channel':'feishu','bot':'bot','tenant':'t','chat':'group','message':'root','sender':'u',
                             'project':'p','text':'需求','issue':'a/repo#1'})
            db.bind(task['id'],'root','thread'); db.ready(task['id'],'contract',1); job=db.claim('dev',1)
            db.register_process(job['id'],'dev',123,'marker','events','log')
            db.finish_job(job['id'],'dev','blocked',pr='31',known_stopped=True)
            cfg={'bots':{'bot':{'tenant':'t','groups':{'group':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            d=Dispatcher(cfg,app,channel,resume_intent=wants_resume,is_alive=lambda *_:False)
            msg={'tenant':'t','chat':'group','message_id':'reply','sender':'u','text':'恢复','thread':'thread'}
            d.receive('bot',msg); d.receive('bot',msg)
            self.assertEqual(db.task(task['id'])['state'],'spec')
            self.assertEqual(db.task(task['id'])['pr'],'31')
            self.assertEqual(gh.notes,[])
            self.assertIn('恢复',channel.replies[-1][1])

    def test_followup_to_existing_issue_gets_one_text_ack(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); gh=GH(); channel=Channel(); pipeline=Pipeline(db,gh,channel)
            request={'channel':'feishu','bot':'bot','tenant':'t','chat':'group','message':'root','sender':'u',
                     'project':'p','text':'需求','issue':'a/repo#1'}
            task,_=db.begin(request); db.bind(task['id'],'root','thread')
            config={'bots':{'bot':{'tenant':'t','groups':{'group':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            d=Dispatcher(config,pipeline,channel,acknowledge_reply=lambda project,text:'收到，也要记录缓存命中率。')
            msg={'tenant':'t','chat':'group','message_id':'reply','sender':'u','text':'加缓存命中率','thread':'thread','mentioned':False}
            d.receive('bot',msg); d.receive('bot',msg)
            self.assertEqual(len(channel.replies),1)
            self.assertEqual(channel.replies[0][1],'收到，也要记录缓存命中率。')
    def test_bot_routes_group_creates_issue_then_binds_thread(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); gh=GH(); channel=Channel()
            app=Pipeline(db,gh,channel)
            config={'bots':{'bot':{'tenant':'t','groups':{'group':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            dispatcher=Dispatcher(config,app,channel)
            msg={'tenant':'t','chat':'group','message_id':'m1','sender':'ou1','text':'添加导出','thread':None,'mentioned':True}
            task=dispatcher.receive('bot',msg)
            self.assertEqual(task['issue'],'a/repo#1')
            self.assertEqual(task['thread'],'thread1')
            self.assertEqual(gh.created,[('p','添加导出','ou1',None)])
            dispatcher.receive('bot',msg)
            self.assertEqual(len(gh.created),1)
            self.assertEqual(len(channel.sent),1)
            dispatcher.receive('bot',{**msg,'message_id':'m2','thread':'thread1','sender':'ou2','text':'包含旧数据'})
            self.assertEqual(gh.notes[0][2],'ou2')
    def test_concurrent_requests_do_not_create_multiple_threads(self):
        import concurrent.futures, time
        from pipeline.dispatch import BindingInProgress
        class SlowChannel(Channel):
            def create_thread(self,*args):
                time.sleep(.15)
                return super().create_thread(*args)
        with tempfile.TemporaryDirectory() as tmp:
            gh=GH(); channel=SlowChannel(); app=Pipeline(Store(Path(tmp)/'db'),gh,channel)
            cfg={'bots':{'bot':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            d=Dispatcher(cfg,app,channel)
            def call(i):
                msg={'tenant':'t','chat':'g','message_id':f'm{i}','sender':'u','text':'a/repo#1','thread':None,'mentioned':True}
                try: return d.receive('bot',msg)
                except BindingInProgress: return None
            with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
                list(pool.map(call,range(8)))
            self.assertEqual(len(channel.sent),1)

    def test_new_issue_can_target_a_specified_project_repository(self):
        with tempfile.TemporaryDirectory() as tmp:
            gh=GH(); channel=Channel(); app=Pipeline(Store(Path(tmp)/'db'),gh,channel)
            cfg={'bots':{'bot':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo','a/other'],'default_repository':'a/repo'}}}
            task=Dispatcher(cfg,app,channel).receive('bot',{'tenant':'t','chat':'g','message_id':'m','sender':'u','text':'a/other 需要导出','thread':None,'mentioned':True})
            self.assertEqual(task['issue'],'a/other#1')

    def test_non_mention_in_unbound_chat_does_not_create_issue(self):
        with tempfile.TemporaryDirectory() as tmp:
            gh=GH(); channel=Channel(); app=Pipeline(Store(Path(tmp)/'db'),gh,channel)
            d=Dispatcher({'bots':{'bot':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}},app,channel)
            self.assertIsNone(d.receive('bot',{'tenant':'t','chat':'g','message_id':'m','sender':'u','text':'闲聊','thread':None,'mentioned':False}))
            self.assertEqual(gh.created,[])

    def test_wrong_tenant_does_not_create_issue(self):
        with tempfile.TemporaryDirectory() as tmp:
            gh=GH(); channel=Channel(); app=Pipeline(Store(Path(tmp)/'db'),gh,channel)
            d=Dispatcher({'bots':{'bot':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}},app,channel)
            with self.assertRaises(ValueError):
                d.receive('bot',{'tenant':'other','chat':'g','message_id':'m','sender':'u','text':'x','thread':None})
            self.assertEqual(gh.created,[])

if __name__ == '__main__': unittest.main()
