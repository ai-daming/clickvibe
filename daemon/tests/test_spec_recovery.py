import json
import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store,Pipeline
from pipeline.spec_recovery import recover_spec

class Channel:
    def __init__(self): self.messages=[]
    def reply(self,task,text,key): self.messages.append(text)

class RecoveryTest(unittest.TestCase):
    def test_completed_spec_question_is_recovered_without_rerunning_model(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); store=Store(root/'db'); channel=Channel()
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u','project':'p','text':'需求'}
            task,_=store.begin(req); store.attach_issue(task['id'],'a/r#1'); store.bind(task['id'],'root','thread')
            claim=store.claim_spec('worker'); question=root/'question'; question.write_text('历史数据也需要吗？')
            events=root/'events'; events.write_text(json.dumps({'stage':'spec','status':'waiting','detail':str(question)})+'\n')
            store.register_spec_process(task['id'],'worker',claim['revision'],123,'stamp',str(events),str(root/'log'))
            result=recover_spec(store,Pipeline(store,None,channel),lambda pid,marker:False)
            self.assertEqual(result,[(task['id'],'question')])
            self.assertEqual(channel.messages,['历史数据也需要吗？'])
            self.assertIsNone(store.claim_spec('next'))

if __name__=='__main__': unittest.main()
