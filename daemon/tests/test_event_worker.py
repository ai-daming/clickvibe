import tempfile
import unittest
from pathlib import Path
from pipeline.store import Store
from pipeline.event_worker import process_one

class EventWorkerTest(unittest.TestCase):
    def test_success_and_ambiguous_failure_are_recorded(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            db.receive_event('bot','tenant','ok',{'text':'ok'})
            db.receive_event('bot','tenant','bad',{'text':'bad'})
            def dispatch(bot,msg):
                if msg['text']=='bad': raise TimeoutError('unknown side effect')
            self.assertEqual(process_one(db,'w',dispatch),'done')
            self.assertEqual(process_one(db,'w',dispatch),'reconcile')
            self.assertIsNone(process_one(db,'w',dispatch))
            self.assertEqual([e['event_id'] for e in db.reconciling_events()],['bad'])
            self.assertEqual(db.reconciling_events()[0]['error_type'],'TimeoutError')

    def test_reconcile_can_notify_original_conversation(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); db.receive_event('b','t','e',{'message_id':'m','text':'x'})
            notifications=[]
            def fail(*args): raise TimeoutError()
            self.assertEqual(process_one(db,'w',fail,on_reconcile=notifications.append),'reconcile')
            self.assertEqual(notifications[0]['payload']['message_id'],'m')

    def test_concurrent_binding_event_is_retried(self):
        from pipeline.dispatch import BindingInProgress
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); db.receive_event('b','t','e',{'text':'x'})
            def pending(*args): raise BindingInProgress()
            self.assertEqual(process_one(db,'w',pending,clock=lambda:100),'retry')
            self.assertEqual(process_one(db,'w',lambda *args:None,clock=lambda:102),'done')

    def test_history_wait_does_not_starve_other_conversations_or_reorder_its_own(self):
        from pipeline.dispatch import BindingInProgress
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            db.receive_event('b','t','first',{'chat':'g','thread':'blocked','text':'first'})
            db.receive_event('b','t','second',{'chat':'g','thread':'blocked','text':'second'})
            db.receive_event('other','t','third',{'chat':'h','thread':'ok','text':'third'})
            seen=[]
            def dispatch(bot,msg):
                if msg['text']=='first': raise BindingInProgress()
                seen.append(msg['text'])
            self.assertEqual(process_one(db,'w',dispatch,clock=lambda:100),'retry')
            self.assertEqual(process_one(db,'w',dispatch,clock=lambda:100),'done')
            self.assertEqual(seen,['third'])
            self.assertIsNone(process_one(db,'w',dispatch,clock=lambda:100))
            self.assertEqual(process_one(db,'w',lambda bot,msg:seen.append(msg['text']),clock=lambda:102),'done')
            self.assertEqual(process_one(db,'w',lambda bot,msg:seen.append(msg['text']),clock=lambda:102),'done')
            self.assertEqual(seen,['third','first','second'])

if __name__=='__main__': unittest.main()

class RestartEventTest(unittest.TestCase):
    def test_unfinished_event_is_replayed_through_idempotent_dispatch(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); db.receive_event('b','t','e',{'text':'hello'})
            db.claim_event('old-worker')
            db.recover_event_claims(set(),retry_safe=True)
            calls=[]
            self.assertEqual(process_one(db,'new-worker',lambda bot,msg:calls.append(msg['text'])),'done')
            self.assertEqual(calls,['hello'])
