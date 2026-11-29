import importlib.util
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from pipeline.core import Store,Pipeline
from pipeline.runner import PipelineRunner
from pipeline.spec_worker import SpecWorker
from pipeline.scope import workspace_scope

path=Path(__file__).resolve().parents[1]/'skills'/'issue-pr-pipeline'/'tests'/'test_pipeline.py'
spec=importlib.util.spec_from_file_location('existing_pipeline_tests',path)
module=importlib.util.module_from_spec(spec); spec.loader.exec_module(module)

class GH: pass
class Channel:
    def reply(self,*args): pass

class RunnerIntegrationTest(unittest.TestCase):
    def test_followup_generation_uses_new_branch_and_preserves_old_worktree(self):
        import subprocess
        fixture=module.PipelineTest('runTest'); fixture.setUp()
        try:
            fixture.initialize_repo(); remote=fixture.root/'remote.git'
            subprocess.run(['git','clone','-q','--bare',str(fixture.repo),str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'remote','add','origin',str(remote)],check=True)
            subprocess.run(['git','-C',str(fixture.repo),'push','-q','origin','HEAD:dev'],check=True)
            old=fixture.work/'old-scope'/'issue-1'; old.mkdir(parents=True); (old/'uncommitted.txt').write_text('保留')
            result=fixture.run_pipeline('init','owner/repo#1',PIPELINE_WORK_KEY='new-scope',PIPELINE_BRANCH_SUFFIX='17-1')
            self.assertEqual(result.returncode,0,result.stderr)
            worktree=fixture.work/'new-scope'/'issue-1'/'wt'
            branch=subprocess.run(['git','-C',str(worktree),'branch','--show-current'],capture_output=True,text=True,check=True).stdout.strip()
            self.assertEqual(branch,'agent/issue-1-r17-1')
            self.assertEqual((old/'uncommitted.txt').read_text(),'保留')
        finally:
            fixture.tearDown()
    def test_real_shell_conversation_transfers_contract_and_queues(self):
        fixture=module.PipelineTest('runTest'); fixture.setUp()
        try:
            with tempfile.TemporaryDirectory() as tmp:
                tasks=Store(Path(tmp)/'db')
                request={'channel':'feishu','bot':'b','tenant':'t','chat':'g','message':'m','sender':'u',
                         'project':'p','text':'导出历史记录'}
                task,_=tasks.begin(request); tasks.attach_issue(task['id'],'owner/repo#1'); tasks.bind(task['id'],'root','thread')
                scoped=fixture.work/workspace_scope(tasks.task(task['id']))/'issue-1'
                (scoped/'logs').mkdir(parents=True)
                runner=PipelineRunner(module.SCRIPT,{'p':{'config':str(fixture.config),'gh_config_dir':str(fixture.root/'gh')}},lambda _:None,register_spec_process=tasks.register_spec_process,state_dir=tmp)
                worker=SpecWorker(tasks,Pipeline(tasks,GH(),Channel()),runner)
                env={**fixture.env,'AGENT_TEXT':'SPEC_RESULT: READY',
                     'AGENT_WRITE_OUTPUT':str(scoped/'.dialogue-contract.md'),'AGENT_WRITE_CONTENT':'导出历史记录'}
                with patch.dict(os.environ,env,clear=True):
                    result=worker.run_one('spec')
                self.assertEqual(result,'ready')
                self.assertEqual(tasks.task(task['id'])['state'],'queued')
                self.assertEqual(tasks.running_specs(),[])
                self.assertTrue(list((Path(tmp)/'runs').glob('spec-*/execution.log')))
                self.assertIn('导出历史记录',(scoped/'channel-conversation.md').read_text())
                prompt=(scoped/'conversation-output-prompt.md').read_text()
                self.assertIn('项目配置的目标分支是 `dev`',prompt)
                self.assertNotIn('__BASE__',prompt)
        finally:
            fixture.tearDown()

if __name__=='__main__': unittest.main()
