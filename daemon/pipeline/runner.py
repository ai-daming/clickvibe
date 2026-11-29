"""Invoke the Issue pipeline using an explicit project identity and event stream."""
import json
from contextlib import nullcontext
import os
from pathlib import Path
import subprocess
import tempfile
from pipeline.credentials import identity_env
from pipeline.intake_model import ModelProviderError
from pipeline.read_retry import _classify


def _model_error(path):
    try:
        records=[json.loads(line) for line in path.read_text(encoding='utf-8').splitlines()]
        error=next((r for r in reversed(records) if r.get('stage')=='model' and r.get('status')=='error'),None)
        return _classify(ModelProviderError(error.get('detail','')))[0] if error else None
    except (OSError,ValueError,AttributeError,TypeError):
        return None


class RunnerError(Exception):
    def __init__(self,message,known_stopped=False):
        super().__init__(message)
        self.known_stopped=known_stopped


class PipelineRunner:
    def __init__(self, script, projects, verify_identity, run=subprocess.run, register_process=None, register_spec_process=None, state_dir=None):
        self.script, self.projects, self.verify_identity, self.run = str(script),projects,verify_identity,run
        self.register_process = register_process
        self.register_spec_process,self.state_dir=register_spec_process,state_dir

    def spec(self, project, issue, transcript, scope=None, task_id=None, revision=None, worker=None):
        settings=self.projects[project]
        self.verify_identity(project)
        env=identity_env(os.environ,settings['gh_config_dir'])
        if scope:
            env.pop('PIPELINE_BRANCH_SUFFIX',None)
            env.update(PIPELINE_WORK_KEY=scope['workspace'],PIPELINE_SESSION_SCOPE=scope['session'])
            if scope.get('branch_suffix'): env['PIPELINE_BRANCH_SUFFIX']=scope['branch_suffix']
        if self.register_spec_process:
            run_root=Path(self.state_dir)/'runs'; run_root.mkdir(parents=True,exist_ok=True)
            context=nullcontext(tempfile.mkdtemp(prefix=f'spec-{task_id}-',dir=run_root))
        else:
            context=tempfile.TemporaryDirectory(prefix='pipeline-spec-')
        with context as tmp:
            root=Path(tmp); dialogue=root/'dialogue.md'; events=root/'events.jsonl'
            dialogue.write_text(transcript,encoding='utf-8')
            env['PIPELINE_EVENT_FILE']=str(events)
            command=[self.script,'-c',settings['config'],'conversation',issue,str(dialogue)]
            try:
                if self.register_spec_process:
                    from pipeline.process_identity import marker
                    log=root/'execution.log'
                    with log.open('ab') as output:
                        proc=subprocess.Popen(command,env=env,stdin=subprocess.DEVNULL,stdout=output,stderr=subprocess.STDOUT,start_new_session=True)
                        stamp=marker(proc.pid)
                        if not stamp:
                            proc.terminate(); proc.wait(timeout=5)
                            raise RunnerError('unable to record Spec process identity; reconciliation required')
                        self.register_spec_process(task_id,worker,revision,proc.pid,stamp,str(events),str(log))
                        result=subprocess.CompletedProcess(command,proc.wait())
                else:
                    result=self.run(command,env=env,text=True,capture_output=True,stdin=subprocess.DEVNULL)
            except (OSError,subprocess.SubprocessError) as exc:
                raise RunnerError('Spec execution interrupted; reconcile before retry') from exc
            if result.returncode != 0:
                raise RunnerError(_model_error(events) or f'Spec execution failed: exit {result.returncode}',known_stopped=True)
            try:
                records=[json.loads(line) for line in events.read_text(encoding='utf-8').splitlines()]
                record=next(r for r in reversed(records) if r.get('stage')=='spec')
                status=record['status']
                if status=='waiting':
                    output={'status':'question','text':Path(record['detail']).read_text(encoding='utf-8')}
                elif status=='ready':
                    output={'status':'ready','contract':Path(record['detail']).read_text(encoding='utf-8')}
                elif status=='blocked':
                    output={'status':'blocked','reason':record.get('detail','')}
                else:
                    raise ValueError('unexpected status')
                identified=next((r for r in reversed(records) if r.get('stage')=='spec' and r.get('status')=='requester'),None)
                if identified:
                    metadata=json.loads(Path(identified['detail']).read_text(encoding='utf-8'))
                    if isinstance(metadata.get('requester'),str) and metadata['requester']:
                        output['requester']=metadata['requester']
                return output
            except (OSError,ValueError,KeyError,StopIteration,json.JSONDecodeError) as exc:
                raise RunnerError('Spec did not produce a usable structured result',known_stopped=True) from exc

    def loop(self, project, issue, db_path, job_id, guard_path, verify_merge, on_event=None, worker=None, scope=None):
        """Run development with a merge guard; events are delivered during execution."""
        import threading
        settings=self.projects[project]
        self.verify_identity(project)
        env=identity_env(os.environ,settings['gh_config_dir'])
        if scope:
            env.pop('PIPELINE_BRANCH_SUFFIX',None)
            env.update(PIPELINE_WORK_KEY=scope['workspace'],PIPELINE_SESSION_SCOPE=scope['session'])
            if scope.get('branch_suffix'): env['PIPELINE_BRANCH_SUFFIX']=scope['branch_suffix']
        env.update(GH_CONFIG_DIR=settings['gh_config_dir'], PIPELINE_GUARD_DB=str(db_path),
                   PIPELINE_GUARD_JOB=str(job_id), PIPELINE_MERGE_GUARD=str(guard_path),
                   PIPELINE_GITHUB_IDENTITY=settings.get('identity',''))
        run_root=Path(db_path).resolve().parent/'runs'
        run_root.mkdir(parents=True,exist_ok=True)
        with tempfile.TemporaryDirectory(prefix='pipeline-control-') as unused:
            tmp=tempfile.mkdtemp(prefix=f'job-{job_id}-',dir=run_root)
            events=Path(tmp)/'events.jsonl'; log=Path(tmp)/'execution.log'; env['PIPELINE_EVENT_FILE']=str(events)
            command=[self.script,'-c',settings['config'],'loop',issue]
            stop=threading.Event(); records=[]; errors=[]
            def read_events():
                offset=0
                while True:
                    if events.exists():
                        with events.open(encoding='utf-8') as f:
                            f.seek(offset)
                            while True:
                                pos=f.tell(); line=f.readline()
                                if not line or not line.endswith('\n'):
                                    f.seek(pos); break
                                offset=f.tell()
                                try:
                                    record=json.loads(line); records.append(record)
                                    if on_event: on_event(record)
                                except Exception as exc: errors.append(type(exc).__name__)
                    if stop.is_set(): break
                    stop.wait(.2)
            reader=threading.Thread(target=read_events,daemon=True); reader.start()
            try:
                if self.register_process:
                    from pipeline.process_identity import marker
                    with log.open('ab') as output:
                        proc=subprocess.Popen(command,env=env,stdin=subprocess.DEVNULL,stdout=output,stderr=subprocess.STDOUT,start_new_session=True)
                        stamp=marker(proc.pid)
                        if not stamp:
                            proc.terminate()
                            proc.wait(timeout=5)
                            raise RunnerError('unable to record process identity; reconciliation required')
                        self.register_process(job_id,worker,proc.pid,stamp,str(events),str(log))
                        result=subprocess.CompletedProcess(command,proc.wait())
                else:
                    result=self.run(command,env=env,text=True,capture_output=True,stdin=subprocess.DEVNULL)
            except (OSError,subprocess.SubprocessError) as exc:
                raise RunnerError('loop interrupted; reconcile before retry') from exc
            finally:
                stop.set(); reader.join()
            merged=next((e for e in reversed(records) if e.get('stage')=='merge' and e.get('status')=='merged'),None)
            if merged:
                repo=issue.rsplit('#',1)[0]; pr=merged.get('detail')
                if not pr or not verify_merge(repo,pr):
                    return {'status':'unknown','reason':'merge requires reconciliation','delivery_errors':errors}
                return {'status':'merged','pr':pr,'delivery_errors':errors}
            last_pr=next((e.get('detail') for e in reversed(records) if e.get('stage')=='coding' and e.get('status')=='pr'),None)
            if result.returncode==6:
                return {'status':'waiting','pr':last_pr,'reason':'manual merge or merge gate','delivery_errors':errors}
            if result.returncode!=0:
                return {'status':'blocked','pr':last_pr,'reason':_model_error(events) or f'pipeline exit {result.returncode}','delivery_errors':errors}
            return {'status':'unknown','pr':last_pr,'reason':'missing verified merge result','delivery_errors':errors}
