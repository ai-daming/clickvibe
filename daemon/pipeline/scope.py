"""Stable namespace for channel, application, tenant and GitHub repository."""
import hashlib
import json


def _digest(parts):
    value=json.dumps(parts,ensure_ascii=False,separators=(',',':'))
    return hashlib.sha256(value.encode('utf-8')).hexdigest()[:20]


def workspace_scope(task):
    repo=task['issue'].rsplit('#',1)[0].casefold()
    parts=[task['channel'],task['bot'],task['tenant'],repo]
    if task.get('run_generation',0): parts.extend([task['id'],task['run_generation']])
    return 'ipp-'+_digest(parts)


def session_scope(task):
    parts=[task['channel'],task['bot'],task['tenant'],task['issue'].casefold()]
    if task.get('run_generation',0): parts.extend([task['id'],task['run_generation']])
    return 'ipp-'+_digest(parts)


def execution_scope(task):
    result={'workspace':workspace_scope(task),'session':session_scope(task)}
    if task.get('run_generation',0): result['branch_suffix']=f"{task['id']}-{task['run_generation']}"
    return result
