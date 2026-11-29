import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.issue_watch import IssueWatch
from pipeline.post_merge import resume_merged
from pipeline.scope import session_scope,workspace_scope
from tests.test_discovery import GitHubFake,item


class PostMergeResumeTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.store=Store(Path(self.tmp.name)/'db')
        task,_=self.store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
            'sender':'u','project':'p','text':'Issue','issue':'a/r#1'})
        self.store.bind(task['id'],'root','thread'); self.task=self.store.task(task['id'])
        self.github=GitHubFake(); self.github.items=[item(1,'2026-11-13T00:00:00Z')]
        self.github.is_merged=lambda *args:True
        self.projects={'p':{'identity':'dev'}}; self.watch=IssueWatch(self.store,self.github,self.projects)
        self.watch.initialize(task['id'],self.github.items[0])
        self.store.ready(task['id'],'contract',1); job=self.store.claim('w',2)
        self.store.register_process(job['id'],'w',123,'marker','events','log')
        with self.store.connection() as db:
            db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(task['id'],))
            db.execute("UPDATE tasks SET state='unknown',revision=revision+1 WHERE id=?",(task['id'],))
        self.store.finish_job(job['id'],'w','merged',pr='42')

    def test_explicit_resume_uses_fresh_workspace_and_session(self):
        result=resume_merged(self.store,self.github,self.projects,self.task['id'],'reply-1','u')
        self.assertEqual(result,'resumed')
        resumed=self.store.task(self.task['id'])
        self.assertEqual(resumed['state'],'spec'); self.assertEqual(resumed['run_generation'],1)
        self.assertNotEqual(workspace_scope(resumed),workspace_scope(self.task))
        self.assertNotEqual(session_scope(resumed),session_scope(self.task))
        self.assertEqual(resume_merged(self.store,self.github,self.projects,self.task['id'],'reply-1','u'),'resumed')
        self.assertEqual(self.store.task(self.task['id'])['run_generation'],1)

    def test_closed_issue_requires_reopening_before_resume(self):
        self.github.items[0]['state']='closed'
        self.assertEqual(resume_merged(self.store,self.github,self.projects,self.task['id'],'reply-1','u'),'closed')
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')

    def test_feishu_continue_requires_reconciliation_after_merge(self):
        from pipeline.core import Pipeline
        from pipeline.dispatch import Dispatcher
        calls=[]
        channel=type('Channel',(),{'reply':lambda self,*args:calls.append(args)})()
        config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}}
        dispatcher=Dispatcher(config,Pipeline(self.store,self.github,channel),channel,resume_intent=lambda *_:True,
            resume_merged=lambda task,message:resume_merged(self.store,self.github,self.projects,
                task['id'],message['message_id'],message['sender']))
        message={'tenant':'t','chat':'g','thread':'thread','message_id':'m2','sender':'u','text':'继续处理'}
        dispatcher.receive('b',message)
        self.assertEqual(self.store.task(self.task['id'])['run_generation'],0)
        self.assertIn('核对',str(calls))

    def test_verified_merge_can_resume_when_request_had_unknown_outcome(self):
        with self.store.connection() as db:
            db.execute('UPDATE issue_watches SET merged=0 WHERE task_id=?',(self.task['id'],))
            db.execute("UPDATE jobs SET state='reconcile',merge_in_progress=1,holds_slot=0 WHERE task_id=?",(self.task['id'],))
        self.assertEqual(resume_merged(self.store,self.github,self.projects,self.task['id'],'reply-1','u'),'resumed')
        self.assertEqual(self.store.task(self.task['id'])['run_generation'],1)

    def test_thread_supplement_after_merge_is_not_added_to_task(self):
        from pipeline.core import Pipeline
        from pipeline.dispatch import Dispatcher
        self.github.append_note=lambda *args:None
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET state='merged' WHERE id=?",(self.task['id'],))
        calls=[]; channel=type('Channel',(),{'reply':lambda self,*args:calls.append(args)})()
        config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}}
        dispatcher=Dispatcher(config,Pipeline(self.store,self.github,channel),channel,
            resume_merged=lambda task,message:resume_merged(self.store,self.github,self.projects,
                task['id'],message['message_id'],message['sender']))
        message={'tenant':'t','chat':'g','thread':'thread','message_id':'m2','sender':'u',
                 'text':'还需要包含去年记录'}
        dispatcher.receive('b',message)
        task=self.store.task(self.task['id'])
        self.assertEqual((task['state'],task['run_generation']),('merged',0))
        self.assertNotIn('还需要包含去年记录',self.store.transcript(task['id']))
        self.assertIn('新需求',str(calls))

    def test_supplement_to_closed_merged_issue_waits_for_reopen(self):
        from pipeline.core import Pipeline
        from pipeline.dispatch import Dispatcher
        self.github.append_note=lambda *args:None; self.github.items[0]['state']='closed'
        with self.store.connection() as db:
            db.execute("UPDATE tasks SET state='merged' WHERE id=?",(self.task['id'],))
        calls=[]; channel=type('Channel',(),{'reply':lambda self,*args:calls.append(args)})()
        config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}}
        dispatcher=Dispatcher(config,Pipeline(self.store,self.github,channel),channel,resume_intent=lambda *_:True,
            resume_merged=lambda task,message:resume_merged(self.store,self.github,self.projects,
                task['id'],message['message_id'],message['sender']))
        dispatcher.receive('b',{'tenant':'t','chat':'g','thread':'thread','message_id':'m2','sender':'u','text':'再加一项'})
        self.assertEqual(self.store.task(self.task['id'])['state'],'merged')
        self.assertIn('新需求',str(calls))
        self.github.items[0]['state']='open'
        dispatcher.receive('b',{'tenant':'t','chat':'g','thread':'thread','message_id':'m3','sender':'u','text':'继续'})
        self.assertEqual(self.store.task(self.task['id'])['run_generation'],0)

    def test_replayed_old_reply_does_not_restart_a_merged_issue(self):
        from pipeline.core import Pipeline
        from pipeline.dispatch import Dispatcher
        with self.store.connection() as db:
            db.execute("INSERT INTO messages(task_id,message_id,sender,text,state) VALUES(?,?,?,?,?)",(self.task['id'],'old','u','之前已经处理过的补充','sent'))
            db.execute("UPDATE tasks SET state='merged' WHERE id=?",(self.task['id'],))
        channel=type('Channel',(),{'reply':lambda self,*args:None})()
        config={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}}
        dispatcher=Dispatcher(config,Pipeline(self.store,self.github,channel),channel,
            resume_merged=lambda task,message:resume_merged(self.store,self.github,self.projects,
                task['id'],message['message_id'],message['sender']))
        dispatcher.receive('b',{'tenant':'t','chat':'g','thread':'thread','message_id':'old','sender':'u','text':'之前已经处理过的补充'})
        task=self.store.task(self.task['id'])
        self.assertEqual((task['state'],task['run_generation']),('merged',0))

    def test_prior_intake_message_is_recognized_when_intake_is_disabled(self):
        from pipeline.intake import IntakeStore
        intake=IntakeStore(self.store.path)
        item,_=intake.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                             'sender':'u','project':'p','text':'原始需求'})
        with intake.connect() as db:
            db.execute("INSERT INTO intake_messages(intake_id,message_id,sender,text,intent,received_at) VALUES(?,?,?,?,?,?)",
                       (item['id'],'old-intake','u','旧补充','supplement',1))
        self.assertTrue(self.store.seen_task_message(self.task['id'],'old-intake'))
