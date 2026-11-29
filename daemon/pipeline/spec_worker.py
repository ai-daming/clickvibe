"""Claim and run a single Spec revision without blocking other conversations."""
from pipeline.scope import execution_scope
from pipeline.runner import RunnerError


class SpecWorker:
    def __init__(self, store, pipeline, runner, limit=None, watch=None):
        self.store,self.pipeline,self.runner,self.limit,self.watch=store,pipeline,runner,limit,watch

    def run_one(self, worker):
        task=self.store.claim_spec(worker) if self.limit is None else self.store.claim_spec(worker,self.limit)
        if task is None: return None
        result=None
        if self.watch:
            try: self.watch.check(task['id'])
            except Exception as exc:
                self.store.defer_spec(task['id'],worker,task['revision'],type(exc).__name__); return 'retry'
            current=self.store.task(task['id'])
            if current['revision']!=task['revision'] or current['state']!='spec':
                self.store.finish_spec(task['id'],worker,task['revision']); return 'superseded'
        try:
            transcript=self.store.transcript(task['id'])
            if self.watch:
                context=self.watch.spec_context(task['id'])
                if context: transcript+='\n'+context
            result=self.runner.spec(task['project'],task['issue'],transcript,scope=execution_scope(task),task_id=task['id'],revision=task['revision'],worker=worker)
            if self.watch: self.watch.check(task['id'])
            if not self.store.conversation_ready(task['id']):
                self.store.discard_completed_spec(task['id'],worker,task['revision']); return 'retry'
            current=self.store.task(task['id'])
            if current['revision'] != task['revision']:
                self.store.finish_spec(task['id'],worker,task['revision'])
                return 'superseded'
            self.pipeline.spec_result(task['id'],result,task['revision'])
            self.store.finish_spec(task['id'],worker,task['revision'])
            return result['status']
        except Exception as exc:
            current=self.store.task(task['id'])
            if result is not None and current['revision'] != task['revision']:
                self.store.finish_spec(task['id'],worker,task['revision'])
                return 'superseded'
            self.store.mark_spec_uncertain(task['id'],worker,task['revision'],
                                           known_stopped=result is not None or getattr(exc,'known_stopped',False))
            detail=str(exc) if isinstance(exc,RunnerError) and getattr(exc,'known_stopped',False) else type(exc).__name__
            self.pipeline.channel.reply(task,f"Spec 执行中断，结果待核对（{detail}）。如需重试，请回复“恢复”，我会先核对是否可以安全继续。",f"spec-uncertain-{task['id']}-{task['revision']}")
            return 'reconcile'
