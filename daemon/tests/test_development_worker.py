import tempfile
import sqlite3
import unittest
from pathlib import Path
from pipeline.core import Store as TaskStore
from pipeline.store import Store as DeliveryStore
from pipeline.development import DevelopmentWorker

class Runner:
    def loop(self,project,issue,db,job,guard,verify,on_event=None,worker=None,scope=None):
        on_event({'stage':'coding','status':'pr','detail':'42'})
        on_event({'stage':'review','status':'APPROVE','detail':'1'})
        return {'status':'merged','pr':'42','delivery_errors':[]}

class DevelopmentTest(unittest.TestCase):
    def test_uncertain_merge_request_is_not_reported_as_ordinary_block(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=TaskStore(path); outbox=DeliveryStore(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                'sender':'u','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1)
            class InterruptedRunner:
                def loop(self,project,issue,db_path,job_id,*args,**kwargs):
                    with tasks.connection() as db:
                        db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?',(job_id,))
                    return {'status':'blocked','reason':'merge helper failed'}
            worker=DevelopmentWorker(tasks,outbox,InterruptedRunner(),None,None)
            self.assertEqual(worker.run_one('dev'),'unknown')
            self.assertEqual(tasks.task(task['id'])['state'],'unknown')
            self.assertIn('恢复',str(outbox.pending_messages()))
    def test_ready_issue_runs_and_reports_to_bound_topic(self):
        with tempfile.TemporaryDirectory() as tmp:
            dbpath=Path(tmp)/'db'; tasks=TaskStore(dbpath); outbox=DeliveryStore(dbpath)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=tasks.begin(req); tasks.attach_issue(task['id'],'a/repo#1'); tasks.bind(task['id'],'root','thread')
            tasks.ready(task['id'],'契约',1)
            worker=DevelopmentWorker(tasks,outbox,Runner(),'/bin/guard',lambda project,repo,pr:True,details=lambda project,repo,pr:{'title':'导出历史数据','body':'验证：相关测试通过','url':'https://github.com/a/repo/pull/42'})
            self.assertEqual(worker.run_one('w'), 'merged')
            self.assertEqual(tasks.task(task['id'])['state'],'merged')
            msgs=outbox.pending_messages()
            self.assertTrue(any('验证' in m['payload'] for m in msgs))
            self.assertTrue(all(m['root']=='root' and m['app']=='b' and m['tenant']=='t' for m in msgs))

    def test_final_state_and_notification_commit_together(self):
        with tempfile.TemporaryDirectory() as tmp:
            dbpath=Path(tmp)/'db'; tasks=TaskStore(dbpath); DeliveryStore(dbpath)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=tasks.begin(req); tasks.attach_issue(task['id'],'a/repo#1'); tasks.bind(task['id'],'root','thread')
            tasks.ready(task['id'],'契约',1); job=tasks.claim('w',2)
            with self.assertRaises(sqlite3.IntegrityError):
                tasks.finish_job(job['id'],'w','merged',pr='42',message=('b','t','id',None,{'text':'已合并'}))
            self.assertEqual(tasks.task(task['id'])['state'],'running')

if __name__=='__main__': unittest.main()
