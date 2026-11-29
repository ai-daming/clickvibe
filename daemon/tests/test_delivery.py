import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline, Store

class FailingNoteGitHub:
    def __init__(self): self.calls=0
    def create_issue(self,*args): return 'acme/repo#9'
    def append_note(self,*args): self.calls+=1; raise TimeoutError('unknown')

class NoChannel: pass

class DeliveryTest(unittest.TestCase):
    def test_failed_issue_comment_remains_visible_as_pending(self):
        with tempfile.TemporaryDirectory() as tmp:
            store=Store(Path(tmp)/'db')
            gh=FailingNoteGitHub(); pipeline=Pipeline(store,gh,NoChannel())
            request={'channel':'feishu','bot':'bot','tenant':'tenant','chat':'chat',
                     'message':'m1','sender':'u1','project':'p','text':'需求'}
            task=pipeline.start(request)
            with self.assertRaises(TimeoutError): pipeline.reply(task['id'],'m2','u2','补充信息')
            pending=store.pending_notes(task['id'])
            self.assertEqual(len(pending),1)
            self.assertEqual(pending[0]['text'],'补充信息')
            self.assertEqual(pending[0]['state'],'unknown')
            pipeline.bind_thread(task['id'],'root','thread')
            self.assertIsNone(store.claim_spec('spec'))
            with self.assertRaises(RuntimeError):
                pipeline.reply(task['id'],'m2','u2','补充信息')
            self.assertEqual(gh.calls,1)

if __name__ == '__main__': unittest.main()
