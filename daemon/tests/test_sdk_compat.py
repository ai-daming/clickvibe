import importlib.util
import json
import tempfile
import unittest
from pathlib import Path
from pipeline.store import Store
from pipeline.channels.feishu.listener import EventReceiver

@unittest.skipUnless(importlib.util.find_spec('lark_oapi'), '飞书 SDK 未安装')
class SDKCompatibilityTest(unittest.TestCase):
    def test_sdk_exposes_connection_and_reconnect_hooks_used_for_history(self):
        import lark_oapi as lark
        client=lark.ws.Client('app','secret')
        self.assertTrue(callable(client._connect))
        self.assertTrue(callable(client.on_reconnecting))
    def test_real_sdk_event_object_is_persisted(self):
        import lark_oapi as lark
        from lark_oapi.api.im.v1 import P2ImMessageReceiveV1
        raw={'schema':'2.0','header':{'event_id':'e','tenant_key':'t','event_type':'im.message.receive_v1'},
             'event':{'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                      'message':{'chat_id':'g','message_id':'m','message_type':'text','content':'{"text":"你好"}'}}}
        event=lark.JSON.unmarshal(json.dumps(raw),P2ImMessageReceiveV1)
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            EventReceiver(store,{'b':{'tenant':'t','open_id':'bot'}}).callback('b',lark)(event)
            self.assertEqual(store.pending_events()[0]['payload']['text'],'你好')

if __name__=='__main__': unittest.main()
