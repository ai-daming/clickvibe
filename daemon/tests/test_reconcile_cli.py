import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from pipeline.store import Store

ROOT=Path(__file__).resolve().parents[1]
class CLITest(unittest.TestCase):
    def test_retry_discovery_after_confirming_no_group_message(self):
        from pipeline.core import Store as Tasks
        from pipeline.discovery import Discovery
        from tests.test_discovery import GitHubFake,ChannelFake,item
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); path=root/'db'; cfg=root/'config.json'
            cfg.write_text(json.dumps({'database':str(path),'bots':{},'projects':{}}))
            tasks=Tasks(path); github=GitHubFake(); channel=ChannelFake()
            now=['2026-11-13T00:00:00Z']; route={'project':'p','repo':'a/r','bot':'b','tenant':'t','chat':'g'}
            discovery=Discovery(tasks,github,channel,[route],clock=lambda:now[0])
            github.items=[item(1,'2026-11-13T00:01:00Z')]; now[0]='2026-11-13T00:05:00Z'
            discovery.scan(route); channel.fail_root=True
            with self.assertRaises(TimeoutError): discovery.admit_one()
            result=subprocess.run([sys.executable,'-m','pipeline','--config',str(cfg),'--retry-discovery','a/r#1'],
                                  cwd=ROOT,capture_output=True,text=True,timeout=5)
            self.assertEqual(result.returncode,0,result.stderr)
            channel.fail_root=False
            self.assertTrue(discovery.admit_one()['thread'])

    def test_confirm_unmerged_cli_checks_remote_before_resuming(self):
        import os
        from pipeline.core import Store as Tasks
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); path=root/'db'; cfg=root/'config.json'; fake=root/'gh'
            fake.write_text('#!/bin/sh\nif [ "$1" = api ]; then echo dev; else echo OPEN; fi\n'); fake.chmod(0o755)
            cfg.write_text(json.dumps({'database':str(path),'bots':{},'projects':{'p':{'repo':'a/r','identity':'dev','gh_config_dir':str(root)}}}))
            tasks=Tasks(path)
            task,_=tasks.begin({'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m',
                               'sender':'u','project':'p','text':'需求','issue':'a/r#1'})
            tasks.bind(task['id'],'root','thread'); tasks.ready(task['id'],'contract',1); job=tasks.claim('w',1)
            with tasks.connection() as db: db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?',(job['id'],))
            tasks.finish_job(job['id'],'w','unknown',pr='42',known_stopped=True)
            env={**os.environ,'PATH':str(root)+os.pathsep+os.environ['PATH']}
            result=subprocess.run([sys.executable,'-m','pipeline','--config',str(cfg),'--resolve-unmerged',str(job['id'])],
                                  cwd=ROOT,env=env,capture_output=True,text=True,timeout=5)
            self.assertEqual(result.returncode,0,result.stderr)
            self.assertEqual(tasks.task(task['id'])['state'],'spec')
    def test_retry_event_updates_only_explicit_reconciled_event(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); path=root/'db'; cfg=root/'config.json'
            cfg.write_text(json.dumps({'database':str(path),'bots':{},'projects':{}}))
            db=Store(path); db.receive_event('b','t','e',{'text':'hi'})
            db.claim_event('w'); db.finish_event('b','t','e','w','reconcile')
            result=subprocess.run([sys.executable,'-m','pipeline','--config',str(cfg),'--retry-event','b','t','e'],
                                  cwd=ROOT,capture_output=True,text=True,timeout=5)
            self.assertEqual(result.returncode,0,result.stderr)
            self.assertEqual(db.claim_event('next')['event_id'],'e')

    def test_retry_message_only_after_reconciliation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); path=root/'db'; cfg=root/'config.json'
            cfg.write_text(json.dumps({'database':str(path),'bots':{},'projects':{}}))
            db=Store(path); db.queue_message('b','t','m','root',{'text':'hello'})
            db.claim_message('w'); db.finish_message('b','t','m','w','reconcile')
            result=subprocess.run([sys.executable,'-m','pipeline','--config',str(cfg),'--retry-message','b','t','m'],
                                  cwd=ROOT,capture_output=True,text=True,timeout=5)
            self.assertEqual(result.returncode,0,result.stderr)
            self.assertEqual(db.claim_message('next')['id'],'m')

if __name__=='__main__': unittest.main()
