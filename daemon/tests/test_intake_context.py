import json
from pathlib import Path
import subprocess
import tempfile
import unittest
import zipfile
from unittest.mock import patch
from types import SimpleNamespace
from pipeline.intake_context import fresh_checkout,attachment_views


class IntakeContextTest(unittest.TestCase):
    def test_checkout_retry_removes_partial_clone(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo=Path(tmp)/'source'; repo.mkdir(); config=Path(tmp)/'config.json'
            config.write_text(json.dumps({'repos':{'a/r':{'main_repo_path':str(repo),'base_branch':'main'}}}))
            calls=[]
            def run(cmd,**kwargs):
                if 'get-url' in cmd: return SimpleNamespace(stdout='https://example.invalid/a/r.git')
                dest=Path(cmd[-1]); calls.append(dest)
                if len(calls)==1:
                    dest.mkdir(); (dest/'partial').write_text('partial')
                    raise subprocess.CalledProcessError(128,cmd,stderr='connection reset')
                self.assertFalse(dest.exists()); dest.mkdir()
                return SimpleNamespace(stdout='')
            with patch('pipeline.intake_context.subprocess.run',side_effect=run), patch('pipeline.read_retry.time.sleep'):
                with fresh_checkout({'config':str(config),'repositories':['a/r']},'a/r') as snapshot:
                    self.assertTrue(Path(snapshot).is_dir())
            self.assertEqual(len(calls),2)
    def test_docx_view_preserves_original_and_exposes_text(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'需求.docx'
            with zipfile.ZipFile(path,'w') as z:
                z.writestr('word/document.xml','<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>需要图标</w:t></w:r></w:p></w:body></w:document>')
            with attachment_views([{'name':path.name,'path':str(path)}]) as views:
                converted=Path(views[0]['readable_path'])
                self.assertIn('需要图标',converted.read_text()); self.assertEqual(views[0]['path'],str(path))
            self.assertFalse(converted.exists()); self.assertTrue(path.exists())

    def test_investigation_reads_remote_branch_not_dirty_checkout(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); repo=root/'work'; repo.mkdir()
            subprocess.run(['git','init','-q','-b','main',str(repo)],check=True)
            (repo/'theme.txt').write_text('remote theme')
            subprocess.run(['git','-C',str(repo),'add','theme.txt'],check=True)
            subprocess.run(['git','-C',str(repo),'-c','user.name=Test','-c','user.email=t@example.invalid',
                            'commit','-qm','init'],check=True)
            remote=root/'remote.git'; subprocess.run(['git','clone','-q','--bare',str(repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(repo),'remote','add','origin',str(remote)],check=True)
            (repo/'theme.txt').write_text('uncommitted local work')
            config=root/'config.json'; config.write_text(json.dumps({'repos':{'a/r':{'main_repo_path':str(repo),'base_branch':'main'}}}))
            with fresh_checkout({'config':str(config),'repositories':['a/r']},'a/r') as snapshot:
                self.assertEqual((Path(snapshot)/'theme.txt').read_text(),'remote theme')
            self.assertEqual((repo/'theme.txt').read_text(),'uncommitted local work')
