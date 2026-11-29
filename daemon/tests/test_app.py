import tempfile
import unittest
from pathlib import Path
from pipeline.app import build_components

class AppTest(unittest.TestCase):
    def test_disabling_new_intake_still_preserves_attachments_on_existing_issue(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); cfg={'database':str(root/'db'),'enable_intake':False,
                'bots':{'b':{'tenant':'t','open_id':'bo','app_id':'a','app_secret_env':'TEST_SECRET',
                              'domain':'https://open.feishu.cn','groups':{'g':'p'}}},
                'projects':{'p':{'repo':'a/r','identity':'dev','gh_config_dir':'/g','config':'/c'}}}
            components=build_components(cfg,{'TEST_SECRET':'placeholder'})
            tasks=components['tasks']; dispatcher=components['dispatcher']
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                               'sender':'github','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread')
            original=root/'log.txt'; original.write_text('原始记录')
            followup=dispatcher.attachment_followup
            self.assertIsNotNone(followup)
            followup.save_resource=lambda *args:original
            followup.publish=lambda *args:{'published':[{'url':'https://github.com/user-attachments/assets/x'}],'manual':[]}
            notes=[]; components['pipeline'].github.append_note=lambda *args:notes.append(args)
            dispatcher.receive('b',{'tenant':'t','chat':'g','thread':'thread','message_id':'file','sender':'u',
                                    'text':'','attachment':{'type':'file','name':'log.txt'}})
            self.assertIn(str(original),tasks.transcript(task['id']))
            self.assertIn('user-attachments',notes[0][1])
            components['channel'].create_thread=lambda bot,tenant,message,text,key:(message,'new-thread')
            opened=dispatcher.receive('b',{'tenant':'t','chat':'g','thread':None,'message_id':'another','sender':'u',
                                           'text':'https://github.com/a/r/issues/2','mentioned':True})
            self.assertEqual(opened['issue'],'a/r#2')
            self.assertIsNone(components['intakes'].by_thread('feishu','b','t','g','new-thread'))
    def test_intake_can_be_enabled_without_changing_existing_projects(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg={'database':str(Path(tmp)/'db'),'enable_intake':True,'bots':{'b':{'tenant':'t','open_id':'bo','app_id':'a',
                'app_secret_env':'TEST_SECRET','domain':'https://open.feishu.cn','groups':{'g':'p'}}},
                'projects':{'p':{'repo':'a/r','identity':'dev','gh_config_dir':'/g','config':'/c'}}}
            components=build_components(cfg,{'TEST_SECRET':'placeholder'})
            self.assertIsNotNone(components['intakes'])
            self.assertIsNotNone(components['dispatcher'].intake)
    def test_configures_separate_bot_clients_and_two_workers(self):
        with tempfile.TemporaryDirectory() as tmp:
            cfg={'database':str(Path(tmp)/'db'),'bots':{'one':{'tenant':'t1','open_id':'bo1','app_id':'a1',
                    'app_secret_env':'TEST_SECRET','domain':'https://open.feishu.cn','groups':{'g1':'p'}},
                 'two':{'tenant':'t2','open_id':'bo2','app_id':'a2','app_secret_env':'TEST_SECRET',
                    'domain':'https://open.larksuite.com','groups':{'g2':'p'}}},
                 'projects':{'p':{'repo':'a/r','identity':'dev','gh_config_dir':'/g','config':'/c'}}}
            components=build_components(cfg,{'TEST_SECRET':'placeholder'})
            self.assertEqual(components['workers'],2)
            self.assertEqual(set(components['channel'].clients),{('one','t1'),('two','t2')})
            self.assertEqual(components['channel'].clients[('one','t1')].base_url,'https://open.feishu.cn')
    def test_missing_secret_is_reported_without_value(self):
        cfg={'database':'/tmp/unused','bots':{'b':{'tenant':'t','groups':{},'app_secret_env':'MISSING'}},'projects':{}}
        with self.assertRaises(ValueError): build_components(cfg,{})

if __name__=='__main__': unittest.main()
