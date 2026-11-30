import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store as Tasks
from pipeline.store import Store as Events
from pipeline.intake import IntakeStore
from pipeline.manual_attachments import check_manual


class ManualAttachmentsTest(unittest.TestCase):
    def test_bearer_token_is_removed_when_following_cdn_redirect(self):
        from urllib.request import Request
        from pipeline.manual_attachments import _Redirects
        request=Request('https://github.com/user-attachments/assets/a',headers={'Authorization':'Bearer secret'})
        redirected=_Redirects().redirect_request(request,None,302,'Found',{},'https://objects.githubusercontent.com/file')
        self.assertIsNone(redirected.get_header('Authorization'))
    def test_requires_exact_original_bytes_before_spec(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Tasks(path); events=Events(path); intakes=IntakeStore(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'need','issue':'a/r#1'}
            task,_=tasks.begin(req); intake,_=intakes.begin(req); intakes.bind(intake['id'],'m','thread')
            intakes.record(intake['id'],'done','u','说完','complete'); intakes.claim_promotion(intake['id'])
            intakes.mark_initial_published(intake['id'])
            file=Path(tmp)/'test.log'; file.write_bytes(b'correct log\n')
            intakes.save_attachment(intake['id'],'file','u','test.log',file)
            intakes.require_manual_upload(intake['id'],'file')
            intakes.wait_for_manual_upload(intake['id'],task['id'],'a/r#1',['test.log'])
            link='https://github.com/user-attachments/files/1/test.log'
            self.assertFalse(check_manual(intakes,intake['id'],lambda issue:[link],lambda url,limit:b'other'))
            self.assertIsNone(tasks.task(task['id'])['thread'])
            self.assertTrue(check_manual(intakes,intake['id'],lambda issue:[link],lambda url,limit:b'correct log\n'))
            self.assertEqual(tasks.task(task['id'])['thread'],'thread')
            self.assertEqual(intakes.get(intake['id'])['state'],'promoted')
