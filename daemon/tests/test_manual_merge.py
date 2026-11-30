import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.store import Store as Outbox
from pipeline.manual_merge import check_waiting

class ManualMergeTest(unittest.TestCase):
    def test_reply_before_external_merge_is_not_lost_when_task_left_waiting_state(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); outbox=Outbox(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                'sender':'u','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1)
            job=tasks.claim('dev',2); tasks.finish_job(job['id'],'dev','waiting',pr='42')
            with tasks.connection() as db: db.execute("UPDATE tasks SET state='spec',revision=revision+1 WHERE id=?",(task['id'],))
            self.assertEqual(tasks.task(task['id'])['state'],'spec')
            check_waiting(tasks,outbox,lambda *args:True)
            self.assertEqual(tasks.task(task['id'])['state'],'unknown')
            self.assertIn('已合并',str(outbox.pending_messages()))

    def test_merged_prior_pr_is_not_reused_by_new_development(self):
        from pipeline.development import DevelopmentWorker
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); outbox=Outbox(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                'sender':'u','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1)
            job=tasks.claim('dev',2); tasks.finish_job(job['id'],'dev','waiting',pr='42')
            with tasks.connection() as db: db.execute("UPDATE tasks SET state='spec',revision=revision+1 WHERE id=?",(task['id'],))
            tasks.ready(task['id'],'new contract',2)
            class Runner:
                def loop(self,*args,**kwargs): raise AssertionError('old merged PR must not be reused')
            worker=DevelopmentWorker(tasks,outbox,Runner(),None,lambda *args:True,2)
            self.assertEqual(worker.run_one('dev'),'superseded')
            self.assertEqual(tasks.task(task['id'])['state'],'unknown')
    def test_changed_issue_on_manual_merge_is_reported_as_unreconciled(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake,item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); outbox=Outbox(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                 'project':'p','text':'需求','issue':'a/r#1'}
            task,_=tasks.begin(req); tasks.bind(task['id'],'root','thread')
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            watch=IssueWatch(tasks,gh,{'p':{'identity':'dev'}}); watch.initialize(task['id'],gh.items[0])
            tasks.ready(task['id'],'contract',1); job=tasks.claim('dev',2)
            tasks.finish_job(job['id'],'dev','waiting',pr='42')
            gh.items[0]['body']='合并前的外部补充'
            self.assertEqual(check_waiting(tasks,outbox,lambda *args:True,watch=watch),0)
            self.assertEqual(tasks.task(task['id'])['state'],'unknown')
            self.assertIn('已合并',str(outbox.pending_messages()))
    def test_external_merge_notifies_original_topic(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); outbox=Outbox(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=tasks.begin(req); tasks.attach_issue(task['id'],'a/r#1'); tasks.bind(task['id'],'root','thread')
            tasks.ready(task['id'],'契约',1); job=tasks.claim('dev',2)
            tasks.finish_job(job['id'],'dev','waiting',pr='42')
            self.assertEqual(check_waiting(tasks,outbox,lambda project,repo,pr:True),1)
            self.assertEqual(tasks.task(task['id'])['state'],'merged')
            self.assertIn('42',outbox.pending_messages()[0]['payload'])
            self.assertEqual(check_waiting(tasks,outbox,lambda *args:True),0)

if __name__=='__main__': unittest.main()
