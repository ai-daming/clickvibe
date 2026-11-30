import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from pipeline.runner import PipelineRunner, RunnerError

class RunnerTest(unittest.TestCase):
    def test_model_error_is_reported_for_spec_and_review(self):
        error={'stage':'model','status':'error','detail':'402: {"code":"insufficient_balance"}'}
        def run(argv,**kwargs):
            Path(kwargs['env']['PIPELINE_EVENT_FILE']).write_text(json.dumps(error)+'\n')
            return subprocess.CompletedProcess(argv,4,'','')
        with tempfile.TemporaryDirectory() as tmp:
            runner=PipelineRunner('/pipeline/run.sh',{'p':{'config':'/c','gh_config_dir':'/gh'}},lambda _:None,run)
            with self.assertRaisesRegex(RunnerError,'额度不足'):
                runner.spec('p','a/r#1','需求')
            result=runner.loop('p','a/r#1',str(Path(tmp)/'db'),1,'/guard',lambda *args:False)
            self.assertIn('额度不足',result['reason'])

    def test_spec_uses_configured_identity_and_returns_question(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); question=root/'q.md'; question.write_text('是否保留历史？')
            seen=[]
            def run(argv,**kwargs):
                seen.append((argv,kwargs))
                meta=root/'requester.json'; meta.write_text(json.dumps({'requester':'ou_original'}))
                event={'stage':'spec','status':'waiting','detail':str(question)}
                identification={'stage':'spec','status':'requester','detail':str(meta)}
                Path(kwargs['env']['PIPELINE_EVENT_FILE']).write_text(json.dumps(identification)+'\n'+json.dumps(event)+'\n')
                return subprocess.CompletedProcess(argv,0,'','')
            checks=[]
            runner=PipelineRunner('/pipeline/run.sh',{'p':{'config':'/cfg.json','gh_config_dir':'/gh'}},checks.append,run)
            result=runner.spec('p','a/repo#1','小王：需求')
            self.assertEqual(result['status'],'question')
            self.assertEqual(result['text'],'是否保留历史？')
            self.assertEqual(result['requester'],'ou_original')
            self.assertEqual(checks,['p'])
            self.assertEqual(seen[0][1]['env']['GH_CONFIG_DIR'],'/gh')
            self.assertIn('conversation',seen[0][0])
    def test_loop_uses_guard_and_reports_verified_merge(self):
        with tempfile.TemporaryDirectory() as tmp:
            seen=[]
            def run(argv, **kwargs):
                seen.append((argv,kwargs))
                Path(kwargs['env']['PIPELINE_EVENT_FILE']).write_text(
                    json.dumps({'stage':'merge','status':'merged','detail':'42'})+'\n')
                return subprocess.CompletedProcess(argv,0,'','')
            runner=PipelineRunner('/pipeline/run.sh',{'p':{'config':'/cfg','gh_config_dir':'/gh'}},lambda _:None,run)
            result=runner.loop('p','a/repo#1',str(Path(tmp)/'db.sqlite'),5,'/bin/guard',lambda repo,pr:True)
            self.assertEqual(result['status'],'merged')
            self.assertEqual(result['pr'],'42')
            env=seen[0][1]['env']
            self.assertEqual(env['PIPELINE_GUARD_JOB'],'5')
            self.assertEqual(env['PIPELINE_GUARD_DB'],str(Path(tmp)/'db.sqlite'))
            self.assertEqual(env['PIPELINE_MERGE_GUARD'],'/bin/guard')

    def test_real_spec_process_persists_recovery_information(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); question=root/'q'; question.write_text('问题')
            script=root/'runner'
            script.write_text("#!/bin/sh\nprintf '%s\\n' '{\"stage\":\"spec\",\"status\":\"waiting\",\"detail\":\""+str(question)+"\"}' >> \"$PIPELINE_EVENT_FILE\"\nsleep 1\n")
            script.chmod(0o755); registered=[]
            runner=PipelineRunner(script,{'p':{'config':'/c','gh_config_dir':'/gh'}},lambda _:None,
                    register_spec_process=lambda *args:registered.append(args), state_dir=root)
            result=runner.spec('p','a/r#1','需求',task_id=2,revision=3,worker='w')
            self.assertEqual(result['text'],'问题')
            self.assertEqual(registered[0][:3],(2,'w',3))
            self.assertTrue(Path(registered[0][5]).exists())

    def test_real_process_records_identity_and_keeps_logs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp); script=root/'fake-runner'
            script.write_text("""#!/bin/sh
printf '%s\\n' '{"stage":"merge","status":"merged","detail":"42"}' >> "$PIPELINE_EVENT_FILE"
printf 'execution log\\n'
sleep 1
""")
            script.chmod(0o755); registered=[]
            runner=PipelineRunner(script,{'p':{'config':'/cfg','gh_config_dir':'/gh'}},lambda _:None,
                                  register_process=lambda *args:registered.append(args))
            result=runner.loop('p','a/repo#1',str(root/'db'),5,'/bin/guard',lambda repo,pr:True,worker='w')
            self.assertEqual(result['status'],'merged')
            self.assertEqual(registered[0][0:2],(5,'w'))
            self.assertTrue(registered[0][2]>0)
            self.assertTrue(Path(registered[0][5]).exists())

    def test_missing_event_does_not_claim_success(self):
        runner=PipelineRunner('/pipeline/run.sh',{'p':{'config':'/c','gh_config_dir':'/gh'}},lambda _:None,
                              lambda argv,**kw:subprocess.CompletedProcess(argv,0,'',''))
        with self.assertRaises(RunnerError): runner.spec('p','a/r#1','需求')

if __name__=='__main__': unittest.main()
