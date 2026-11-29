"""Report PRs merged outside the service while a project uses manual policy."""
import hashlib
from pipeline.reporting import merge_report


def check_waiting(tasks, outbox, is_merged, details=None, watch=None):
    count=0
    for task in tasks.waiting_tasks():
        if not tasks.conversation_ready(task['id']): continue
        repo=task['issue'].rsplit('#',1)[0]
        try:
            merged=is_merged(task['project'],repo,task['pr'])
        except Exception:
            continue
        if merged:
            if watch:
                try:
                    result=watch.check_merged(task['id'])
                    if result not in ('unchanged','untracked') and task['state']=='waiting': continue
                except Exception:
                    continue
            key=hashlib.sha256(f"external-merge:{task['id']}:{task['pr']}".encode()).hexdigest()[:40]
            if task['state']!='waiting':
                tasks.mark_external_merged_with_changes(task['id'],task['pr'],key)
                continue
            message=merge_report(task['project'],repo,task['pr'],details)
            count+=int(tasks.mark_external_merged(task['id'],task['pr'],key,message))
    return count
