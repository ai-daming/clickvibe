import json
import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as Tasks
from pipeline.store import Store as Outbox
from pipeline.recovery import reconcile_stopped

class RecoveryMonitorTest(unittest.TestCase):
    def test_merged_pr_is_reconciled_after_original_process_stops(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Tasks(path); outbox=Outbox(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            t,_=tasks.begin(req); tasks.attach_issue(t['id'],'a/r#1'); tasks.bind(t['id'],'root','thread')
            tasks.ready(t['id'],'contract',1); job=tasks.claim('worker',2)
            events=Path(tmp)/'events'; events.write_text(json.dumps({'stage':'coding','status':'pr','detail':'42'})+'\n')
            tasks.register_process(job['id'],'worker',123,'stamp',str(events),str(Path(tmp)/'log'))
            result=reconcile_stopped(tasks,outbox,lambda pid,marker:False,lambda project,repo,pr:True)
            self.assertEqual(result,[(job['id'],'merged')])
            self.assertEqual(tasks.task(t['id'])['state'],'merged')
            self.assertTrue(outbox.pending_messages())

if __name__=='__main__': unittest.main()
