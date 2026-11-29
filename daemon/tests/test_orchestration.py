import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline, Store
from pipeline.dispatch import Dispatcher
from pipeline.orchestration import Orchestrator
from pipeline.spec_worker import SpecWorker

class GH:
    def create_issue(self,*args): return 'a/repo#1'
    def append_note(self,*args): pass
class Channel:
    def __init__(self): self.messages=[]
    def create_thread(self,*args): return 'root','thread'
    def reply(self,binding,text,key): self.messages.append((binding,text,key))
class Spec:
    def __init__(self): self.calls=[]
    def spec(self,project,issue,transcript,**kwargs):
        self.calls.append((project,issue,transcript))
        if len(self.calls)==1: return {'status':'question','text':'历史数据也需要吗？'}
        return {'status':'ready','contract':'需要历史数据'}
class OrchestrationTest(unittest.TestCase):
    def test_issue_question_answer_then_queue(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); channel=Channel(); spec=Spec()
            pipeline=Pipeline(db,GH(),channel)
            cfg={'bots':{'b':{'tenant':'t','groups':{'g':'p'}}},'projects':{'p':{'repositories':['a/repo']}}}
            orchestrator=Orchestrator(Dispatcher(cfg,pipeline,channel))
            spec_worker=SpecWorker(db,pipeline,spec)
            message={'tenant':'t','chat':'g','message_id':'m1','sender':'u1','text':'导出','mentioned':True,'thread':None}
            orchestrator.receive('b',message)
            spec_worker.run_one('spec')
            self.assertEqual(channel.messages[0][1],'历史数据也需要吗？')
            orchestrator.receive('b',{**message,'message_id':'m2','thread':'thread','sender':'u2','text':'需要历史数据'})
            spec_worker.run_one('spec')
            self.assertIn('u2',spec.calls[1][2])
            self.assertIsNotNone(db.claim('worker',2))

if __name__=='__main__': unittest.main()
