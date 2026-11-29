"""Record merge intent and reconcile messages or Issue edits around the request."""
import sqlite3
import hashlib
import json
from pipeline.issue_watch import apply_snapshot,semantic_snapshot,mirrored_notes


def merge_if_current(db_path, job_id, merge, expected_repo=None, read_issue=None, identity=None):
    db=sqlite3.connect(db_path,timeout=10,isolation_level=None)
    db.row_factory=sqlite3.Row
    try:
        # Network reads can take longer than the message store's busy timeout.
        # Perform them outside the write lock; revalidate durable state under the lock.
        initial=db.execute('''SELECT jobs.task_id,tasks.issue FROM jobs JOIN tasks ON tasks.id=jobs.task_id
                              WHERE jobs.id=?''',(job_id,)).fetchone()
        if not initial: return False
        has_watch=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone()
        initial_watch=has_watch and db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND tracking=1',(initial['task_id'],)).fetchone()
        before=None
        if initial_watch:
            if read_issue is None or not identity: return False
            before=semantic_snapshot(read_issue(initial['issue']),identity,mirrored_notes(db,initial['task_id']))
        db.execute('BEGIN IMMEDIATE')
        row=db.execute('''SELECT jobs.task_id,jobs.revision AS job_revision,jobs.state AS job_state,
                tasks.revision AS task_revision,tasks.state AS task_state,tasks.bot,tasks.tenant,tasks.chat,tasks.thread,tasks.issue
                FROM jobs JOIN tasks ON tasks.id=jobs.task_id WHERE jobs.id=?''',(job_id,)).fetchone()
        if not row or row['job_state']!='running' or row['task_state']!='running' or row['job_revision']!=row['task_revision']:
            db.execute('ROLLBACK'); return False
        if expected_repo and row['issue'].rsplit('#',1)[0].casefold() != expected_repo.casefold():
            db.execute('ROLLBACK'); return False
        pending=db.execute('''SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1''',
                (row['bot'],row['tenant'],row['chat'],row['thread'])).fetchone()
        if pending:
            db.execute('ROLLBACK'); return False
        if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bot_connections'").fetchone():
            if db.execute('SELECT 1 FROM bot_connections WHERE bot=? AND online=0',(row['bot'],)).fetchone():
                db.execute('ROLLBACK'); return False
        watched=has_watch and db.execute('SELECT * FROM issue_watches WHERE task_id=?',(row['task_id'],)).fetchone()
        if watched:
            if watched['history_recovery']:
                db.execute('ROLLBACK'); return False
            if not watched['tracking']: watched=None
        if watched:
            if before is None or row['issue']!=initial['issue'] or row['task_id']!=initial['task_id']:
                db.execute('ROLLBACK'); return False
            changed=apply_snapshot(db,row['task_id'],before,identity=identity)
            if changed!='unchanged':
                db.execute('COMMIT'); return False
        db.execute('UPDATE jobs SET merge_in_progress=1 WHERE id=?',(job_id,))
        db.execute('COMMIT')
        result=bool(merge())
        if not result:
            return False  # A failed request can have an unknown remote outcome.
        if watched:
            db.execute('BEGIN IMMEDIATE')
            db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(row['task_id'],))
            db.execute('COMMIT')
        uncertain=False; after=None
        changed=False
        if watched:
            try:
                after=semantic_snapshot(read_issue(row['issue']),identity,mirrored_notes(db,row['task_id']))
                before_content=json.loads(before); after_content=json.loads(after)
                # A merged PR may itself close its Issue. Compare requirements separately.
                before_content.pop('state',None); after_content.pop('state',None)
                changed=before_content!=after_content
            except Exception:
                uncertain=True
        db.execute('BEGIN IMMEDIATE')
        current=db.execute('SELECT * FROM tasks WHERE id=?',(row['task_id'],)).fetchone()
        latest=db.execute('SELECT * FROM issue_watches WHERE task_id=?',(row['task_id'],)).fetchone() if watched else None
        if latest:
            latest_content=json.loads(latest['snapshot']); latest_content.pop('state',None)
            original=json.loads(before); original.pop('state',None)
            if latest_content!=original: changed=True
        pending=db.execute('''SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1''',
                (row['bot'],row['tenant'],row['chat'],row['thread'])).fetchone()
        offline=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bot_connections'").fetchone() and db.execute(
            'SELECT 1 FROM bot_connections WHERE bot=? AND online=0',(row['bot'],)).fetchone()
        uncertain=bool(uncertain or pending or offline or (latest and latest['history_recovery']) or
                       current['revision']!=row['job_revision'] or current['state']!='running')
        if latest and after is not None and not changed:
            db.execute('UPDATE issue_watches SET snapshot=?,version=version+1 WHERE task_id=?',(after,row['task_id']))
        if changed or uncertain:
            if current['state']!='unknown':
                db.execute("UPDATE tasks SET state='unknown',revision=revision+1 WHERE id=?",(row['task_id'],))
            message=('PR 已合并，但合并期间 Issue 内容发生变化；这些变化未确认纳入，需要核对后继续。' if changed
                     else 'PR 已合并，但合并后无法核对 Issue 变化或待处理消息；需要核对是否有未纳入的需求。')
            if current['root']:
                key=hashlib.sha256(f"merge-issue-reconcile:{job_id}".encode()).hexdigest()[:40]
                db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                           (row['bot'],row['tenant'],key,current['root'],json.dumps({'text':message},ensure_ascii=False)))
        db.execute('UPDATE jobs SET merge_in_progress=0 WHERE id=?',(job_id,))
        db.execute('COMMIT')
        return result
    finally:
        db.close()
