import tempfile
import unittest
from pathlib import Path
from pipeline.store import Store
from pipeline.channels.feishu.listener import EventReceiver

class ListenerTest(unittest.TestCase):
    def test_connection_lifecycle_blocks_and_releases_history(self):
        import asyncio
        from pipeline.channels.feishu.listener import run_connection
        calls=[]
        class History:
            def connected(self,bot): calls.append(('connected',bot))
            def prepare(self,bot=None,hold=False): calls.append(('disconnected',bot,hold))
        class Client:
            def __init__(self,*args,**kwargs): pass
            async def _connect(self): pass
            def start(self):
                asyncio.run(self._connect()); self.on_reconnecting(); asyncio.run(self._connect())
        class Builder:
            def register_p2_im_message_receive_v1(self,callback): return self
            def build(self): return None
        class SDK:
            class ws: pass
            class LogLevel: WARNING=30
            class EventDispatcherHandler:
                @staticmethod
                def builder(*args): return Builder()
        SDK.ws.Client=Client
        receiver=type('Receiver',(),{'callback':lambda *args:None})()
        run_connection('b',{'app_id':'a','app_secret':'s','domain':'test'},receiver,SDK,History())
        self.assertEqual(calls,[('connected','b'),('disconnected','b',True),('connected','b')])
    def test_new_intake_thread_is_eligible_before_issue_exists(self):
        from pipeline.intake import IntakeStore
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; events=Store(path); intakes=IntakeStore(path)
            item,_=intakes.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'root',
                                  'sender':'u','project':'p','text':'需求'})
            intakes.bind(item['id'],'root','thread')
            self.assertTrue(events.bound_thread('b','t','g','thread'))
            self.assertFalse(events.bound_thread('b','t','other','thread'))
    def test_incoming_messages_do_not_get_reactions(self):
        from pipeline.core import Store as Tasks
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Tasks(path); db=Store(path)
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'root','sender':'u',
                     'project':'p','text':'x','issue':'a/r#1'}
            task,_=tasks.begin(request); tasks.bind(task['id'],'root','thread')
            receiver=EventReceiver(db,{'b':{'tenant':'t','open_id':'bot','groups':{'g':'p'}}})
            def raw(event,message,thread=None,mentions=None):
                return {'header':{'event_id':event,'tenant_key':'t'},'event':{'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                    'message':{'chat_id':'g','message_id':message,'message_type':'text','content':'{"text":"hello"}',
                               'thread_id':thread,'mentions':mentions or []}}}
            receiver.receive('b',raw('e1','ignored'))
            receiver.receive('b',raw('e2','mention',mentions=[{'id':{'open_id':'bot'},'key':'@_user_1'}]))
            receiver.receive('b',raw('e3','reply',thread='thread'))
            with db.connect() as conn:
                actual={r['message_id']:r['desired'] for r in conn.execute('SELECT * FROM reactions')}
            self.assertEqual(actual,{})

    def test_valid_event_is_saved_before_callback_returns(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            receiver=EventReceiver(db, {'b':{'tenant':'t','open_id':'bot'}})
            raw={'header':{'event_id':'e','tenant_key':'t'},'event':{
                'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                'message':{'chat_id':'g','message_id':'m','message_type':'text','content':'{"text":"hi"}',
                           'mentions':[{'id':{'open_id':'bot'},'key':'@_user_1'}]}}}
            self.assertTrue(receiver.receive('b',raw))
            self.assertFalse(receiver.receive('b',raw))
            events=db.pending_events()
            self.assertEqual(len(events),1)
            self.assertTrue(events[0]['payload']['mentioned'])
    def test_unknown_tenant_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            receiver=EventReceiver(Store(Path(tmp)/'db'),{'b':{'tenant':'other','open_id':'bot'}})
            event={'header':{'event_id':'e','tenant_key':'t'},'event':{
                'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                'message':{'chat_id':'g','message_id':'m','message_type':'text','content':'{"text":"hi"}'}}}
            with self.assertRaises(ValueError): receiver.receive('b',event)

if __name__ == '__main__': unittest.main()

class EventClaimTest(unittest.TestCase):
    def test_event_only_claimed_once_and_crash_is_reconciled(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            db.receive_event('b','t','e',{'text':'hi'})
            claim=db.claim_event('worker1')
            self.assertEqual(claim['event_id'],'e')
            self.assertIsNone(db.claim_event('worker2'))
            db.recover_event_claims(set())
            self.assertIsNone(db.claim_event('worker2'))
            self.assertEqual(db.reconciling_events()[0]['event_id'],'e')
