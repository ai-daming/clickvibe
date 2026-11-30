import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline,Store
from pipeline.dispatch import Dispatcher
from pipeline.resume_intent import wants_resume


class Channel:
    def __init__(self): self.sent=[]
    def reply(self,task,text,key): self.sent.append((text,key))


class GitHub:
    def __init__(self): self.notes=[]
    def append_note(self,*args): self.notes.append(args)


class ResumeTest(unittest.TestCase):
    def test_plain_resume_requests_work_without_a_model(self):
        for text in ('继续','恢复'):
            with self.subTest(text=text):
                self.assertTrue(wants_resume({},text))
        for text in ('那恢复吧','继续处理','麻烦继续处理','恢复之后增加导出','1','👍','恢复 '):
            with self.subTest(text=text):
                self.assertFalse(wants_resume({},text))

    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.store=Store(Path(self.tmp.name)/'db'); self.channel=Channel(); self.gh=GitHub()
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                 'project':'p','text':'处理 issue','issue':'a/repo#14'}
        self.task,_=self.store.begin(request); self.store.bind(self.task['id'],'root','thread')
        self.store.claim_spec('s')
        self.log=Path(self.tmp.name)/'log'; self.log.write_text('ERROR: Spec Agent 缺失有效结果\n')
        self.store.register_spec_process(self.task['id'],'s',1,123,'marker','events',str(self.log))
        self.store.mark_spec_uncertain(self.task['id'],'s',1)
        cfg={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
        self.dispatch=Dispatcher(cfg,Pipeline(self.store,self.gh,self.channel),self.channel,
                                 resume_intent=wants_resume,is_alive=lambda *args:False)
        self.message={'tenant':'t','chat':'g','thread':'thread','message_id':'reply','sender':'other','text':'继续','mentioned':False}

    def test_safe_interruption_resumes_once_without_creating_issue_comment(self):
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'spec')
        self.assertIsNotNone(self.store.claim_spec('next'))
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.gh.notes,[])
        self.assertIn('恢复',self.channel.sent[0][0])
        self.assertEqual(self.channel.sent[0][1],self.channel.sent[-1][1])

    def test_other_messages_receive_same_prompt_without_changes(self):
        for index,text in enumerate(('1','今天天气真好','麻烦继续处理，也要保留历史记录')):
            self.dispatch.receive('b',{**self.message,'message_id':f'm{index}','text':text})
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertEqual(self.gh.notes,[])
        self.assertEqual(len({text for text,_ in self.channel.sent}),1)
        self.assertIn('恢复',self.channel.sent[0][0]); self.assertIn('继续',self.channel.sent[0][0])
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'finished','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        self.dispatch.receive('b',{**self.message,'message_id':'after','text':'天气真好'})
        self.assertEqual(self.channel.sent[-1][0],self.channel.sent[0][0])

    def test_ambiguous_external_effect_remains_stopped(self):
        self.log.write_text('GitHub request timed out')
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertIn('核对',self.channel.sent[-1][0])
        self.assertIsNone(self.store.claim_spec('next'))

    def test_executor_can_mark_other_prepublication_failure_retryable(self):
        self.log.write_text('agent failed')
        with self.store.connection() as db:
            db.execute('UPDATE spec_claims SET event_path=? WHERE task_id=?',(str(Path(self.tmp.name)/'events'),self.task['id']))
        (Path(self.tmp.name)/'events').write_text('{"stage":"spec","status":"retryable"}\n')
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'spec')

    def test_model_error_event_before_retryable_is_safe_to_resume(self):
        with self.store.connection() as db:
            db.execute('UPDATE spec_claims SET event_path=? WHERE task_id=?',(str(Path(self.tmp.name)/'events'),self.task['id']))
        (Path(self.tmp.name)/'events').write_text('{"stage":"model","status":"error","detail":"402"}\n{"stage":"spec","status":"retryable"}\n')
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'spec')

    def test_running_process_is_not_restarted(self):
        self.dispatch.is_alive=lambda *args:True
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertIn('运行',self.channel.sent[-1][0])

    def test_non_resume_reply_does_not_change_interrupted_task(self):
        self.message['text']='历史数据也要保留'
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertEqual(self.gh.notes,[])

    def test_failed_spec_can_resume_after_delivery_started(self):
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'finished','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'spec')
        self.assertEqual(self.gh.notes,[])
        self.assertIn('恢复',self.channel.sent[-1][0])

    def test_failed_spec_after_delivery_does_not_restart_live_process(self):
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'finished','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        self.dispatch.is_alive=lambda *args:True
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertIn('运行',self.channel.sent[-1][0])

    def test_spec_resume_does_not_bypass_uncertain_development_job(self):
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'reconcile','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertIn('核对',self.channel.sent[-1][0])

    def test_non_resume_message_after_delivery_does_not_change_task(self):
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'finished','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        self.message['text']='额外加个导出'
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertEqual(self.gh.notes,[])
        self.assertIn('继续',self.channel.sent[-1][0])
        self.assertIn('恢复',self.channel.sent[-1][0])

    def test_old_rejected_resume_message_is_not_replayed_after_restart(self):
        import hashlib
        from pipeline.store import Store as Outbox
        outbox=Outbox(self.store.path)
        with self.store.connection() as db:
            db.execute("INSERT INTO jobs(task_id,issue,revision,state,worker,pid) VALUES(?,? ,1,'finished','dev',1234)",
                       (self.task['id'],'a/repo#14'))
        key=hashlib.sha256(f"delivery-started:{self.task['id']}:{self.message['message_id']}".encode()).hexdigest()[:40]
        outbox.queue_message('b','t',key,'root',{'text':'已进入开发'})
        self.dispatch.receive('b',self.message)
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.assertEqual(self.channel.sent,[])
