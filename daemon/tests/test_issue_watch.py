import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.issue_watch import IssueWatch
from tests.test_discovery import GitHubFake, item


class IssueWatchTest(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory(); self.addCleanup(self.tmp.cleanup)
        self.store=Store(Path(self.tmp.name)/'db'); self.github=GitHubFake()
        request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                 'project':'p','text':'需求','issue':'a/r#1'}
        self.task,_=self.store.begin(request); self.store.bind(self.task['id'],'root','thread')
        self.github.items=[item(1,'2026-11-13T00:01:00Z')]
        self.watch=IssueWatch(self.store,self.github,{'p':{'identity':'robot'}})
        self.watch.initialize(self.task['id'],self.github.items[0])

    def test_issue_edit_invalidates_queue_and_requires_new_spec(self):
        self.store.ready(self.task['id'],'contract',1)
        self.github.items[0]['body']='改变需求'
        self.assertEqual(self.watch.check(self.task['id']),'changed')
        task=self.store.task(self.task['id'])
        self.assertEqual((task['state'],task['revision']),('spec',2))
        self.assertIsNone(self.store.claim('dev',1))
        self.assertEqual(self.watch.check(self.task['id']),'unchanged')

    def test_closed_issue_invalidates_running_job_and_merge(self):
        self.store.ready(self.task['id'],'contract',1); job=self.store.claim('dev',1)
        self.github.items[0]['state']='closed'
        self.assertEqual(self.watch.check(self.task['id']),'closed')
        self.assertEqual(self.store.task(self.task['id'])['state'],'closed')
        self.assertFalse(self.store.may_merge(job['id']))
        self.github.items[0]['state']='open'
        self.watch.check(self.task['id'])
        self.assertEqual(self.store.task(self.task['id'])['state'],'closed')

    def test_reply_cannot_restart_an_issue_that_remains_closed(self):
        self.github.items[0]['state']='closed'; self.watch.check(self.task['id'])
        self.store.append_reply(self.task['id'],'m2','u','继续')
        self.store.note_state(self.task['id'],'m2','sent')
        self.assertEqual(self.watch.check(self.task['id']),'closed')
        self.assertEqual(self.store.task(self.task['id'])['state'],'closed')

    def test_closing_issue_preserves_uncertain_execution_for_reconciliation(self):
        self.store.ready(self.task['id'],'contract',1)
        job=self.store.claim('dev',1)
        self.store.finish_job(job['id'],'dev','unknown',known_stopped=True)
        self.github.items[0]['state']='closed'
        self.watch.check(self.task['id'])
        self.assertEqual(self.store.task(self.task['id'])['state'],'unknown')
        self.store.release_job(job['id'],lambda *_:False)
        self.assertEqual(self.watch.check(self.task['id']),'closed')

    def test_merged_open_issue_remains_observed_until_closed(self):
        self.store.ready(self.task['id'],'contract',1); job=self.store.claim('dev',1)
        with self.store.connection() as db: db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(self.task['id'],))
        self.store.finish_job(job['id'],'dev','merged',pr='42')
        self.assertIn(self.task['id'],self.watch.active())
        self.github.items[0]['state']='closed'; self.watch.check(self.task['id'])
        self.assertNotIn(self.task['id'],self.watch.active())

    def test_own_pipeline_trace_does_not_invalidate_but_human_comment_does(self):
        self.github.items[0]['comments']=[{'id':1,'author':'robot','body':'🤖 流水线自动生成 · 阶段：coding\n开始'}]
        self.assertEqual(self.watch.check(self.task['id']),'unchanged')
        self.github.items[0]['comments'].append({'id':2,'author':'alice','body':'补充需求'})
        self.assertEqual(self.watch.check(self.task['id']),'changed')

    def test_recorded_channel_reply_is_not_counted_twice_but_other_comments_are(self):
        self.store.append_reply(self.task['id'],'m2','u','补充需求')
        self.store.note_state(self.task['id'],'m2','sent')
        self.github.items[0]['comments']=[{'id':1,'author':'robot','body':'渠道回复（u）：\n\n补充需求'}]
        self.assertEqual(self.watch.check(self.task['id']),'unchanged')
        self.assertEqual(self.store.task(self.task['id'])['revision'],2)
        self.github.items[0]['comments'].append({'id':2,'author':'robot','body':'渠道回复（u）：\n\n其他实例的新内容'})
        self.assertEqual(self.watch.check(self.task['id']),'changed')

    def test_old_snapshot_with_recorded_reply_is_normalized_without_a_false_change(self):
        self.store.append_reply(self.task['id'],'m2','u','继续')
        self.store.note_state(self.task['id'],'m2','sent')
        self.github.items[0]['comments']=[{'id':1,'author':'robot','body':'渠道回复（u）：\n\n继续'}]
        from pipeline.issue_watch import semantic_snapshot
        with self.store.connection() as db:
            db.execute('UPDATE issue_watches SET snapshot=? WHERE task_id=?',
                       (semantic_snapshot(self.github.items[0],'robot'),self.task['id']))
        self.assertEqual(self.watch.check(self.task['id']),'unchanged')
        self.assertEqual(self.store.task(self.task['id'])['revision'],2)

    def test_spec_rechecks_before_start_and_after_execution(self):
        from pipeline.spec_worker import SpecWorker
        from pipeline.core import Pipeline
        class Channel:
            def reply(self,*args): pass
        class Runner:
            def spec(inner,*args,**kwargs):
                self.github.items[0]['body']='运行期间补充'
                return {'status':'ready','contract':'old'}
        worker=SpecWorker(self.store,Pipeline(self.store,self.github,Channel()),Runner(),1,self.watch)
        self.assertEqual(worker.run_one('w'),'superseded')
        self.assertEqual(self.store.task(self.task['id'])['state'],'spec')
        self.assertEqual(self.store.task(self.task['id'])['revision'],2)
        self.assertIsNone(self.store.claim('dev',1))

    def test_development_checks_closed_issue_before_starting(self):
        from pipeline.development import DevelopmentWorker
        class Runner:
            def loop(self,*args,**kwargs): raise AssertionError('must not run')
        self.store.ready(self.task['id'],'contract',1)
        self.github.items[0]['state']='closed'
        worker=DevelopmentWorker(self.store,None,Runner(),None,None,1,watch=self.watch)
        self.assertEqual(worker.run_one('dev'),'superseded')
        self.assertEqual(self.store.task(self.task['id'])['state'],'closed')
