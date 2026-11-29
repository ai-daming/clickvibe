import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store,Pipeline
from pipeline.store import Store as Events
from pipeline.issue_watch import IssueWatch
from pipeline.task_history import TaskHistory
from pipeline.dispatch import Dispatcher
from pipeline.event_worker import process_one
from tests.test_discovery import GitHubFake,item


class TaskHistoryTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        path=Path(self.tmp.name)/'db'; self.tasks=Store(path); self.events=Events(path); self.github=GitHubFake()
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'github:a/r#1',
                 'sender':'github','project':'p','text':'Issue','issue':'a/r#1'}
        self.task,_=self.tasks.begin(request); self.tasks.bind(self.task['id'],'root','thread')
        self.watch=IssueWatch(self.tasks,self.github,{'p':{'identity':'dev'}})
        self.watch.initialize(self.task['id'],item(1,'2026-11-13T00:00:00Z'))
        self.message={'tenant':'t','chat':'g','thread':'thread','root':'root','message_id':'m2',
                      'event_id':'original','sender':'ou-user','text':'离线补充','mentioned':False,'attachment':None}
        self.history=TaskHistory(self.tasks,read=lambda task:[self.message])

    def test_restart_recovers_replies_before_spec_or_queued_development(self):
        self.tasks.ready(self.task['id'],'old contract',1)
        self.history.prepare()
        self.assertIsNone(self.tasks.claim('dev',2))
        self.history.recover_one(self.task['id'])
        self.assertIsNone(self.tasks.claim('dev',2))  # historical event has not been processed
        self.github.append_note=lambda *args:None
        channel=type('Channel',(),{'reply':lambda *args:None})()
        dispatcher=Dispatcher({'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}},
                              Pipeline(self.tasks,self.github,channel),channel)
        self.assertEqual(process_one(self.events,'events',dispatcher.receive),'done')
        self.assertEqual(self.tasks.task(self.task['id'])['state'],'spec')
        self.assertEqual(self.tasks.claim_spec('spec',2)['revision'],2)

    def test_inaccessible_history_keeps_issue_blocked_until_recovery(self):
        self.history.prepare()
        self.history.read=lambda task:(_ for _ in ()).throw(PermissionError())
        with self.assertRaises(PermissionError): self.history.recover_one(self.task['id'])
        self.assertIsNone(self.tasks.claim_spec('spec',2))
        with self.tasks.connection() as db:
            row=db.execute('SELECT history_recovery,history_error FROM issue_watches WHERE task_id=?',(self.task['id'],)).fetchone()
        self.assertEqual(row['history_recovery'],1); self.assertEqual(row['history_error'],'PermissionError')

    def test_one_bot_recovery_does_not_block_other_bot(self):
        self.history.prepare(bot='other')
        self.assertIsNotNone(self.tasks.claim_spec('spec',2))

    def test_disconnected_bot_waits_for_reconnection_then_recovers_history(self):
        self.history.prepare(bot='b',hold=True)
        self.assertEqual(self.history.pending(),[])
        self.assertIsNone(self.tasks.claim_spec('spec',2))
        self.history.connected('b')
        self.assertEqual(self.history.pending(),[self.task['id']])
        self.history.recover_one(self.task['id'])
        self.assertIsNone(self.tasks.claim_spec('spec',2))  # replay still pending

    def test_disconnect_and_reconnect_during_history_read_discards_old_read(self):
        self.history.prepare()
        def read(task):
            self.history.prepare(bot='b',hold=True)
            self.history.connected('b')
            return [self.message]
        self.history.read=read
        self.assertFalse(self.history.recover_one(self.task['id']))
        self.assertEqual(self.history.pending(),[self.task['id']])
        self.assertEqual(self.events.pending_events(),[])

    def test_new_live_reply_waits_for_older_history_to_be_imported(self):
        from pipeline.dispatch import BindingInProgress
        self.history.prepare()
        channel=type('Channel',(),{'reply':lambda *args:None})()
        dispatcher=Dispatcher({'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repo':'a/r'}}},
                              Pipeline(self.tasks,self.github,channel),channel)
        with self.assertRaises(BindingInProgress): dispatcher.receive('b',self.message)

    def test_spec_result_is_not_published_while_history_is_unresolved(self):
        from pipeline.spec_worker import SpecWorker
        channel=type('Channel',(),{'reply':lambda *args:None})()
        history=self.history
        class Runner:
            def spec(inner,*args,**kwargs):
                history.prepare(bot='b',hold=True)
                return {'status':'ready','contract':'stale'}
        worker=SpecWorker(self.tasks,Pipeline(self.tasks,self.github,channel),Runner(),2)
        self.assertEqual(worker.run_one('spec'),'retry')
        self.assertEqual(self.tasks.task(self.task['id'])['state'],'spec')
        self.assertEqual(self.tasks.running_specs(),[])
        self.assertIsNone(self.tasks.claim('dev',2))

    def test_existing_manual_issue_is_also_protected_during_disconnect(self):
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'manual',
                 'sender':'u','project':'p','text':'已有 Issue','issue':'a/r#2'}
        task,_=self.tasks.begin(request); self.tasks.bind(task['id'],'root2','thread2')
        self.history.prepare(bot='b',hold=True)
        self.history.connected('b')
        self.assertIn(task['id'],self.history.pending())
        self.assertEqual(self.watch.check(task['id']),'untracked')

    def test_merged_issue_conversation_recovers_offline_followup(self):
        self.tasks.ready(self.task['id'],'contract',1); job=self.tasks.claim('dev',1)
        self.tasks.finish_job(job['id'],'dev','merged',pr='42')
        self.history.prepare(bot='b',hold=True); self.history.connected('b')
        self.assertIn(self.task['id'],self.history.pending())
