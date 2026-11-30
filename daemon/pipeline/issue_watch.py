"""Track GitHub requirement changes for automatically admitted tasks."""
import hashlib
import json

from pipeline.issue_dependencies import refresh_gate


def mirrored_notes(db,task_id):
    return {f"渠道回复（{row['sender']}）：\n\n{row['text']}" for row in
            db.execute('SELECT sender,text FROM messages WHERE task_id=?',(task_id,))}


def semantic_snapshot(snapshot, identity, mirrored=()):
    comments=[]
    for comment in snapshot.get('comments',[]):
        body=comment.get('body') or ''
        author=comment.get('author') or ''
        if author.casefold()==identity.casefold() and (body.startswith('🤖 流水线自动生成 · 阶段：') or body in mirrored):
            continue
        comments.append({'id':comment['id'],'author':author,'body':body})
    return json.dumps({'state':snapshot['state'].lower(),'title':snapshot.get('title') or '',
                       'body':snapshot.get('body') or '', 'comments':comments},ensure_ascii=False,sort_keys=True)


def apply_snapshot(db, task_id, encoded, expected_version=None, identity=None):
    watch=db.execute('SELECT * FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
    if not watch: return 'untracked'
    if expected_version is not None and watch['version']!=expected_version: return 'retry'
    task=db.execute('SELECT * FROM tasks WHERE id=?',(task_id,)).fetchone()
    if not task: return 'untracked'
    # #199：快照/版本变更的同一事务内按最新正文刷新依赖 gate
    # （增删改声明都会正确地建/重置/清門；旧库无 gate 行为不变）。
    refresh_gate(db, task_id, json.loads(encoded).get('body') or '')
    old_snapshot=watch['snapshot']
    if identity:
        notes=mirrored_notes(db,task_id)
        encoded=semantic_snapshot(json.loads(encoded),identity,notes)
        old_snapshot=semantic_snapshot(json.loads(old_snapshot),identity,notes)
    current_state=json.loads(encoded)['state']
    same=old_snapshot==encoded
    if same and not (current_state=='closed' and not watch['merged'] and task['state'] not in ('closed','merged')):
        if old_snapshot!=watch['snapshot']:
            db.execute('UPDATE issue_watches SET snapshot=? WHERE task_id=?',(old_snapshot,task_id))
        return 'unchanged'
    if watch['merged']:
        before=json.loads(old_snapshot); after=json.loads(encoded)
        before.pop('state',None); after.pop('state',None)
        db.execute('UPDATE issue_watches SET snapshot=?,version=version+1 WHERE task_id=?',(encoded,task_id))
        if before==after: return 'unchanged'
        if task['state']=='unknown': return 'changed'
        db.execute("UPDATE tasks SET revision=revision+1,state='unknown' WHERE id=?",(task_id,))
        if task['root'] and db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='outbox'").fetchone():
            ident=hashlib.sha256(f"issue-change-after-merge:{task_id}:{watch['version']+1}".encode()).hexdigest()[:40]
            text='PR 已合并，合并期间或之后 Issue 内容发生变化；这些变化未确认纳入，需要核对后继续。'
            db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (task['bot'],task['tenant'],ident,task['root'],json.dumps({'text':text},ensure_ascii=False)))
        return 'changed'
    db.execute('UPDATE issue_watches SET snapshot=?,version=version+1 WHERE task_id=?',(encoded,task_id))
    if task['state'] in ('closed','merged'):
        return 'unchanged'
    target='unknown' if task['state']=='unknown' else ('closed' if current_state=='closed' else 'spec')
    db.execute('UPDATE tasks SET revision=revision+1,state=?,retry_after=0,retry_error=NULL WHERE id=?',(target,task_id))
    db.execute("UPDATE jobs SET state='superseded' WHERE task_id=? AND state='queued'",(task_id,))
    if task['root'] and db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='outbox'").fetchone():
        text=('GitHub Issue 已关闭，原任务仍待核对；核对后不会自动处理已关闭的 Issue。' if target=='unknown' and current_state=='closed'
              else 'GitHub Issue 已关闭，已停止后续处理；运行中任务和合并结果需要核对。' if target=='closed'
              else 'GitHub Issue 有新内容，原任务仍待核对；核对后再继续。' if target=='unknown'
              else 'GitHub Issue 内容或评论发生变化，已撤销旧的排队结果并重新进行需求分析。')
        ident=hashlib.sha256(f"issue-change:{task_id}:{watch['version']+1}".encode()).hexdigest()[:40]
        db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                   (task['bot'],task['tenant'],ident,task['root'],json.dumps({'text':text},ensure_ascii=False)))
    return 'closed' if target=='closed' else 'changed'


def initialize_in_txn(db, task_id, snapshot, identity):
    """DB-level watch initialization + #199 gate refresh inside the CALLER's
    transaction, so admission and the watch row commit atomically (batch
    admission reuses this; an existing active watch is never re-initialized)."""
    encoded=semantic_snapshot(snapshot,identity,mirrored_notes(db,task_id))
    db.execute('''INSERT INTO issue_watches(task_id,snapshot,tracking) VALUES(?,?,1)
        ON CONFLICT(task_id) DO UPDATE SET snapshot=excluded.snapshot,tracking=1
        WHERE issue_watches.tracking=0''',(task_id,encoded))
    refresh_gate(db, task_id, snapshot.get('body') or '')


class IssueWatch:
    def __init__(self,store,github,projects):
        self.store,self.github,self.projects=store,github,projects
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS issue_watches (
                task_id INTEGER PRIMARY KEY, snapshot TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1,
                merged INTEGER NOT NULL DEFAULT 0)''')
            if 'merged' not in {row['name'] for row in db.execute('PRAGMA table_info(issue_watches)')}:
                db.execute('ALTER TABLE issue_watches ADD COLUMN merged INTEGER NOT NULL DEFAULT 0')
            columns={row['name'] for row in db.execute('PRAGMA table_info(issue_watches)')}
            if 'history_recovery' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN history_recovery INTEGER NOT NULL DEFAULT 0')
            if 'history_retry_after' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN history_retry_after REAL NOT NULL DEFAULT 0')
            if 'history_error' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN history_error TEXT')
            if 'history_hold' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN history_hold INTEGER NOT NULL DEFAULT 0')
            if 'history_generation' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN history_generation INTEGER NOT NULL DEFAULT 0')
            if 'tracking' not in columns:
                db.execute('ALTER TABLE issue_watches ADD COLUMN tracking INTEGER NOT NULL DEFAULT 1')

    def initialize(self,task_id,snapshot):
        task=self.store.task(task_id)
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            initialize_in_txn(db, task_id, snapshot,
                              self.projects[task['project']]['identity'])
            db.execute('COMMIT')

    def spec_context(self,task_id):
        """Return the last checked Issue content, without automation traces."""
        with self.store.connection() as db:
            row=db.execute('SELECT snapshot FROM issue_watches WHERE task_id=? AND tracking=1',(task_id,)).fetchone()
        if not row: return ''
        snapshot=json.loads(row['snapshot'])
        lines=['GitHub Issue 当前内容：',f"标题：{snapshot.get('title','')}",
               f"状态：{snapshot.get('state','')}",f"正文：\n{snapshot.get('body','')}"]
        for comment in snapshot.get('comments',[]):
            lines.append(f"评论（{comment['author']}，ID {comment['id']}）：\n{comment['body']}")
        return '\n\n'.join(lines)+'\n'

    def check(self,task_id):
        for _ in range(3):
            with self.store.connection() as db:
                row=db.execute('SELECT * FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
            if not row or not row['tracking']: return 'untracked'
            task=self.store.task(task_id)
            snapshot=self.github.issue_snapshot(task['project'],task['issue'])
            if snapshot['state'].lower()=='closed' and task['state'] in ('waiting','spec') and task['pr']:
                if self.github.is_merged(task['project'],task['issue'].rsplit('#',1)[0],task['pr']):
                    return self.check_merged(task_id,snapshot=snapshot)
            encoded=semantic_snapshot(snapshot,self.projects[task['project']]['identity'])
            with self.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                result=apply_snapshot(db,task_id,encoded,row['version'],self.projects[task['project']]['identity'])
                db.execute('COMMIT')
            if result!='retry': return result
        raise RuntimeError('issue changed during repeated checks')

    def check_merged(self,task_id,snapshot=None):
        task=self.store.task(task_id)
        with self.store.connection() as db:
            row=db.execute('SELECT version,tracking FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
        if not row or not row['tracking']: return 'untracked'
        if snapshot is None: snapshot=self.github.issue_snapshot(task['project'],task['issue'])
        encoded=semantic_snapshot(snapshot,self.projects[task['project']]['identity'])
        with self.store.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            current=db.execute('SELECT version FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
            if not current or current['version']!=row['version']:
                db.execute('ROLLBACK'); raise RuntimeError('issue changed while confirming merge')
            db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(task_id,))
            result=apply_snapshot(db,task_id,encoded,row['version'],self.projects[task['project']]['identity'])
            db.execute('COMMIT')
            return result

    def active(self):
        with self.store.connection() as db:
            gate_exists=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='dependency_gates'").fetchone()
            gated=(' OR EXISTS (SELECT 1 FROM dependency_gates g WHERE g.task_id=t.id AND g.woken=0)'
                   if gate_exists else '')
            return [row['task_id'] for row in db.execute(f'''SELECT w.task_id FROM issue_watches w
                JOIN tasks t ON t.id=w.task_id WHERE w.tracking=1 AND t.state!='closed' AND (t.thread IS NOT NULL{gated})
                AND (t.state!='merged' OR coalesce(json_extract(w.snapshot,'$.state'),'open')!='closed')''')]
