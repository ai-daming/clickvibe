"""Recover completed Spec results from retained event files after a restart."""
import json
from pathlib import Path


def recover_spec(store,pipeline,is_alive,task_ids=None,watch=None):
    results=[]
    for claim in store.running_specs():
        ident=claim['task_id']
        if task_ids is not None and ident not in task_ids: continue
        if claim['pid'] and claim['process_marker'] and is_alive(claim['pid'],claim['process_marker']): continue
        if not store.conversation_ready(ident): continue
        task=store.task(ident)
        if task['revision'] != claim['revision']:
            store.finish_spec(ident,claim['worker'],claim['revision'])
            results.append((ident,'superseded')); continue
        result=None
        try:
            if watch: watch.check(ident)
            if store.task(ident)['revision']!=claim['revision']:
                store.finish_spec(ident,claim['worker'],claim['revision'])
                results.append((ident,'superseded')); continue
            path=Path(claim['event_path']) if claim['event_path'] else None
            records=[json.loads(line) for line in path.read_text(encoding='utf-8').splitlines()] if path and path.exists() else []
            event=next((record for record in reversed(records) if record.get('stage')=='spec'),None)
            if event and event.get('status')=='waiting':
                result={'status':'question','text':Path(event['detail']).read_text(encoding='utf-8')}
            elif event and event.get('status')=='ready':
                result={'status':'ready','contract':Path(event['detail']).read_text(encoding='utf-8')}
            elif event and event.get('status')=='blocked':
                result={'status':'blocked','reason':event.get('detail','')}
            if not result: raise ValueError('Spec result unavailable')
            identified=next((item for item in reversed(records) if item.get('stage')=='spec' and item.get('status')=='requester'),None)
            if identified:
                metadata=json.loads(Path(identified['detail']).read_text(encoding='utf-8'))
                if isinstance(metadata.get('requester'),str) and metadata['requester']:
                    result['requester']=metadata['requester']
            pipeline.spec_result(ident,result,claim['revision'])
            store.finish_spec(ident,claim['worker'],claim['revision'])
            results.append((ident,result['status']))
        except Exception:
            current=store.task(ident)
            if current and current['revision'] != claim['revision']:
                store.finish_spec(ident,claim['worker'],claim['revision'])
                results.append((ident,'superseded')); continue
            store.mark_spec_uncertain(ident,claim['worker'],claim['revision'],known_stopped=bool(claim['pid'] and claim['process_marker']))
            pipeline.notify(task,'Spec 执行结果待核对，请查看执行记录。',f"spec-recovery-{ident}-{claim['revision']}",'reconcile')
            results.append((ident,'reconcile'))
    return results
