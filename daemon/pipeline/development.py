"""Run a claimed development job and enqueue topic progress."""
import hashlib
from pipeline.scope import execution_scope
from pipeline.reporting import merge_report


class DevelopmentWorker:
    def __init__(self, tasks, outbox, runner, guard, verify_merge, workers=2, details=None, watch=None, repo_cap=None):
        self.tasks,self.outbox,self.runner=tasks,outbox,runner
        self.guard,self.verify_merge,self.workers,self.details=guard,verify_merge,workers,details
        self.watch,self.repo_cap=watch,repo_cap

    def run_one(self, worker):
        job=self.tasks.claim(worker,self.workers,self.repo_cap)
        if not job: return None
        task=self.tasks.task(job['task_id'])
        if self.watch:
            try: self.watch.check(task['id'])
            except Exception as exc:
                self.tasks.defer_job(job['id'],worker,True,type(exc).__name__); return 'retry'
            # #199：preflight —— 初始 claim 后 body 编辑可能新增依赖 gate；
            # 有活动门时绝不开工。
            if self.tasks.has_active_gate(task['id']):
                self.tasks.defer_job(job['id'],worker,True,'dependency gate active'); return 'retry'
            current=self.tasks.task(task['id'])
            if current['revision']!=job['revision'] or current['state']!='running':
                self.tasks.defer_job(job['id'],worker,False); return 'superseded'
        if not self.tasks.conversation_ready(task['id']):
            self.tasks.defer_job(job['id'],worker,True,delay=0); return 'retry'
        if task['pr']:
            repo=task['issue'].rsplit('#',1)[0]
            try: merged=self.verify_merge(task['project'],repo,task['pr'])
            except Exception as exc:
                self.tasks.defer_job(job['id'],worker,True,type(exc).__name__); return 'retry'
            if merged:
                key=hashlib.sha256(f"external-merge:{task['id']}:{task['pr']}".encode()).hexdigest()[:40]
                self.tasks.mark_external_merged_with_changes(task['id'],task['pr'],key)
                self.tasks.defer_job(job['id'],worker,False); return 'superseded'
        def notify(text,key):
            if task['channel']=='dsh':
                return  # durable run logs and task/job state cover development on DSH
            message_id=hashlib.sha256(f"{job['id']}:{key}".encode()).hexdigest()[:40]
            self.outbox.queue_message(task['bot'],task['tenant'],message_id,task['root'],{'text':text})
        def event(e):
            stage,status,detail=e.get('stage'),e.get('status'),e.get('detail','')
            if stage=='coding' and status=='started': notify(f"开始第 {detail} 轮开发。",f'coding:{detail}')
            elif stage=='coding' and status=='pr': notify(f"已创建或更新 PR #{detail}，准备代码审查。",f'pr:{detail}')
            elif stage=='review' and status!='started': notify(f"代码审查结果：{status}（第 {detail} 轮）。",f'review:{detail}:{status}')
        completed=False
        try:
            result=self.runner.loop(task['project'],task['issue'],self.tasks.path,job['id'],self.guard,lambda repo,pr:self.verify_merge(task['project'],repo,pr),event,worker=worker,scope=execution_scope(task))
            completed=True
            status=result['status']
        except Exception:
            status='unknown'; result={'status':'unknown'}
        if status=='waiting' and result.get('approval'):
            # Reviewed manual candidate (#191): captured from the actual run;
            # persisted in the same finish_job transaction as the slot release.
            candidate=result['approval']
        else:
            candidate=None
        if self.tasks.merge_pending(job['id']):
            if status=='merged':
                self.tasks.mark_merged_issue_uncertain(job['id'],worker,'（合并结果核对未完成）')
            else:
                status='unknown'; result={'status':'unknown','pr':result.get('pr'),
                                          'reason':'合并请求结果不明，请先核对 GitHub 上的 PR。'}
        if status=='merged' and self.watch:
            try:
                self.watch.check(task['id'])
                current=self.tasks.task(task['id'])
                if current['revision']!=job['revision'] or current['state']!='running':
                    self.tasks.mark_merged_issue_uncertain(job['id'],worker,'')
            except Exception:
                self.tasks.mark_merged_issue_uncertain(job['id'],worker,'（合并后核对失败）')
        if status=='merged':
            repo=task['issue'].rsplit('#',1)[0]
            message=merge_report(task['project'],repo,result['pr'],self.details)
        else:
            message=f"流水线目前状态：{status}；{result.get('reason','请查看执行记录')}。"
            if status in ('blocked','unknown'):
                message+='如需重试，请回复“恢复”，我会先核对是否可以安全继续。'
        message_id=hashlib.sha256(f"{job['id']}:result".encode()).hexdigest()[:40]
        envelope=(task['bot'],task['tenant'],message_id,task['root'],{'text':message})
        self.tasks.finish_job(job['id'],worker,status,pr=result.get('pr'),message=envelope,known_stopped=completed,
                              candidate=candidate)
        return status
