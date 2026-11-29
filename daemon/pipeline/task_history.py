"""Recover missed messages for bound Feishu Issue conversations."""
import hashlib
import json
import time


class TaskHistory:
    def __init__(self,store,read):
        self.store,self.read=store,read
        self.connect=store.connection if hasattr(store,'connection') else store.connect
        with self.connect() as db:
            db.execute('CREATE TABLE IF NOT EXISTS bot_connections (bot TEXT PRIMARY KEY, online INTEGER NOT NULL)')

    def prepare(self,bot=None,hold=False):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            if bot is not None and hold:
                db.execute('INSERT INTO bot_connections(bot,online) VALUES(?,0) ON CONFLICT(bot) DO UPDATE SET online=0',(bot,))
            elif bot is None and hold:
                db.execute('UPDATE bot_connections SET online=0')
            self._adopt(db,bot)
            db.execute("""UPDATE issue_watches SET history_recovery=1,history_hold=?,history_generation=history_generation+1,history_retry_after=0,history_error=NULL
                WHERE task_id IN (SELECT id FROM tasks WHERE thread IS NOT NULL AND state!='closed'
                AND (? IS NULL OR bot=?))""",(int(hold),bot,bot))
            db.execute('COMMIT')

    def connected(self,bot):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            db.execute('INSERT INTO bot_connections(bot,online) VALUES(?,1) ON CONFLICT(bot) DO UPDATE SET online=1',(bot,))
            self._adopt(db,bot)
            db.execute("""UPDATE issue_watches SET history_recovery=1,history_hold=0,history_generation=history_generation+1,history_retry_after=0,history_error=NULL
                WHERE task_id IN (SELECT id FROM tasks WHERE bot=? AND thread IS NOT NULL AND state!='closed')""",(bot,))
            db.execute('COMMIT')

    @staticmethod
    def _adopt(db,bot):
        db.execute("""INSERT OR IGNORE INTO issue_watches(task_id,snapshot,tracking)
            SELECT id,'{}',0 FROM tasks WHERE channel='feishu' AND thread IS NOT NULL
              AND state!='closed' AND (? IS NULL OR bot=?)""",(bot,bot))

    def pending(self):
        with self.connect() as db:
            return [r['task_id'] for r in db.execute('''SELECT task_id FROM issue_watches WHERE history_recovery=1 AND history_hold=0
                AND history_retry_after<=? ORDER BY task_id''',(time.time(),))]

    def recover_one(self,task_id):
        task=self.store.task(task_id)
        with self.connect() as db:
            initial=db.execute('SELECT history_generation,history_recovery,history_hold FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
        if not initial or not initial['history_recovery'] or initial['history_hold']: return False
        try:
            messages=self.read(task)
        except Exception as exc:
            with self.connect() as db:
                changed=db.execute('''UPDATE issue_watches SET history_error=?,history_retry_after=?
                    WHERE task_id=? AND history_recovery=1 AND history_generation=?''',
                    (type(exc).__name__,time.time()+60,task_id,initial['history_generation'])).rowcount
                if changed and task['root']:
                    key=hashlib.sha256(f'task-history:{task_id}:{task["revision"]}'.encode()).hexdigest()[:40]
                    payload=json.dumps({'text':'话题历史暂时无法恢复，已暂停后续处理；请检查飞书权限或连接。'},ensure_ascii=False)
                    db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                               (task['bot'],task['tenant'],key,task['root'],payload))
            raise
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute('SELECT history_recovery,history_hold,history_generation FROM issue_watches WHERE task_id=?',(task_id,)).fetchone()
            if not row or not row['history_recovery']:
                db.execute('COMMIT'); return True
            if row['history_hold'] or row['history_generation']!=initial['history_generation']:
                db.execute('ROLLBACK'); return False
            busy=db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state='processing'
                AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                (task['bot'],task['tenant'],task['chat'],task['thread'])).fetchone()
            if busy:
                db.execute('ROLLBACK'); return False
            minimum=db.execute('SELECT coalesce(min(rowid),0) AS n FROM events').fetchone()['n']
            base=min(0,minimum)-len(messages)-1
            for index,message in enumerate(messages):
                event_id='history:'+hashlib.sha256((task['bot']+':'+task['tenant']+':'+message['message_id']).encode()).hexdigest()
                db.execute('INSERT OR IGNORE INTO events(rowid,app,tenant,event_id,payload) VALUES(?,?,?,?,?)',
                           (base+index,task['bot'],task['tenant'],event_id,json.dumps(message,ensure_ascii=False)))
            db.execute('UPDATE issue_watches SET history_recovery=0,history_retry_after=0,history_error=NULL WHERE task_id=?',(task_id,))
            db.execute('COMMIT'); return True
