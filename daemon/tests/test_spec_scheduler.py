import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store

class SpecSchedulerTest(unittest.TestCase):
    def test_reply_requeues_behind_issues_already_waiting_for_spec(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; store=Store(path)
            tasks=[]
            for n in range(2):
                request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                         'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(request); store.bind(task['id'],f'root{n}',f'thread{n}'); tasks.append(task)
            self.assertEqual(store.claim_spec('first',1)['id'],tasks[0]['id'])
            store.finish_spec(tasks[0]['id'],'first',1)  # Spec asked a question.
            store.append_reply(tasks[0]['id'],'reply','u','业务答复')
            store.note_state(tasks[0]['id'],'reply','sent')
            store=Store(path)  # Queue order is durable across restart.
            self.assertEqual(store.claim_spec('next',1)['id'],tasks[1]['id'])

    def test_spec_and_development_share_fair_ready_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); tasks=[]
            for n in range(2):
                request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                         'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(request); store.bind(task['id'],f'root{n}',f'thread{n}'); tasks.append(task)
            first=store.claim_spec('s1',1)
            store.ready(first['id'],'contract',first['revision']); store.finish_spec(first['id'],'s1',first['revision'])
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m2',
                     'sender':'u','project':'p','text':'需求','issue':'a/r#3'}
            third,_=store.begin(request); store.bind(third['id'],'root2','thread2'); tasks.append(third)
            second=store.claim_spec('s2',1)
            self.assertEqual(second['id'],tasks[1]['id'])
            store.ready(second['id'],'contract',second['revision']); store.finish_spec(second['id'],'s2',second['revision'])
            self.assertIsNone(store.claim_spec('s3',1))
            self.assertEqual(store.claim('dev',1)['task_id'],tasks[0]['id'])

    def test_simultaneous_claims_cannot_jump_an_older_ready_stage(self):
        import concurrent.futures
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m1',
                     'sender':'u','project':'p','text':'需求','issue':'a/r#1'}
            first,_=store.begin(request); store.bind(first['id'],'root1','thread1')
            store.ready(first['id'],'contract',1)
            request.update(message='m2',issue='a/r#2')
            second,_=store.begin(request); store.bind(second['id'],'root2','thread2')
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                spec=pool.submit(store.claim_spec,'spec',1); job=pool.submit(store.claim,'dev',1)
                self.assertIsNone(spec.result()); self.assertEqual(job.result()['task_id'],first['id'])
    def make_task(self,store):
        req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
        task,_=store.begin(req); store.attach_issue(task['id'],'a/r#1'); store.bind(task['id'],'root','thread'); return store.task(task['id'])
    def test_single_claim_per_revision_and_resumes_after_new_reply(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Store(Path(tmp)/'db'); task=self.make_task(s)
            claim=s.claim_spec('w1'); self.assertEqual(claim['revision'],1)
            self.assertIsNone(s.claim_spec('w2'))
            s.finish_spec(task['id'],'w1',1)
            self.assertIsNone(s.claim_spec('w1'))
            s.append_reply(task['id'],'m2','u','补充')
            s.note_state(task['id'],'m2','sent')
            self.assertEqual(s.claim_spec('w1')['revision'],2)
    def test_development_does_not_claim_queue_when_task_is_no_longer_ready(self):
        with tempfile.TemporaryDirectory() as tmp:
            s=Store(Path(tmp)/'db'); task=self.make_task(s)
            s.ready(task['id'],'contract',1)
            with s.connection() as db: db.execute("UPDATE tasks SET state='unknown' WHERE id=?",(task['id'],))
            self.assertIsNone(s.claim('dev',2))

    def test_reply_is_not_accepted_after_development_starts(self):
        from pipeline.core import DeliveryStarted
        with tempfile.TemporaryDirectory() as tmp:
            s=Store(Path(tmp)/'db'); task=self.make_task(s)
            s.ready(task['id'],'contract',1); job=s.claim('dev',2)
            with self.assertRaises(DeliveryStarted): s.append_reply(task['id'],'m2','u','补充历史')
            self.assertIsNone(s.claim_spec('spec'))
            s.finish_job(job['id'],'dev','blocked')
            self.assertIsNone(s.claim_spec('spec'))

if __name__=='__main__': unittest.main()

class DevelopmentConcurrencyTest(unittest.TestCase):
    def test_confirmed_stopped_uncertain_task_releases_slot_but_stays_locked(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); tasks=[]
            for n in range(2):
                req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                     'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(req); store.bind(task['id'],f'root{n}',f'thread{n}'); tasks.append(task)
            first=store.claim_spec('spec',1)
            store.mark_spec_uncertain(first['id'],'spec',1,known_stopped=True)
            second=store.claim_spec('next',1)
            self.assertEqual(second['id'],tasks[1]['id'])

    def test_failed_finished_spec_process_does_not_consume_capacity(self):
        from pipeline.runner import RunnerError
        from pipeline.spec_worker import SpecWorker
        from pipeline.core import Pipeline
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            for n in range(2):
                req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                     'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(req); store.bind(task['id'],f'root{n}',f'thread{n}')
            channel=type('Channel',(),{'reply':lambda *args:None})()
            class Runner:
                def spec(self,*args,**kwargs): raise RunnerError('failed',known_stopped=True)
            worker=SpecWorker(store,Pipeline(store,None,channel),Runner(),1)
            self.assertEqual(worker.run_one('first'),'reconcile')
            self.assertEqual(store.claim_spec('second',1)['issue'],'a/r#2')

    def test_known_model_failure_is_explained_in_spec_message(self):
        from pipeline.runner import RunnerError
        from pipeline.spec_worker import SpecWorker
        from pipeline.core import Pipeline
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            task,_=store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                                'project':'p','text':'需求','issue':'a/r#1'})
            store.bind(task['id'],'root','thread'); replies=[]
            channel=type('Channel',(),{'reply':lambda self,*args:replies.append(args)})()
            class Runner:
                def spec(self,*args,**kwargs): raise RunnerError('模型服务额度不足',known_stopped=True)
            self.assertEqual(SpecWorker(store,Pipeline(store,None,channel),Runner(),1).run_one('w'),'reconcile')
            self.assertIn('模型服务额度不足',replies[0][1])
            self.assertIn('恢复',replies[0][1])
    def test_spec_and_development_share_capacity(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            tasks=[]
            for n in range(3):
                req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                     'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(req); store.bind(task['id'],f'root{n}',f'thread{n}'); tasks.append(task)
                if n==0: store.ready(task['id'],'契约',1)
            job=store.claim('dev',2)
            spec=store.claim_spec('spec',2)
            self.assertIsNotNone(job); self.assertIsNotNone(spec)
            self.assertIsNone(store.claim_spec('spec2',2))
            store.finish_spec(spec['id'],'spec',1)
            self.assertIsNotNone(store.claim_spec('spec2',2))

    def test_development_waits_for_same_task_spec_to_finish(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                 'sender':'u','project':'p','text':'需求','issue':'a/r#1'}
            task,_=store.begin(req); store.bind(task['id'],'root','thread')
            store.claim_spec('spec',2); store.ready(task['id'],'契约',1)
            self.assertIsNone(store.claim('dev',2))
            store.finish_spec(task['id'],'spec',1)
            self.assertIsNotNone(store.claim('dev',2))

    def test_simultaneous_spec_and_development_claims_respect_one_slot(self):
        import concurrent.futures
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            for n in range(2):
                req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                     'sender':'u','project':'p','text':'需求','issue':f'a/r#{n+1}'}
                task,_=store.begin(req); store.bind(task['id'],f'root{n}',f'thread{n}')
                if n==0: store.ready(task['id'],'契约',1)
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                futures=[pool.submit(store.claim,'dev',1),pool.submit(store.claim_spec,'spec',1)]
                claimed=[future.result() for future in futures]
            self.assertEqual(sum(item is not None for item in claimed),1)

    def test_configured_two_workers_cap_concurrent_claims(self):
        import concurrent.futures
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            for n in range(8):
                req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':f'm{n}',
                     'sender':'u','project':'p','text':'需求'}
                task,_=store.begin(req); store.attach_issue(task['id'],f'a/r#{n+1}')
                store.bind(task['id'],f'root{n}',f'thread{n}'); store.ready(task['id'],'契约',1)
            with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
                claimed=list(pool.map(lambda n:store.claim(f'w{n}',2),range(8)))
            self.assertEqual(len([job for job in claimed if job]),2)
            self.assertEqual(len({job['issue'] for job in claimed if job}),2)
