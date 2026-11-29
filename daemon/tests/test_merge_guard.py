import sqlite3
from contextlib import closing
import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.store import Store as Events
from pipeline.merge_guard import merge_if_current

class MergeGuardTest(unittest.TestCase):
    def setup_job(self, path):
        tasks=Store(path); events=Events(path)
        req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
        task,_=tasks.begin(req); tasks.attach_issue(task['id'],'a/repo#1'); tasks.bind(task['id'],'root','thread')
        tasks.ready(task['id'],'契约',1); job=tasks.claim('worker',2)
        return tasks,events,job
    def test_pending_thread_event_blocks_merge(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            events.receive_event('b','t','e',{'chat':'g','thread':'thread','text':'新需求'})
            calls=[]
            self.assertFalse(merge_if_current(path,job['id'],lambda:calls.append(1)))
            self.assertEqual(calls,[])
    def test_message_arriving_during_merge_is_recorded_and_flagged(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            def merge():
                events.receive_event('b','t','e',{'chat':'g','thread':'thread','text':'合并期间的新需求'})
                return True
            self.assertTrue(merge_if_current(path,job['id'],merge))
            self.assertEqual(tasks.task(job['task_id'])['state'],'unknown')
            self.assertIn('已合并',str(events.pending_messages()))
    def test_guard_rejects_different_repository(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            self.assertFalse(merge_if_current(path,job['id'],lambda:True,expected_repo='other/repo'))

    def test_changed_revision_blocks_merge(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            with tasks.connection() as db: db.execute('UPDATE tasks SET revision=revision+1 WHERE id=?',(job['task_id'],))
            self.assertFalse(merge_if_current(path,job['id'],lambda:True))

    def test_github_change_before_merge_is_persisted_and_blocks_merge(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            watch=IssueWatch(tasks,gh,{'p':{'identity':'dev'}}); watch.initialize(job['task_id'],gh.items[0])
            gh.items[0]['body']='修改需求'; calls=[]
            self.assertFalse(merge_if_current(path,job['id'],lambda:calls.append(1),
                read_issue=lambda issue:gh.items[0], identity='dev'))
            self.assertEqual(calls,[]); self.assertEqual(tasks.task(job['task_id'])['state'],'spec')

    def test_recorded_channel_reply_does_not_block_merge_as_an_external_change(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            IssueWatch(tasks,gh,{'p':{'identity':'dev'}}).initialize(job['task_id'],gh.items[0])
            with tasks.connection() as db:
                db.execute("INSERT INTO messages(task_id,message_id,sender,text,state) VALUES(?,?,?,?,?)",
                           (job['task_id'],'m2','u','之前的答复','sent'))
            gh.items[0]['comments']=[{'id':1,'author':'dev','body':'渠道回复（u）：\n\n之前的答复'}]
            self.assertTrue(merge_if_current(path,job['id'],lambda:True,
                            read_issue=lambda issue:gh.items[0],identity='dev'))

    def test_change_during_merge_is_reported_and_not_treated_as_reviewed(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            IssueWatch(tasks,gh,{'p':{'identity':'dev'}}).initialize(job['task_id'],gh.items[0])
            def merge(): gh.items[0]['body']='合并期间的新需求'; return True
            self.assertTrue(merge_if_current(path,job['id'],merge,read_issue=lambda issue:gh.items[0],identity='dev'))
            self.assertEqual(tasks.task(job['task_id'])['state'],'unknown')
            self.assertEqual(tasks.task(job['task_id'])['revision'],2)
            self.assertIn('合并期间',str(events.pending_messages()))

    def test_normal_issue_close_by_merge_is_not_mistaken_for_new_requirement(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            watch=IssueWatch(tasks,gh,{'p':{'identity':'dev'}}); watch.initialize(job['task_id'],gh.items[0])
            def merge(): gh.items[0]['state']='closed'; return True
            self.assertTrue(merge_if_current(path,job['id'],merge,read_issue=lambda issue:gh.items[0],identity='dev'))
            self.assertEqual(watch.check(job['task_id']),'unchanged')
            self.assertEqual(tasks.task(job['task_id'])['state'],'running')

    def test_post_merge_read_failure_keeps_actual_merge_but_requires_reconciliation(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            IssueWatch(tasks,gh,{'p':{'identity':'dev'}}).initialize(job['task_id'],gh.items[0])
            calls=[]
            def read(issue):
                calls.append(1)
                if len(calls)>1: raise ConnectionError('offline')
                return gh.items[0]
            self.assertTrue(merge_if_current(path,job['id'],lambda:True,read_issue=read,identity='dev'))
            self.assertEqual(tasks.task(job['task_id'])['state'],'unknown')
            self.assertIn('合并后无法核对',str(events.pending_messages()))

    def test_github_reads_do_not_hold_the_message_database_write_lock(self):
        from pipeline.issue_watch import IssueWatch
        from tests.test_discovery import GitHubFake, item
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            IssueWatch(tasks,gh,{'p':{'identity':'dev'}}).initialize(job['task_id'],gh.items[0])
            checks=[]
            def read(issue):
                with closing(sqlite3.connect(path,timeout=0)) as other:
                    other.execute("CREATE TABLE IF NOT EXISTS network_read_probe(x INTEGER)")
                checks.append('read'); return gh.items[0]
            self.assertTrue(merge_if_current(path,job['id'],lambda:True,read_issue=read,identity='dev'))
            self.assertEqual(checks,['read','read'])

    def test_failed_merge_request_preserves_uncertain_remote_outcome(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            self.assertFalse(merge_if_current(path,job['id'],lambda:False))
            self.assertTrue(tasks.merge_pending(job['id']))

    def test_processed_change_during_merge_cannot_be_reported_as_fully_reviewed(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks,events,job=self.setup_job(path)
            def merge():
                with tasks.connection() as db: db.execute('UPDATE tasks SET revision=revision+1 WHERE id=?',(job['task_id'],))
                return True
            self.assertTrue(merge_if_current(path,job['id'],merge))
            self.assertEqual(tasks.task(job['task_id'])['state'],'unknown')
            self.assertIn('需要核对',str(events.pending_messages()))

if __name__=='__main__': unittest.main()
