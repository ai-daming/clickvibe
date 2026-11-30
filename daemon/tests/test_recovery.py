import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store

class RecoveryTest(unittest.TestCase):
    def job(self,db):
        req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
        task,_=db.begin(req); db.attach_issue(task['id'],'a/r#1'); db.bind(task['id'],'root','thread')
        db.ready(task['id'],'contract',1); return db.claim('worker',2)
    def test_live_process_is_left_running_and_dead_needs_reconciliation(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); job=self.job(db)
            db.register_process(job['id'],'worker',123,'start-token','/events','/log')
            self.assertEqual(db.recover_jobs(lambda pid,marker:True),[])
            self.assertEqual(db.recover_jobs(lambda pid,marker:False),[job['id']])
            self.assertIsNone(db.claim('other',2))

if __name__=='__main__': unittest.main()
