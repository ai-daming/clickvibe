"""Invoke the Issue pipeline using an explicit project identity and event stream."""
import json
from contextlib import nullcontext
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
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
    def __init__(self, script, projects, verify_identity, run=subprocess.run, register_process=None, register_spec_process=None, state_dir=None, roles=None, stats=None, wave_engine=False):
        self.script, self.projects, self.verify_identity, self.run = str(script),projects,verify_identity,run
        self.register_process = register_process
        self.register_spec_process,self.state_dir=register_spec_process,state_dir
        self.roles=roles
        self.stats=stats  # optional StatsRecorder; observation is best-effort
        # Wave 并发引擎 (#197)：默认在 Daemon 常驻路径开启（本 runner 构造时注入）；
        # 未注入 wave_engine 的旧 CLI 调用方保持 legacy 单 agent 路径不变。
        # wave_event_sink 由 Control API service 附加，用于把 coding 子进程经
        # PIPELINE_EVENT_FILE 上报的 wave 进度发布为 SSE wave.progress（契约形状），
        # 事件 id/cursor/resync 复用既有 EventBus。
        self.wave_engine=wave_engine
        self.wave_event_sink=None

    @staticmethod
    def _read_records(path):
        """Read-only parse of durable NDJSON: complete valid dict rows, in order;
        malformed or incomplete lines are skipped, never fatal."""
        rows = []
        try:
            for line in Path(path).read_text(encoding='utf-8').splitlines():
                try:
                    record = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if isinstance(record, dict):
                    rows.append(record)
        except (OSError, UnicodeError):
            pass
        return rows

    def _observe(self, action):
        """Stats observation is best-effort and isolated from run outcomes."""
        if not self.stats:
            return
        try:
            action()
        except Exception as exc:
            import sys
            print(f'stats: observation failed: {exc}', file=sys.stderr)

    def _role_env(self, project, issue, stages):
        """RoleRouter env overrides for this launch; {} keeps legacy behaviour.
        Resolution happens at launch time only — running processes keep their
        current backend/model (hot at next execution launch, never live).
        Only explicitly configured roles are routed; resolution errors
        propagate instead of silently running the wrong backend."""
        if not self.roles: return {}
        settings=self.projects[project]
        repo=self.roles.repo_for_issue(settings,issue)
        if not repo: return {}
        return self.roles.launch_env(repo,stages)

    def _wave_stages(self):
        """Wave engine (#197) also transfers the orchestrator binding so the
        in-process plan call uses the same Repo-level routing; legacy stages
        stay for the shell review/merge path."""
        return ['spec','coding','review'] if self.wave_engine else ['coding','review']

    def spec(self, project, issue, transcript, scope=None, task_id=None, revision=None, worker=None):
        settings=self.projects[project]
        self.verify_identity(project)
        env=identity_env(os.environ,settings['gh_config_dir'])
        env.update(self._role_env(project,issue,['spec']))
        if scope:
            env.pop('PIPELINE_BRANCH_SUFFIX',None)
            env.update(PIPELINE_WORK_KEY=scope['workspace'],PIPELINE_SESSION_SCOPE=scope['session'])
            if scope.get('branch_suffix'): env['PIPELINE_BRANCH_SUFFIX']=scope['branch_suffix']
        if self.register_spec_process:
            run_root=Path(self.state_dir)/'runs'; run_root.mkdir(parents=True,exist_ok=True)
            context=nullcontext(tempfile.mkdtemp(prefix=f'spec-{task_id}-',dir=run_root))
        else:
            context=tempfile.TemporaryDirectory(prefix='pipeline-spec-')
        started=time.time()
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
            finally:
                # Observation happens here for both success and failure, before
                # the temp event file disappears; unknown errors stay untouched.
                if self.stats and task_id is not None:
                    self._observe(lambda: self.stats.observe_spec_runtime(
                        task_id, str(events), started, time.time()))
                    self._observe(lambda: self.stats.observe_spec(
                        task_id, self._read_records(events), source=str(events)))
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

    def loop(self, project, issue, db_path, job_id, guard_path, verify_merge, on_event=None, worker=None, scope=None, task_id=None):
        """Run development with a merge guard; events are delivered during execution."""
        import threading
        settings=self.projects[project]
        self.verify_identity(project)
        env=identity_env(os.environ,settings['gh_config_dir'])
        env.update(self._role_env(project,issue,self._wave_stages()))
        if scope:
            env.pop('PIPELINE_BRANCH_SUFFIX',None)
            env.update(PIPELINE_WORK_KEY=scope['workspace'],PIPELINE_SESSION_SCOPE=scope['session'])
            if scope.get('branch_suffix'): env['PIPELINE_BRANCH_SUFFIX']=scope['branch_suffix']
        env.update(GH_CONFIG_DIR=settings['gh_config_dir'], PIPELINE_GUARD_DB=str(db_path),
                   PIPELINE_GUARD_JOB=str(job_id), PIPELINE_MERGE_GUARD=str(guard_path),
                   PIPELINE_GITHUB_IDENTITY=settings.get('identity',''))
        if self.wave_engine:
            env['PIPELINE_WAVE_ENGINE']='1'
            # Shell delivery semantics (#197): run.sh executes the wave coding
            # module with the interpreter injected here (python3 is only the
            # direct-compatibility default inside run.sh).
            env['PIPELINE_PYTHON']=sys.executable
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
                                    if record.get('stage')=='wave' and self.wave_event_sink:
                                        try: self.wave_event_sink(json.loads(record['detail']))
                                        except (ValueError,KeyError,TypeError): pass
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
                # Persist stage/usage evidence before the temp event file
                # disappears; also on interruption, with whatever was collected.
                self._observe(lambda: self.stats.observe_loop(
                    None, records, source=str(events), job_id=job_id))
            merged=next((e for e in reversed(records) if e.get('stage')=='merge' and e.get('status')=='merged'),None)
            if merged:
                repo=issue.rsplit('#',1)[0]; pr=merged.get('detail')
                if not pr or not verify_merge(repo,pr):
                    return {'status':'unknown','reason':'merge requires reconciliation','delivery_errors':errors}
                return {'status':'merged','pr':pr,'delivery_errors':errors}
            last_pr=next((e.get('detail') for e in reversed(records) if e.get('stage')=='coding' and e.get('status')=='pr'),None)
            approval=None
            for e in reversed(records):
                if e.get('stage')=='review' and e.get('status')=='approved':
                    try:
                        candidate=json.loads(e.get('detail',''))
                        if isinstance(candidate,dict) and {'pr','head','base','round','contract'} <= set(candidate):
                            approval=candidate
                    except ValueError:
                        pass
                    break
            if result.returncode==6:
                if approval:
                    # Manual policy: waiting exit carries the reviewed evidence
                    # captured from this actual run (never from user bodies).
                    return {'status':'waiting','pr':last_pr,'reason':'manual merge or merge gate',
                            'approval':approval,'delivery_errors':errors}
                return {'status':'waiting','pr':last_pr,'reason':'manual merge or merge gate','delivery_errors':errors}
            if result.returncode!=0:
                return {'status':'blocked','pr':last_pr,'reason':_model_error(events) or f'pipeline exit {result.returncode}','delivery_errors':errors}
            return {'status':'unknown','pr':last_pr,'reason':'missing verified merge result','delivery_errors':errors}

    def finish(self, project, issue, db_path, job_id, guard_path, verify_merge, round,
               scope=None, evidence=None, register_process=None, worker=None):
        """Execute the recorded manual approval: run.sh finish with the same
        repo config, execution scope (WORK_KEY/SESSION_SCOPE/BRANCH_SUFFIX,
        exactly like loop), guard DB/job/identity and FORCE reset to 0 (the
        API never passes a bypass). The exact approved candidate (PR/head/base/
        legacy contract fingerprint/round) is bound into the shell environment
        and re-compared against the local reviewed state inside cmd_finish, so
        newer local evidence can never bypass the original reviewed candidate.
        When process registration is available the child pid/marker is recorded
        so resolve_unmerged cannot release it while it is alive. Known gate
        denials (no external write) raise known_stopped; crashes/unknown
        outcomes raise ambiguous RunnerErrors."""
        settings=self.projects[project]
        self.verify_identity(project)
        env=identity_env(os.environ,settings['gh_config_dir'])
        env.update(GH_CONFIG_DIR=settings['gh_config_dir'],
                   PIPELINE_GUARD_DB=str(db_path),PIPELINE_GUARD_JOB=str(job_id),
                   PIPELINE_MERGE_GUARD=str(guard_path),
                   PIPELINE_GITHUB_IDENTITY=settings.get('identity',''),
                   FORCE='0')
        if scope:
            env.pop('PIPELINE_BRANCH_SUFFIX',None)
            env.update(PIPELINE_WORK_KEY=scope['workspace'],PIPELINE_SESSION_SCOPE=scope['session'])
            if scope.get('branch_suffix'): env['PIPELINE_BRANCH_SUFFIX']=scope['branch_suffix']
        if evidence:
            env.update(PIPELINE_APPROVED_PR=str(evidence['pr']),
                       PIPELINE_APPROVED_HEAD=evidence['head'],
                       PIPELINE_APPROVED_BASE=evidence['base'],
                       PIPELINE_APPROVED_CONTRACT=evidence['contract'],
                       PIPELINE_APPROVED_ROUND=str(evidence['round']))
        run_root=Path(db_path).resolve().parent/'runs'
        run_root.mkdir(parents=True,exist_ok=True)
        tmp=tempfile.mkdtemp(prefix=f'approve-{job_id}-',dir=run_root)
        events=Path(tmp)/'events.jsonl'; log=Path(tmp)/'execution.log'
        env['PIPELINE_EVENT_FILE']=str(events)
        command=[self.script,'-c',settings['config'],'finish',issue,str(round)]
        try:
            if register_process:
                from pipeline.process_identity import marker
                def _abort_child(proc):
                    # Terminate only the owned child; escalate to kill, never
                    # leave a running child behind on a registration failure.
                    proc.terminate()
                    try:
                        proc.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait()
                with log.open('ab') as output:
                    proc=subprocess.Popen(command,env=env,stdin=subprocess.DEVNULL,
                                          stdout=output,stderr=subprocess.STDOUT,start_new_session=True)
                    stamp=marker(proc.pid)
                    if not stamp:
                        _abort_child(proc)
                        raise RunnerError('unable to record merge process identity; reconcile before retry')
                    try:
                        # The exact claimed worker is mandatory: the store's
                        # registration is keyed on it.
                        register_process(job_id,worker,proc.pid,stamp,str(events),str(log))
                    except Exception as exc:
                        _abort_child(proc)
                        raise RunnerError(f'merge process registration failed ({exc}); reconcile before retry') from exc
                    result=subprocess.CompletedProcess(command,proc.wait())
            else:
                result=self.run(command,env=env,text=True,capture_output=True,stdin=subprocess.DEVNULL)
        except (OSError,subprocess.SubprocessError) as exc:
            raise RunnerError('manual merge execution interrupted; reconcile before retry') from exc
        try:
            records=[json.loads(line) for line in events.read_text(encoding='utf-8').splitlines()]
        except (OSError,ValueError):
            records=[]
        merged=next((e for e in reversed(records) if e.get('stage')=='merge' and e.get('status')=='merged'),None)
        if merged:
            repo=issue.rsplit('#',1)[0]; pr=merged.get('detail')
            if not pr or not verify_merge(repo,pr):
                raise RunnerError('merge outcome requires reconciliation')
            return {'status':'merged','pr':pr}
        if result.returncode==0:
            raise RunnerError('finish reported success without a verified merge event')
        raise RunnerError(f'manual merge refused by gate: exit {result.returncode}',known_stopped=True)
