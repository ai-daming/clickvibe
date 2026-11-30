import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store,Pipeline
from pipeline.intake import IntakeStore
from pipeline.attachment_followup import AttachmentFollowup


class GitHub:
    def __init__(self): self.notes=[]
    def append_note(self,*args): self.notes.append(args)


class AttachmentFollowupTest(unittest.TestCase):
    def test_success_records_original_sender_and_attachment_url(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); intakes=IntakeStore(path); gh=GitHub()
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'need','issue':'a/r#1'}
            task,_=tasks.begin(req); tasks.bind(task['id'],'m','thread')
            intake,_=intakes.begin(req); intakes.bind(intake['id'],'m','thread')
            file=Path(tmp)/'log'; file.write_text('test')
            handler=AttachmentFollowup(intakes,Pipeline(tasks,gh,None),lambda *args:file,
                lambda *args:{'published':[{'url':'https://github.com/user-attachments/assets/x'}],'manual':[]})
            handler.receive(intake,task,{'message_id':'file','sender':'helper','attachment':{'type':'file','name':'debug.log'}})
            self.assertEqual(gh.notes[0][2],'helper')
            self.assertIn('user-attachments',gh.notes[0][1])
            self.assertEqual(tasks.pending_notes(task['id']),[])
            self.assertIn(str(file),tasks.transcript(task['id']))
    def test_attachment_after_delivery_start_does_not_upload_or_change_task(self):
        from pipeline.core import DeliveryStarted
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); intakes=IntakeStore(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u','project':'p','text':'need','issue':'a/r#1'}
            task,_=tasks.begin(req); tasks.bind(task['id'],'m','thread'); tasks.claim_spec('s'); tasks.finish_spec(task['id'],'s',1)
            tasks.ready(task['id'],'contract',1); job=tasks.claim('dev',2)
            intake,_=intakes.begin(req); intakes.bind(intake['id'],'m','thread')
            file=Path(tmp)/'log'; file.write_text('test')
            handler=AttachmentFollowup(intakes,Pipeline(tasks,GitHub(),None),lambda *args:file,
                                       lambda *args:(_ for _ in ()).throw(TimeoutError()))
            with self.assertRaises(DeliveryStarted):
                handler.receive(intake,task,{'message_id':'file','sender':'u','attachment':{'type':'file','name':'debug.log'}})
            self.assertTrue(tasks.may_merge(job['id']))
            self.assertEqual(tasks.pending_notes(task['id']),[])
