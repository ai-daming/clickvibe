import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline, Store as Tasks
from pipeline.store import Store as Events
from pipeline.event_worker import process_one
from pipeline.dispatch import Dispatcher
from pipeline.channels.feishu.listener import EventReceiver

class FakeGitHub:
    def __init__(self): self.issues=[]
    def create_issue(self,project,text,author,key):
        self.issues.append((project,text,author)); return 'a/repo#1'
    def append_note(self,*args): pass
class FakeChannel:
    def create_thread(self,bot,tenant,message,text,key): return message,'thread'
    def reply(self,*args): pass

class IntegrationTest(unittest.TestCase):
    def test_event_to_issue_and_thread_in_one_database(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'pipeline.db'; events=Events(path); tasks=Tasks(path)
            config={'bots':{'b':{'tenant':'t','open_id':'bot','groups':{'g':'p'}}},
                    'projects':{'p':{'repositories':['a/repo']}}}
            gh=FakeGitHub(); channel=FakeChannel()
            receiver=EventReceiver(events,config['bots'])
            dispatcher=Dispatcher(config,Pipeline(tasks,gh,channel),channel)
            raw={'header':{'event_id':'e','tenant_key':'t'},'event':{
                'sender':{'sender_type':'user','sender_id':{'open_id':'u'}},
                'message':{'chat_id':'g','message_id':'m','message_type':'text',
                           'content':'{"text":"@_user_1 添加导出"}',
                           'mentions':[{'key':'@_user_1','id':{'open_id':'bot'}}]}}}
            self.assertTrue(receiver.receive('b',raw))
            self.assertEqual(process_one(events,'worker',dispatcher.receive),'done')
            self.assertEqual(gh.issues,[('p','添加导出','u')])
            task=tasks.task_by_thread('feishu','b','t','g','thread')
            self.assertEqual(task['issue'],'a/repo#1')
            self.assertFalse(receiver.receive('b',raw))
            self.assertIsNone(process_one(events,'worker',dispatcher.receive))

if __name__=='__main__': unittest.main()
