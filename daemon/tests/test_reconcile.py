import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as Tasks
from pipeline.store import Store as Events

class ReconcileTest(unittest.TestCase):
    def test_uncertain_merge_requires_explicit_unmerged_reconciliation(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Tasks(Path(tmp)/'db')
            task,_=s.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                            'sender':'u','project':'p','text':'需求','issue':'a/r#1'})
            s.bind(task['id'],'root','thread'); s.ready(task['id'],'contract',1); job=s.claim('w',1)
            with s.connection() as db: db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?',(job['id'],))
            s.finish_job(job['id'],'w','unknown',pr='42',known_stopped=True)
            with self.assertRaises(ValueError): s.release_job(job['id'],lambda *_:False)
            s.release_job(job['id'],lambda *_:False,confirmed_unmerged=True)
            self.assertEqual(s.task(task['id'])['state'],'spec')
    def test_explicit_event_retry_only_accepts_uncertain_event(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Events(Path(tmp)/'db'); s.receive_event('b','t','e',{'message_id':'m'})
            with self.assertRaises(ValueError): s.retry_event('b','t','e')
            s.claim_event('w'); s.finish_event('b','t','e','w','reconcile',error_type='TimeoutError')
            s.retry_event('b','t','e')
            self.assertEqual(s.claim_event('w')['event_id'],'e')
    def test_uncertain_issue_and_thread_can_be_bound_after_inspection(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Tasks(Path(tmp)/'db')
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=s.begin(req)
            s.resolve_issue(task['id'],'a/r#1')
            self.assertEqual(s.task(task['id'])['issue'],'a/r#1')
            self.assertTrue(s.claim_binding(task['id']))
            s.binding_unknown(task['id'])
            s.resolve_binding(task['id'],'root','thread')
            self.assertEqual(s.task(task['id'])['thread'],'thread')
            with self.assertRaises(ValueError): s.resolve_issue(task['id'],'a/r#2')

    def test_spec_recovery_will_not_interrupt_live_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Tasks(Path(tmp)/'db')
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=s.begin(request); s.attach_issue(task['id'],'a/r#1'); s.bind(task['id'],'root','thread')
            s.claim_spec('w'); s.register_spec_process(task['id'],'w',1,123,'marker','events','log')
            s.mark_spec_uncertain(task['id'],'w',1)
            with self.assertRaises(ValueError): s.release_spec(task['id'],lambda pid,marker:True)
            s.release_spec(task['id'],lambda pid,marker:False)
            self.assertEqual(s.claim_spec('w2')['id'],task['id'])

    def test_uncertain_development_returns_to_spec_only_after_process_stops(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Tasks(Path(tmp)/'db')
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=s.begin(req); s.attach_issue(task['id'],'a/r#1'); s.bind(task['id'],'root','thread')
            s.ready(task['id'],'contract',1); job=s.claim('w',2)
            s.register_process(job['id'],'w',123,'marker','events','log')
            s.finish_job(job['id'],'w','unknown')
            with self.assertRaises(ValueError): s.release_job(job['id'],lambda pid,marker:True)
            s.release_job(job['id'],lambda pid,marker:False)
            self.assertEqual(s.claim_spec('spec')['id'],task['id'])

if __name__=='__main__': unittest.main()
