import json
import unittest
from pipeline.intake_history import read_history


class Response:
    def __init__(self,value): self.value=value
    def __enter__(self): return self
    def __exit__(self,*args): pass
    def read(self): return json.dumps(self.value).encode()


class Client:
    base_url='https://open.feishu.cn'
    def token_provider(self): return 'token'


class IntakeHistoryTest(unittest.TestCase):
    def test_collects_user_messages_in_order_across_pages(self):
        calls=[]
        def fetch(request,timeout):
            calls.append(request.full_url)
            if len(calls)==1:
                return Response({'code':0,'data':{'has_more':True,'page_token':'next','items':[
                    {'message_id':'root','msg_type':'text','sender':{'sender_type':'user','id':'u'},'body':{'content':'{"text":"initial"}'}},
                    {'message_id':'bot','msg_type':'text','sender':{'sender_type':'app','id':'b'},'body':{'content':'{"text":"hello"}'}}]}})
            return Response({'code':0,'data':{'has_more':False,'items':[
                {'message_id':'image','msg_type':'image','sender':{'sender_type':'user','id':'u2'},'body':{'content':'{"image_key":"img"}'}}]}})
        intake={'request_message':'root','tenant':'t','chat':'c','thread':'th','root':'root'}
        result=read_history(Client(),intake,open_url=fetch)
        self.assertEqual([x['message_id'] for x in result],['image'])
        self.assertEqual(result[0]['attachment']['key'],'img')
        self.assertIn('page_token=next',calls[1])

    def test_incomplete_pagination_is_not_treated_as_recovered(self):
        intake={'request_message':'root','tenant':'t','chat':'c','thread':'th','root':'root'}
        with self.assertRaises(ValueError):
            read_history(Client(),intake,open_url=lambda *a,**k:Response({'code':0,'data':{'has_more':True,'items':[]}}))

    def test_recovers_post_text_and_links_with_history_mention_format(self):
        post = {'title': '补充', 'content': [[
            {'tag': 'at', 'user_id': '@_user_1', 'user_name': '小苹果'},
            {'tag': 'text', 'text': '请看'},
            {'tag': 'a', 'text': '原 Issue', 'href': 'https://github.com/a/r/issues/1'},
        ]]}
        item = {'message_id': 'post', 'msg_type': 'post', 'sender': {'sender_type': 'user', 'id': 'u'},
                'body': {'content': json.dumps(post)},
                'mentions': [{'id': 'bot', 'id_type': 'open_id', 'key': '@_user_1'}]}
        intake = {'request_message': 'root', 'tenant': 't', 'chat': 'c', 'thread': 'th', 'root': 'root'}

        result = read_history(Client(), intake, bot_open_id='bot',
                              open_url=lambda *a, **k: Response({'code': 0, 'data': {'items': [item]}}))

        self.assertEqual(len(result), 1)
        self.assertEqual(result[0]['message_id'], 'post')
        self.assertEqual(result[0]['thread'], 'th')
        self.assertTrue(result[0]['mentioned'])
        self.assertEqual(result[0]['text'], '补充\n请看[原 Issue](https://github.com/a/r/issues/1)')
