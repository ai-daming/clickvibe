import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as Tasks,Pipeline
from pipeline.store import Store as Events
from pipeline.channels.feishu.channel import FeishuChannel
from pipeline.channels.feishu.listener import EventReceiver
from pipeline.dispatch import Dispatcher
from pipeline.event_worker import process_one
from pipeline.delivery import deliver_one
from pipeline.spec_worker import SpecWorker
from pipeline.development import DevelopmentWorker

class GitHub:
    def __init__(self): self.created=[]; self.notes=[]
    def create_issue(self,p,t,u,k): self.created.append((p,t,u)); return 'a/repo#1'
    def append_note(self,*args): self.notes.append(args)
class Client:
    def __init__(self): self.messages=[]
    def reply(self,root,text,key,mention=None,markdown=False):
        self.messages.append((root,text,key,mention)); return {'message_id':f'msg-{len(self.messages)}','root_id':root,'thread_id':'thread'}
class Runner:
    def spec(self,p,issue,transcript,**kwargs):
        return {'status':'ready','contract':'包含旧数据'} if '需要历史' in transcript else {'status':'question','text':'历史数据需要吗？'}
    def loop(self,p,issue,db,job,guard,verify,on_event,worker=None,scope=None):
        on_event({'stage':'coding','status':'pr','detail':'42'})
        return {'status':'merged','pr':'42','delivery_errors':[]}

def event(e,m,user,text,thread=None,mention=False):
    return {'header':{'event_id':e,'tenant_key':'t'},'event':{'sender':{'sender_type':'user','sender_id':{'open_id':user}},
        'message':{'chat_id':'g','message_id':m,'thread_id':thread,'message_type':'text',
                   'content':__import__('json').dumps({'text':text}),
                   'mentions':[{'id':{'open_id':'bot'},'key':'@_user_1'}] if mention else []}}}

class SimulatedFlowTest(unittest.TestCase):
    def test_issue_spec_reply_queue_merge_feedback(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Tasks(path); queue=Events(path); client=Client(); gh=GitHub()
            config={'bots':{'b':{'tenant':'t','open_id':'bot','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            channel=FeishuChannel({('b','t'):client},queue); pipeline=Pipeline(tasks,gh,channel); runner=Runner()
            receiver=EventReceiver(queue,config['bots']); dispatcher=Dispatcher(config,pipeline,channel)
            spec=SpecWorker(tasks,pipeline,runner); dev=DevelopmentWorker(tasks,queue,runner,'/guard',lambda *args:True)
            receiver.receive('b',event('e1','m1','u1','@_user_1 导出',mention=True))
            self.assertEqual(process_one(queue,'event',dispatcher.receive),'done')
            self.assertEqual(spec.run_one('spec'),'question')
            self.assertEqual(deliver_one(queue,'out',channel.send),'sent')
            self.assertEqual(client.messages[-1][3],'u1')
            receiver.receive('b',event('e2','m2','u2','需要历史','thread'))
            self.assertEqual(process_one(queue,'event',dispatcher.receive),'done')
            self.assertEqual(spec.run_one('spec'),'ready')
            self.assertEqual(dev.run_one('dev'),'merged')
            while deliver_one(queue,'out',channel.send): pass
            self.assertTrue(any('已合并' in msg[1] for msg in client.messages))
            self.assertEqual(gh.created,[('p','导出','u1')])
            self.assertEqual(gh.notes[0][2],'u2')

if __name__=='__main__': unittest.main()
