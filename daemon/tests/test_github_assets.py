import json
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from pipeline.github_assets import upload_asset


class GitHubAssetsTest(unittest.TestCase):
    def test_rejected_image_upload_falls_back_to_manual(self):
        import subprocess
        from pipeline.github_assets import AttachmentPublisher
        from pipeline.intake import IntakeStore
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db')
            item,_=store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m',
                                'sender':'u','project':'p','text':'need','repository':'a/r'})
            store.save_attachment(item['id'],'m1','u','a.png',Path(tmp)/'a.png')
            def rejected(*args): raise subprocess.CalledProcessError(1,['gh'],stderr='gh: unsupported (HTTP 422)')
            publisher=AttachmentPublisher(store,lambda p,r:'123',{'p':{'gh_config_dir':'/tmp/profile'}},rejected)
            result=publisher(item,store.attachments(item['id']))
            self.assertEqual(len(result['manual']),1)
            self.assertEqual(store.attachments(item['id'])[0]['upload_state'],'manual_required')
    def test_uploads_exact_file_without_shell_interpolation(self):
        calls=[]
        def run(argv,**kwargs):
            calls.append((argv,kwargs))
            return SimpleNamespace(stdout=json.dumps({'url':'https://github.com/user-attachments/assets/id'}))
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'original.log'; path.write_bytes(b'one\x00two')
            actual=upload_asset('123',path,'original.log','/tmp/profile',run=run)
            self.assertEqual(actual,'https://github.com/user-attachments/assets/id')
            self.assertIn(str(path),calls[0][0])
            self.assertEqual(calls[0][1]['env']['GH_CONFIG_DIR'],'/tmp/profile')

    def test_missing_remote_url_is_not_success(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'f.log'; path.write_bytes(b'log')
            with self.assertRaises(ValueError):
                upload_asset('123',path,'f.log','/tmp/profile',run=lambda *a,**k:SimpleNamespace(stdout='{}'))

    def test_partial_publication_keeps_succeeded_urls_and_stops_on_unknown(self):
        from pipeline.github_assets import AttachmentPublisher
        from pipeline.intake import IntakeStore
        with tempfile.TemporaryDirectory() as tmp:
            store=IntakeStore(Path(tmp)/'db')
            item,_=store.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'c','message':'m',
                                'sender':'u','project':'p','text':'need','repository':'a/r'})
            store.save_attachment(item['id'],'m1','u','a.png',Path(tmp)/'a.png')
            store.save_attachment(item['id'],'m2','u','b.png',Path(tmp)/'b.png')
            calls=[]
            def upload(repo,path,name,profile):
                calls.append(name)
                if name=='b.png': raise TimeoutError()
                return 'https://github.com/user-attachments/assets/a'
            publisher=AttachmentPublisher(store,lambda p,r:'123',{'p':{'gh_config_dir':'/tmp/profile'}},upload)
            with self.assertRaises(TimeoutError): publisher(item,store.attachments(item['id']))
            states=[a['upload_state'] for a in store.attachments(item['id'])]
            self.assertEqual(states,['uploaded','unknown'])
            with self.assertRaises(RuntimeError): publisher(item,store.attachments(item['id']))
            self.assertEqual(calls,['a.png','b.png'])
