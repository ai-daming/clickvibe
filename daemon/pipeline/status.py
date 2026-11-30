"""Read local operational state without exposing conversation contents."""
import sqlite3


def snapshot(path):
    db=sqlite3.connect(f'file:{path}?mode=ro',uri=True,timeout=5)
    db.row_factory=sqlite3.Row
    try:
        queries={
            'tasks':"SELECT id,channel,bot,tenant,chat,request_message,initiator,requester,project,issue,repository,root,thread,binding_state,state,revision,pr FROM tasks ORDER BY id",
            'jobs':"SELECT id,task_id,issue,revision,state,worker,pid,event_path,log_path FROM jobs ORDER BY id",
            'notes_reconcile':"SELECT task_id,message_id,sender,state FROM messages WHERE state!='sent' ORDER BY rowid",
            'spec_claims':"SELECT task_id,worker,revision,state,pid,event_path,log_path FROM spec_claims ORDER BY task_id",
            'events_reconcile':"SELECT app,tenant,event_id,state,error_type FROM events WHERE state='reconcile' ORDER BY rowid",
            'messages_reconcile':"SELECT app,tenant,id,root,state FROM outbox WHERE state='reconcile' ORDER BY rowid",
            'reactions_reconcile':"SELECT app,tenant,message_id,role,desired,applied,state FROM reactions WHERE state='uncertain' ORDER BY rowid",
        }
        for table in ('tasks','jobs'):
            columns={row['name'] for row in db.execute(f'PRAGMA table_info({table})')}
            if {'retry_after','retry_error'} <= columns:
                queries[table]=queries[table].replace(' FROM '+table,' ,retry_after,retry_error FROM '+table)
        if 'run_generation' in {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}:
            queries['tasks']=queries['tasks'].replace(' FROM tasks',' ,run_generation FROM tasks')
        if 'spec_order' in {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}:
            queries['tasks']=queries['tasks'].replace(' FROM tasks',' ,spec_order FROM tasks')
        for table,key in (('jobs','jobs'),('spec_claims','spec_claims')):
            columns={row['name'] for row in db.execute(f'PRAGMA table_info({table})')}
            if 'holds_slot' in columns:
                queries[key]=queries[key].replace(' FROM '+table,' ,holds_slot FROM '+table)
        if 'merge_in_progress' in {row['name'] for row in db.execute('PRAGMA table_info(jobs)')}:
            queries['jobs']=queries['jobs'].replace(' FROM jobs',' ,merge_in_progress FROM jobs')
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='intakes'").fetchone():
            queries['intakes']="SELECT id,bot,tenant,chat,requester,project,issue,repository,root,thread,binding_state,state,history_recovery,last_input FROM intakes ORDER BY id"
            queries['attachments_reconcile']="SELECT intake_id,message_id,name,upload_state FROM intake_attachments WHERE upload_state='unknown' ORDER BY rowid"
            queries['intake_notes_reconcile']="SELECT intake_id,message_id,sender,publication_state FROM intake_messages WHERE publication_state='unknown' ORDER BY rowid"
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='manual_postmerge_resumes'").fetchone():
                queries['manual_postmerge_resumes']="SELECT intake_id,task_id,message_id,sender,state,next_attempt,error FROM manual_postmerge_resumes WHERE state!='done' ORDER BY rowid"
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='discoveries'").fetchone():
            queries['discoveries']="SELECT issue,project,repo,bot,tenant,chat,created_at,state,task_id,root,error FROM discoveries ORDER BY created_at,issue"
            cursor_columns={row['name'] for row in db.execute('PRAGMA table_info(discovery_cursors)')}
            enabled=',enabled' if 'enabled' in cursor_columns else ''
            queries['discovery_cursors']=f"SELECT repo,started,cursor{enabled} FROM discovery_cursors ORDER BY repo"
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone():
            columns={row['name'] for row in db.execute('PRAGMA table_info(issue_watches)')}
            if {'history_recovery','history_error','history_retry_after'} <= columns:
                queries['task_history_reconcile']="SELECT task_id,history_recovery,history_error,history_retry_after FROM issue_watches WHERE history_recovery=1 ORDER BY task_id"
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='task_run_history'").fetchone():
            queries['task_run_history']="SELECT task_id,generation,merged_pr FROM task_run_history ORDER BY task_id,generation"
        return {key:[dict(row) for row in db.execute(sql)] for key,sql in queries.items()}
    finally:
        db.close()
