import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline,Store
from pipeline.spec_worker import SpecWorker

class GH: pass
class Channel:
    def __init__(self): self.sent=[]
    def reply(self,binding,text,key): self.sent.append(text)
class Runner:
    def spec(self,*args,**kwargs): return {'status':'question','text':'需要历史数据吗？'}
class SpecWorkerTest(unittest.TestCase):
    def test_question_is_not_repeated_without_new_reply(self):
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); ch=Channel()
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=db.begin(req); db.attach_issue(task['id'],'a/r#1'); db.bind(task['id'],'root','thread')
            worker=SpecWorker(db,Pipeline(db,GH(),ch),Runner())
            self.assertEqual(worker.run_one('s'),'question')
            self.assertIsNone(worker.run_one('s'))
            self.assertEqual(ch.sent,['需要历史数据吗？'])

    def test_queue_notification_failure_does_not_block_development(self):
        class Ready:
            def spec(self,*args,**kwargs): return {'status':'ready','contract':'契约'}
        class BrokenChannel:
            def __init__(self): self.calls=0
            def reply(self,*args): self.calls+=1; raise OSError('cannot enqueue')
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db')
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=db.begin(req); db.attach_issue(task['id'],'a/r#1'); db.bind(task['id'],'root','thread')
            channel=BrokenChannel()
            worker=SpecWorker(db,Pipeline(db,GH(),channel),Ready())
            self.assertEqual(worker.run_one('s'),'ready')
            self.assertEqual(channel.calls,1)
            self.assertIsNotNone(db.claim('dev',2))

    def test_failure_keeps_context_and_notifies_topic(self):
        class Broken:
            def spec(self,*args,**kwargs): raise TimeoutError('model unavailable')
        with tempfile.TemporaryDirectory() as tmp:
            db=Store(Path(tmp)/'db'); ch=Channel()
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=db.begin(req); db.attach_issue(task['id'],'a/r#1'); db.bind(task['id'],'root','thread')
            worker=SpecWorker(db,Pipeline(db,GH(),ch),Broken())
            self.assertEqual(worker.run_one('s'),'reconcile')
            self.assertIn('待核对',ch.sent[0])
            self.assertIsNone(db.claim_spec('another'))

if __name__=='__main__': unittest.main()
