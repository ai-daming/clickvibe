import tempfile
import unittest
from pathlib import Path
from pipeline.core import Store
from pipeline.store import Store as Messages
from pipeline.intake import IntakeStore
from pipeline.issue_watch import IssueWatch
from pipeline.manual_attachments import check_manual
from pipeline.manual_postmerge import ManualPostMergeResume
from tests.test_discovery import GitHubFake,item


class ManualPostMergeTest(unittest.TestCase):
    def test_manual_attachment_verification_durably_resumes_postmerge_spec(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); Messages(path); intakes=IntakeStore(path)
            req={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                 'project':'p','text':'需求','issue':'a/r#1'}
            task,_=tasks.begin(req); tasks.bind(task['id'],'root','thread')
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]; gh.is_merged=lambda *args:True
            projects={'p':{'identity':'dev'}}; watch=IssueWatch(tasks,gh,projects)
            watch.initialize(task['id'],gh.items[0])
            tasks.ready(task['id'],'contract',1); job=tasks.claim('w',1)
            tasks.finish_job(job['id'],'w','merged',pr='42')
            self.assertTrue(tasks.mark_postmerge_followup(task['id']))
            task=tasks.task(task['id']); intake=intakes.adopt_task(task)
            file=Path(tmp)/'original.log'; file.write_bytes(b'original')
            with tasks.connection() as db:
                db.execute("INSERT INTO messages(task_id,message_id,sender,text,state) VALUES(?,?,?,?,?)",
                           (task['id'],'file','helper','附件：original.log','unknown'))
            intakes.save_attachment(intake['id'],'file','helper','original.log',file)
            intakes.require_manual_upload(intake['id'],'file')
            intakes.wait_for_manual_upload(intake['id'],task['id'],task['issue'],['original.log'])
            intakes.record(intake['id'],'uploaded','helper','已上传','supplement')
            with intakes.connect() as db:
                db.execute("UPDATE intake_messages SET publication_state='sent' WHERE intake_id=?",(intake['id'],))
            url='https://github.com/user-attachments/files/1/original.log'
            self.assertTrue(check_manual(intakes,intake['id'],lambda issue:[url],lambda url,limit:b'original'))
            self.assertEqual(tasks.task(task['id'])['state'],'unknown')
            sent=[]
            class Channel:
                def reply(self,*args):
                    sent.append(args)
                    if len(sent)==1: raise TimeoutError('outbox unavailable')
            channel=Channel()
            worker=ManualPostMergeResume(tasks,intakes,gh,projects,channel)
            with self.assertRaises(TimeoutError): worker.run_one()
            self.assertEqual((tasks.task(task['id'])['state'],tasks.task(task['id'])['run_generation']),('spec',1))
            with intakes.connect() as db: db.execute('UPDATE manual_postmerge_resumes SET next_attempt=0')
            self.assertEqual(ManualPostMergeResume(tasks,intakes,gh,projects,channel).run_one(),'resumed')
            self.assertEqual(tasks.task(task['id'])['run_generation'],1)
            self.assertIsNone(worker.run_one())
            self.assertIn('独立工作区',str(sent))

    def test_automatic_issue_does_not_treat_github_as_a_feishu_user(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); intakes=IntakeStore(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'external',
                 'sender':'github','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread')
            adopted=intakes.adopt_task(tasks.task(task['id']))
            self.assertEqual(adopted['requester'],'')

    def test_unreachable_github_keeps_resume_request_durable_for_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); Messages(path); intakes=IntakeStore(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                                'project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread')
            gh=GitHubFake(); gh.items=[item(1,'2026-11-13T00:00:00Z')]
            projects={'p':{'identity':'dev'}}; watch=IssueWatch(tasks,gh,projects); watch.initialize(task['id'],gh.items[0])
            tasks.ready(task['id'],'contract',1); job=tasks.claim('w',1); tasks.finish_job(job['id'],'w','merged',pr='42')
            tasks.mark_postmerge_followup(task['id'])
            with intakes.connect() as db:
                db.execute("INSERT INTO manual_postmerge_resumes(intake_id,task_id,message_id,sender) VALUES(1,?,?,?)",
                           (task['id'],'uploaded','helper'))
            gh.is_merged=lambda *args:(_ for _ in ()).throw(ConnectionError())
            channel=type('Channel',(),{'reply':lambda *args:None})()
            with self.assertRaises(ConnectionError): ManualPostMergeResume(tasks,intakes,gh,projects,channel).run_one()
            with intakes.connect() as db:
                row=db.execute('SELECT state,error FROM manual_postmerge_resumes').fetchone()
                self.assertEqual((row['state'],row['error']),('pending','ConnectionError'))
                db.execute('UPDATE manual_postmerge_resumes SET next_attempt=0')
            gh.is_merged=lambda *args:True
            self.assertEqual(ManualPostMergeResume(tasks,intakes,gh,projects,channel).run_one(),'resumed')
