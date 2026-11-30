"""Reconcile completed orphan processes with their durable events and GitHub."""
import hashlib
import json
from pathlib import Path
from pipeline.reporting import merge_report


def reconcile_stopped(tasks,outbox,is_alive,verify_merge,job_ids=None,details=None,watch=None):
    results=[]
    for job in tasks.running_jobs():
        if job_ids is not None and job['id'] not in job_ids:
            continue
        if job['pid'] and job['process_marker'] and is_alive(job['pid'],job['process_marker']):
            continue
        if not tasks.conversation_ready(job['task_id']):
            continue
        task=tasks.task(job['task_id']); pr=None
        path=Path(job['event_path']) if job['event_path'] else None
        if path and path.is_file():
            for line in path.read_text(encoding='utf-8').splitlines():
                try: event=json.loads(line)
                except json.JSONDecodeError: continue
                if (event.get('stage'),event.get('status')) in (('coding','pr'),('merge','merged')):
                    pr=event.get('detail')
        status='unknown'
        if pr:
            try:
                if verify_merge(task['project'],task['issue'].rsplit('#',1)[0],pr): status='merged'
            except Exception:
                pass
        if status=='merged':
            if watch:
                try: watch.check_merged(task['id'])
                except Exception:
                    tasks.mark_merged_issue_uncertain(job['id'],job['worker'],'（恢复时无法核对 Issue）')
            current=tasks.task(task['id'])
            if current['revision']!=job['revision'] or current['state']!='running':
                tasks.mark_merged_issue_uncertain(job['id'],job['worker'],'（恢复时发现需求已变化）')
        msg=(merge_report(task['project'],task['issue'].rsplit('#',1)[0],pr,details)
             if status=='merged' else '执行进程已停止，结果需要核对；已保留工作区及执行记录。')
        key=hashlib.sha256(f"{job['id']}:recovery".encode()).hexdigest()[:40]
        tasks.finish_job(job['id'],job['worker'],status,pr=pr,
                         message=(task['bot'],task['tenant'],key,task['root'],{'text':msg}),
                         known_stopped=bool(job['pid'] and job['process_marker']))
        results.append((job['id'],status))
    return results
