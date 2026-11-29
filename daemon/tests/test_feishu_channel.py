import unittest
from pipeline.channels.feishu.channel import FeishuChannel

class Client:
    def __init__(self): self.calls=[]
    def reply(self,root,text,key):
        self.calls.append((root,text,key))
        return {'message_id':'sent','root_id':root,'thread_id':'thread'}

class ChannelTest(unittest.TestCase):
    def test_queued_messages_are_sent_as_markdown_in_same_thread(self):
        class MarkdownClient:
            def __init__(self): self.call=None
            def reply(self,root,text,key,mention=None,markdown=False):
                self.call=(root,text,key,mention,markdown)
                return {'message_id':'sent'}
        client=MarkdownClient(); channel=FeishuChannel({('b','t'):client})
        result=channel.send('b','t','root',{'text':'## 标题\n\n| A | B |','mention':'u'},'key')
        self.assertEqual(result,'sent')
        self.assertEqual(client.call,('root','## 标题\n\n| A | B |','key','u',True))
    def test_replies_use_correct_bot_and_root(self):
        a,b=Client(),Client()
        channel=FeishuChannel({('bot1','t1'):a,('bot2','t2'):b})
        root,thread=channel.create_thread('bot1','t1','m','Issue #1','x')
        self.assertEqual((root,thread),('m','thread'))
        channel.reply({'bot':'bot1','tenant':'t1','root':root},'问题','q1')
        self.assertEqual(len(a.calls),2)
        self.assertEqual(len(b.calls),0)
    def test_spec_question_is_persisted_for_delivery(self):
        import tempfile
        from pathlib import Path
        from pipeline.store import Store
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db'); client=Client()
            channel=FeishuChannel({('bot1','t1'):client},outbox=store)
            channel.reply({'bot':'bot1','tenant':'t1','root':'root','requester':'user1'},'需要历史记录吗？','q1')
            self.assertEqual(len(client.calls),0)
            self.assertIn('需要历史记录',store.pending_messages()[0]['payload'])

    def test_thread_binding_reply_does_not_get_a_reaction(self):
        import tempfile
        from pathlib import Path
        from pipeline.store import Store
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            channel=FeishuChannel({('bot1','t1'):Client()},outbox=store)
            channel.create_thread('bot1','t1','root','Issue #1','x')
            with store.connect() as db:
                row=db.execute("SELECT desired FROM reactions WHERE message_id='sent'").fetchone()
            self.assertIsNone(row)

    def test_unknown_bot_is_not_routed_elsewhere(self):
        channel=FeishuChannel({('bot1','t1'):Client()})
        with self.assertRaises(KeyError): channel.create_thread('bot1','t2','m','x','1')

if __name__=='__main__': unittest.main()
