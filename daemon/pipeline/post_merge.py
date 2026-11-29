"""Explicitly resume a changed Issue after its previous PR was merged."""
from pipeline.issue_watch import semantic_snapshot,mirrored_notes


def resume_merged(store,github,projects,task_id,message_id,sender):
    if store.resumed_message(task_id,message_id): return 'resumed'
    task=store.task(task_id)
    if not task or task['state']!='unknown' or not task['pr']: return None
    with store.connection() as db:
        watch=db.execute('SELECT * FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
        uncertain=db.execute("SELECT * FROM jobs WHERE task_id=? AND state='reconcile' AND merge_in_progress=1 ORDER BY id DESC LIMIT 1",(task_id,)).fetchone()
    if watch and not watch['merged'] and not uncertain: return None
    if not watch: return None
    repo=task['issue'].rsplit('#',1)[0]
    if not github.is_merged(task['project'],repo,task['pr']): return 'unverified'
    snapshot=github.issue_snapshot(task['project'],task['issue'])
    if snapshot['state'].lower()!='open': return 'closed'
    with store.connection() as db:
        db.execute('BEGIN IMMEDIATE')
        encoded=semantic_snapshot(snapshot,projects[task['project']]['identity'],mirrored_notes(db,task_id))
        current=db.execute('SELECT * FROM tasks WHERE id=?',(task_id,)).fetchone()
        old=db.execute('SELECT * FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
        if not current or current['state']!='unknown' or current['pr']!=task['pr'] or not old:
            db.execute('ROLLBACK'); return 'changed'
        if old['history_recovery']:
            db.execute('ROLLBACK'); return 'history'
        if db.execute("SELECT 1 FROM jobs WHERE task_id=? AND (state='running' OR (state='reconcile' AND (holds_slot=1 OR merge_in_progress=0)))",(task_id,)).fetchone():
            db.execute('ROLLBACK'); return 'running'
        if db.execute('SELECT 1 FROM spec_claims WHERE task_id=?',(task_id,)).fetchone():
            db.execute('ROLLBACK'); return 'running'
        db.execute('INSERT INTO task_run_history(task_id,generation,merged_pr) VALUES(?,?,?)',
                   (task_id,current['run_generation'],current['pr']))
        db.execute("UPDATE jobs SET state='finished',merge_in_progress=0 WHERE task_id=? AND state='reconcile' AND merge_in_progress=1 AND holds_slot=0",(task_id,))
        db.execute('UPDATE issue_watches SET merged=0,tracking=1,snapshot=?,version=version+1 WHERE task_id=?',(encoded,task_id))
        db.execute("""UPDATE tasks SET state='spec',revision=revision+1,run_generation=run_generation+1,
            pr=NULL,contract=NULL,retry_after=0,retry_error=NULL WHERE id=?""",(task_id,))
        db.execute('INSERT INTO resume_requests(task_id,message_id,sender) VALUES(?,?,?)',(task_id,message_id,sender))
        db.execute('COMMIT')
    return 'resumed'
