import importlib.util
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from pipeline.core import Store as Tasks,Pipeline
from pipeline.store import Store as Outbox
from pipeline.runner import PipelineRunner
from pipeline.spec_worker import SpecWorker
from pipeline.scope import workspace_scope
from pipeline.development import DevelopmentWorker

root=Path(__file__).resolve().parents[1]
spec=importlib.util.spec_from_file_location('existing_pipeline_tests',root/'skills/issue-pr-pipeline/tests/test_pipeline.py')
module=importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
class GH: pass
class Channel:
    def reply(self,*args): pass

class ShellEndToEndTest(unittest.TestCase):
    def test_spec_queue_and_guarded_loop_use_real_shell_with_fake_agents(self):
        fixture=module.PipelineTest('runTest'); fixture.setUp()
        try:
            fixture.initialize_repo()
            remote=fixture.root/'remote.git'
            subprocess.run(['git','clone','-q','--bare',str(fixture.repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'remote','add','origin',str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'push','-q','origin','HEAD:dev'],check=True)
            with tempfile.TemporaryDirectory() as tmp:
                path=Path(tmp)/'db'; tasks=Tasks(path); outbox=Outbox(path)
                request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                         'project':'p','text':'导出历史记录'}
                task,_=tasks.begin(request); tasks.attach_issue(task['id'],'owner/repo#1'); tasks.bind(task['id'],'root','thread')
                scoped=fixture.work/workspace_scope(tasks.task(task['id']))/'issue-1'
                (scoped/'logs').mkdir(parents=True)
                runner=PipelineRunner(module.SCRIPT,{'p':{'config':str(fixture.config),'gh_config_dir':str(fixture.root/'gh')}},lambda _:None,register_process=tasks.register_process)
                spec_worker=SpecWorker(tasks,Pipeline(tasks,GH(),Channel()),runner)
                env={**fixture.env,'AGENT_TEXT':'SPEC_RESULT: READY',
                     'AGENT_WRITE_OUTPUT':str(scoped/'.dialogue-contract.md'),'AGENT_WRITE_CONTENT':'导出历史记录'}
                with patch.dict(os.environ,env,clear=True): self.assertEqual(spec_worker.run_one('spec'),'ready')
                dev=DevelopmentWorker(tasks,outbox,runner,root/'bin/merge-guard',lambda *args:True)
                env={**fixture.env,'AGENT_FLOW':'1','REMOTE_GIT':str(remote),'HEAD_FROM':str(scoped/'wt')}
                with patch.dict(os.environ,env,clear=True): status=dev.run_one('dev')
                if status != 'merged':
                    rows=tasks.running_jobs()
                    logs=list((Path(tmp)/'runs').glob('*/execution.log'))
                    self.fail(f"status={status}, running={rows}, logs={[p.read_text() for p in logs]}")
                self.assertEqual(tasks.task(task['id'])['state'],'merged')
                self.assertIn('pr merge',fixture.calls.read_text())
                self.assertTrue(any('42' in item['payload'] for item in outbox.pending_messages()))
        finally: fixture.tearDown()

if __name__=='__main__': unittest.main()
