import unittest
from pipeline.channels.feishu.client import FeishuClient, DeliveryError

class FeishuClientTest(unittest.TestCase):
    def test_send_new_group_message_has_chat_target_and_stable_uuid(self):
        import json
        calls=[]
        client=FeishuClient('https://open.feishu.cn',lambda:'token',
                            post=lambda url,headers,body:(calls.append((url,body)) or {'code':0,'data':{'message_id':'om-root'}}))
        self.assertEqual(client.send_group('oc-chat','新 Issue','uuid1'),'om-root')
        url,body=calls[0]
        self.assertTrue(url.endswith('/im/v1/messages?receive_id_type=chat_id'))
        self.assertEqual(body['receive_id'],'oc-chat'); self.assertEqual(body['uuid'],'uuid1')
        self.assertEqual(json.loads(body['content'])['text'],'新 Issue')
    def test_edit_limit_is_recognized_from_http_error(self):
        import io
        from urllib.error import HTTPError
        from pipeline.errors import MessageEditLimit
        def put(*args):
            raise HTTPError('https://open.feishu.cn',400,'bad request',{},io.BytesIO(b'{"code":230072}'))
        client=FeishuClient('https://open.feishu.cn',lambda:'token',put=put)
        with self.assertRaises(MessageEditLimit): client.update('om-progress','working')

    def test_reaction_uses_returned_id_for_removal(self):
        created=[]; deleted=[]
        client=FeishuClient('https://open.feishu.cn',lambda:'token',
            post=lambda u,h,b:(created.append((u,b)) or {'code':0,'data':{'reaction_id':'own-id'}}),
            delete=lambda u,h:(deleted.append(u) or {'code':0}))
        ident=client.add_reaction('om-message','OnIt'); client.remove_reaction('om-message',ident)
        self.assertEqual(created[0][1],{'reaction_type':{'emoji_type':'OnIt'}})
        self.assertTrue(deleted[0].endswith('/om-message/reactions/own-id'))

    def test_edit_progress_message_uses_markdown_post(self):
        import json
        calls=[]
        client=FeishuClient('https://open.feishu.cn',lambda:'token',put=lambda u,h,b:(calls.append((u,b)) or {'code':0}))
        client.update('om-progress','正在检查代码')
        self.assertTrue(calls[0][0].endswith('/im/v1/messages/om-progress'))
        body=calls[0][1]
        self.assertEqual(body['msg_type'],'post')
        self.assertEqual(json.loads(body['content'])['zh_cn']['content'][0][0],{'tag':'md','text':'正在检查代码'})

    def test_markdown_reply_keeps_table_and_requester_mention(self):
        import json
        calls=[]
        client=FeishuClient('https://open.feishu.cn',lambda:'token',lambda u,h,b:(calls.append(b) or {'code':0,'data':{'message_id':'m'}}))
        text='## 结果\n\n| 指标 | 值 |\n| --- | --- |\n| tokens | 5 |'
        client.reply('root',text,'key',mention='ou_user',markdown=True)
        body=calls[0]; node=json.loads(body['content'])['zh_cn']['content'][0][0]
        self.assertEqual(body['msg_type'],'post')
        self.assertEqual(node['tag'],'md')
        self.assertIn(text,node['text'])
        self.assertIn('<at user_id="ou_user">',node['text'])

    def test_thread_reply_preserves_anchor_and_deduplication_key(self):
        calls=[]
        def post(url,headers,body):
            calls.append((url,headers,body))
            return {'code':0,'data':{'message_id':'om-result','thread_id':'thread'}}
        client=FeishuClient('https://open.feishu.cn', lambda:'token', post)
        result=client.reply('om-root','你好','operation-id')
        self.assertEqual(result['message_id'],'om-result')
        url,headers,body=calls[0]
        self.assertTrue(url.endswith('/im/v1/messages/om-root/reply'))
        self.assertTrue(body['reply_in_thread'])
        self.assertEqual(body['uuid'],'operation-id')
    def test_question_mentions_real_requester(self):
        calls=[]
        client=FeishuClient('https://open.feishu.cn',lambda:'token',lambda u,h,b:(calls.append(b) or {'code':0,'data':{'message_id':'m'}}))
        client.reply('root','需要历史数据吗？','q1',mention='ou_user')
        import json
        self.assertIn('<at user_id="ou_user">',json.loads(calls[0]['content'])['text'])

    def test_remote_error_does_not_become_success(self):
        client=FeishuClient('https://open.feishu.cn',lambda:'token',lambda *a:{'code':230110,'msg':'deleted'})
        with self.assertRaises(DeliveryError): client.reply('om-root','消息','operation-id')

if __name__ == '__main__': unittest.main()

class TokenTest(unittest.TestCase):
    def test_token_is_cached_then_refreshed(self):
        from pipeline.channels.feishu.client import TokenProvider
        now=[100]; calls=[]
        def post(url,headers,body):
            calls.append(body); return {'code':0,'tenant_access_token':'opaque','expire':100}
        get=TokenProvider('https://open.feishu.cn','app','secret',post,lambda:now[0])
        self.assertEqual(get(),'opaque')
        self.assertEqual(get(),'opaque')
        self.assertEqual(len(calls),1)
        now[0]=180
        self.assertEqual(get(),'opaque')
        self.assertEqual(len(calls),2)
