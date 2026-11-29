import importlib.util
import json
import unittest
from pathlib import Path

path = Path(__file__).resolve().parents[1] / 'pipeline' / 'channels' / 'feishu' / 'adapter.py'
spec = importlib.util.spec_from_file_location('adapter', path)
adapter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(adapter)

class AdapterTest(unittest.TestCase):
    def test_image_and_log_message_keep_resource_identity(self):
        for kind,content,key in [('image',{'image_key':'img'},'img'),('file',{'file_key':'file','file_name':'debug.log'},'file')]:
            event={'header':{'event_id':'e','tenant_key':'t'},'event':{
                'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                'message':{'message_id':'m','chat_id':'c','thread_id':'th','message_type':kind,'content':json.dumps(content)}}}
            result=adapter.normalize_event(event)
            self.assertEqual(result['attachment']['key'],key)
            self.assertEqual(result['attachment']['type'],kind)
    def test_normalize_thread_message_and_sender(self):
        event = {'schema': '2.0', 'header': {'event_id': 'e1', 'tenant_key': 't1'},
                 'event': {'sender': {'sender_id': {'open_id': 'ou1'}, 'sender_type': 'user'},
                           'message': {'message_id': 'm1', 'chat_id': 'c1', 'thread_id': 'th1',
                                       'root_id': 'r1', 'message_type': 'text', 'content': '{"text":"hello"}'}}}
        message = adapter.normalize_event(event)
        self.assertEqual((message['event_id'], message['tenant'], message['sender']), ('e1', 't1', 'ou1'))
        self.assertEqual((message['thread'], message['root'], message['text']), ('th1', 'r1', 'hello'))
    def test_detects_only_configured_bot_mention(self):
        event = {'header': {'event_id': 'e1', 'tenant_key': 't1'}, 'event': {
            'sender': {'sender_id': {'open_id': 'u'}, 'sender_type': 'user'},
            'message': {'message_id': 'm', 'chat_id': 'c', 'message_type': 'text',
                'content': '{"text":"@_user_1 添加导出"}',
                'mentions': [{'key':'@_user_1', 'id':{'open_id':'bot-open'}}]}}}
        self.assertTrue(adapter.normalize_event(event, 'bot-open')['mentioned'])
        self.assertEqual(adapter.normalize_event(event, 'bot-open')['text'], '添加导出')
        self.assertFalse(adapter.normalize_event(event, 'another-bot')['mentioned'])

    def test_post_keeps_other_mentions_without_addressing_the_bot(self):
        post = {'content': [[
            {'tag': 'at', 'user_id': '@_user_1', 'user_name': '同事'},
            {'tag': 'text', 'text': ' 请查一下小苹果的回复'},
        ]]}
        event = {'header': {'event_id': 'e', 'tenant_key': 't'}, 'event': {
            'sender': {'sender_type': 'user', 'sender_id': {'open_id': 'u'}},
            'message': {'message_id': 'm', 'chat_id': 'c', 'message_type': 'post',
                        'content': json.dumps(post),
                        'mentions': [{'key': '@_user_1', 'id': {'open_id': 'another-user'}}]},
        }}
        message = adapter.normalize_event(event, 'bot-open')
        self.assertFalse(message['mentioned'])
        self.assertEqual(message['text'], '@同事 请查一下小苹果的回复')

    def test_post_without_text_is_ignored(self):
        post = {'content': [[{'tag': 'at', 'user_id': 'bot-open'}],
                            [{'tag': 'img', 'image_key': 'img'}]]}
        event = {'header': {'event_id': 'e', 'tenant_key': 't'}, 'event': {
            'sender': {'sender_type': 'user', 'sender_id': {'open_id': 'u'}},
            'message': {'message_id': 'm', 'chat_id': 'c', 'message_type': 'post',
                        'content': json.dumps(post)},
        }}
        self.assertIsNone(adapter.normalize_event(event, 'bot-open'))

    def test_ignore_bot_and_other_messages(self):
        data = {'header': {'event_id': 'e', 'tenant_key': 't'}, 'event': {
            'sender': {'sender_type': 'app'}, 'message': {'message_type': 'text'}}}
        self.assertIsNone(adapter.normalize_event(data))
    def test_text_is_required_and_missing_identity_rejected(self):
        event = {'header': {'event_id': 'e', 'tenant_key': 't'}, 'event': {
            'sender': {'sender_type': 'user', 'sender_id': {}},
            'message': {'message_id': 'm', 'chat_id': 'c', 'message_type': 'text', 'content': '{"text":"hi"}'}}}
        with self.assertRaises(ValueError): adapter.normalize_event(event)

if __name__ == '__main__': unittest.main()
