import tempfile
import unittest
from pathlib import Path
from pipeline.core import Pipeline,Store
from pipeline.store import Store as EventStore
from pipeline.intake import IntakeStore
from pipeline.intake_promotion import promote


class GitHub:
    def __init__(self): self.issues=[]; self.comments=[]; self.projects={'p':{'repositories':['a/r','a/second']}}
    def create_issue(self,project,text,author,key,repository=None):
        self.issues.append(text); return 'a/r#9'
    def append_note(self,issue,text,author,project): self.comments.append(text)
    def verify_issue(self,*args): pass


class IntakePromotionTest(unittest.TestCase):
    def test_new_issue_uses_integrated_discussion_and_preserves_original(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); EventStore(path); intakes=IntakeStore(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'切换方式不对','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'s','u','改用图标','supplement')
            intakes.record(item['id'],'done','u','说完了','complete'); intakes.claim_promotion(item['id'])
            promote(intakes.get(item['id']),intakes,Pipeline(tasks,gh,None),
                    lambda *args:{'published':[],'manual':[]},
                    summarize=lambda intake,records,attachments: {'title':'改善主题切换','body':'## 目标\n使用图标切换主题'})
            self.assertTrue(gh.issues[0].startswith('改善主题切换\n'))
            self.assertIn('## 目标\n使用图标切换主题',gh.issues[0])
            self.assertIn('切换方式不对',gh.issues[0]); self.assertIn('改用图标',gh.issues[0])

    def test_explicit_reuse_of_existing_issue_does_not_create_duplicate(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); EventStore(path); intakes=IntakeStore(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'主题问题','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'s','u','用现有的 #8','complete'); intakes.claim_promotion(item['id'])
            task=promote(intakes.get(item['id']),intakes,Pipeline(tasks,gh,None),
                         lambda *args:{'published':[],'manual':[]},
                         summarize=lambda *args:{'existing_issue':'a/r#8'})
            self.assertEqual(task['issue'],'a/r#8'); self.assertEqual(gh.issues,[])
    def test_new_message_during_attachment_publication_delays_issue_creation(self):
        from pipeline.store import Store as Events
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); intakes=IntakeStore(path); events=Events(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'需求','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'done','u','说完','complete'); intakes.claim_promotion(item['id'])
            def publish(*args):
                events.receive_event('b','t','later',{'chat':'c','thread':'thread','message_id':'later'})
                return {'published':[],'manual':[]}
            self.assertIsNone(promote(intakes.get(item['id']),intakes,Pipeline(tasks,gh,None),publish))
            self.assertEqual(gh.issues,[])
            self.assertEqual(intakes.get(item['id'])['state'],'ready')
    def test_manual_attachment_waits_after_issue_creation(self):
        from pipeline.store import Store as Events
        import json
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); intakes=IntakeStore(path); events=Events(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'问题','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'done','u','说完了','complete'); intakes.claim_promotion(item['id'])
            intakes.save_attachment(item['id'],'f','u','server.log','/local/server.log')
            item=intakes.get(item['id'])
            promote(item,intakes,Pipeline(tasks,gh,None),lambda *args:{'published':[],'manual':[{'name':'server.log','message_id':'f'}]})
            self.assertEqual(len(gh.issues),1)
            self.assertEqual(intakes.get(item['id'])['state'],'manual_upload')
            self.assertIsNone(tasks.task(1)['thread'])
            message=json.loads(events.pending_messages()[0]['payload'])['text']
            self.assertIn('https://github.com/a/r/issues/9',message)
            self.assertIn('server.log',message)
    def test_spec_waits_for_already_received_thread_messages(self):
        from pipeline.store import Store as Events
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); events=Events(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m',
                                'sender':'u','project':'p','text':'x','issue':'a/r#1'})
            tasks.bind(task['id'],'m','thread')
            events.receive_event('b','t','e',{'thread':'thread','chat':'c','message_id':'later'})
            self.assertIsNone(tasks.claim_spec('s'))
            events.claim_event('event'); events.finish_event('b','t','e','event','done')
            self.assertIsNotNone(tasks.claim_spec('s'))
    def test_bare_issue_reference_uses_selected_repository(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); EventStore(path); intakes=IntakeStore(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'请处理 #8','repository':'a/second'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'s','u','直接开始','complete'); intakes.claim_promotion(item['id'])
            task=promote(intakes.get(item['id']),intakes,Pipeline(tasks,gh,None),lambda *args:{'published':[],'manual':[]})
            self.assertEqual(task['issue'],'a/second#8')
            self.assertEqual(gh.issues,[])
    def test_successful_promotion_makes_material_available_to_spec(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); EventStore(path); intakes=IntakeStore(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'修复截图中的问题','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'s','u','说完','complete'); intakes.claim_promotion(item['id'])
            intakes.save_attachment(item['id'],'f','u','screen.png','/local/screen.png')
            item=intakes.get(item['id']); pipeline=Pipeline(tasks,gh,None)
            def publisher(intake,attachments):
                return {'published':[{'name':'screen.png','sender':'u','url':'https://github.com/user-attachments/assets/x'}],'manual':[]}
            task=promote(item,intakes,pipeline,publisher)
            self.assertIn('/local/screen.png',tasks.transcript(task['id']))
            self.assertIn('https://github.com/user-attachments/assets/x',gh.issues[0])

    def test_issue_is_not_created_until_attachment_publication_succeeds(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'; tasks=Store(path); EventStore(path); intakes=IntakeStore(path); gh=GitHub()
            request={'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m','sender':'u',
                     'project':'p','text':'需要导出','repository':'a/r'}
            item,_=intakes.begin(request); intakes.bind(item['id'],'m','thread')
            intakes.record(item['id'],'s','u','说完','complete')
            intakes.claim_promotion(item['id'])
            intakes.save_attachment(item['id'],'f','u','server.log','/tmp/server.log')
            item=intakes.get(item['id']); pipeline=Pipeline(tasks,gh,None)
            with self.assertRaises(RuntimeError):
                promote(item,intakes,pipeline,lambda *args:(_ for _ in ()).throw(RuntimeError('upload failed')))
            self.assertEqual(len(gh.issues),0)
            self.assertIsNone(tasks.task(1))
