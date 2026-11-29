import tempfile
import unittest
from pathlib import Path
from pipeline.store import Store
from pipeline.delivery import deliver_one

class DeliveryTest(unittest.TestCase):
    def test_reply_sent_and_recorded_once(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            store.queue_message('bot','tenant','id1','root',{'text':'进度'})
            calls=[]
            def send(bot,tenant,root,payload,key):
                calls.append((bot,tenant,root,payload,key)); return 'remote'
            self.assertEqual(deliver_one(store,'w',send),'sent')
            self.assertIsNone(deliver_one(store,'w',send))
            self.assertEqual(calls[0][-1],'id1')
    def test_same_delivery_key_with_different_content_is_not_silently_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            store.queue_message('b','t','id','root',{'text':'first'})
            with self.assertRaises(ValueError):
                store.queue_message('b','t','id','root',{'text':'changed'})

    def test_timeout_retries_with_same_key_inside_deduplication_window(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); store.queue_message('bot','tenant','id1','root',{'text':'进度'})
            clock=[100]; keys=[]
            def fail(*args): keys.append(args[-1]); raise TimeoutError()
            self.assertEqual(deliver_one(store,'w',fail,clock=lambda:clock[0],retry_window=3540),'retry')
            self.assertIsNone(deliver_one(store,'w',fail,clock=lambda:clock[0],retry_window=3540))
            clock[0]=106
            self.assertEqual(deliver_one(store,'w',lambda *a:keys.append(a[-1]) or 'remote',clock=lambda:clock[0],retry_window=3540),'sent')
            self.assertEqual(keys,['id1','id1'])

    def test_expired_deduplication_window_requires_reconciliation(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); store.queue_message('bot','tenant','id1','root',{'text':'进度'})
            clock=[100]
            def fail(*args): raise TimeoutError()
            self.assertEqual(deliver_one(store,'w',fail,clock=lambda:clock[0],retry_window=3540),'retry')
            clock[0]=3700
            self.assertEqual(deliver_one(store,'w',fail,clock=lambda:clock[0],retry_window=3540),'reconcile')

if __name__=='__main__': unittest.main()

class RestartDeliveryTest(unittest.TestCase):
    def test_interrupted_feishu_send_retries_within_window(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            store.queue_message('b','t','id','root',{'text':'hello'})
            store.claim_message('old-worker',now=100)
            store.recover_message_claims(set(),retry_window=3540,now=110)
            self.assertEqual(store.claim_message('new-worker',now=110)['id'],'id')

    def test_interrupted_sender_requires_reconciliation(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            store.queue_message('b','t','id','root',{'text':'hello'})
            self.assertIsNotNone(store.claim_message('old-worker'))
            store.recover_message_claims(set())
            self.assertIsNone(store.claim_message('new-worker'))
            self.assertEqual(store.reconciling_messages()[0]['id'],'id')
