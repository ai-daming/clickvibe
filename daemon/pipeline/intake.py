"""Durable pre-Issue conversations, isolated from active pipeline tasks."""
from contextlib import contextmanager
import sqlite3
import time
import hashlib
import json

INTAKE_COMPLETE_REPLY='收到，你已说明完毕，我会整理材料并继续处理。'


class IntakeStore:
    def __init__(self,path):
        self.path=str(path)
        with self.connect() as db:
            db.executescript('''
                PRAGMA journal_mode=WAL;
                CREATE TABLE IF NOT EXISTS intakes (
                  id INTEGER PRIMARY KEY, channel TEXT NOT NULL, bot TEXT NOT NULL, tenant TEXT NOT NULL,
                  chat TEXT NOT NULL, request_message TEXT NOT NULL, requester TEXT NOT NULL,
                  project TEXT NOT NULL, request_text TEXT NOT NULL, issue TEXT, repository TEXT,
                  root TEXT, thread TEXT, task_id INTEGER, binding_state TEXT NOT NULL DEFAULT 'unbound', state TEXT NOT NULL DEFAULT 'collecting',
                  last_input REAL NOT NULL, reminded INTEGER NOT NULL DEFAULT 0, history_recovery INTEGER NOT NULL DEFAULT 0,
                  initial_pending INTEGER NOT NULL DEFAULT 0,
                  UNIQUE(channel,bot,tenant,request_message));
                CREATE TABLE IF NOT EXISTS intake_messages (
                  intake_id INTEGER NOT NULL, message_id TEXT NOT NULL, sender TEXT NOT NULL,
                  text TEXT NOT NULL, intent TEXT NOT NULL, received_at REAL NOT NULL,
                  publication_state TEXT NOT NULL DEFAULT 'pending', included_initial INTEGER NOT NULL DEFAULT 0,
                  PRIMARY KEY(intake_id,message_id));
                CREATE TABLE IF NOT EXISTS intake_attachments (
                  intake_id INTEGER NOT NULL, message_id TEXT NOT NULL, sender TEXT NOT NULL,
                  name TEXT NOT NULL, path TEXT NOT NULL, upload_state TEXT NOT NULL DEFAULT 'pending',
                  asset_url TEXT, PRIMARY KEY(intake_id,message_id));
                CREATE TABLE IF NOT EXISTS manual_postmerge_resumes (
                  intake_id INTEGER NOT NULL,task_id INTEGER NOT NULL,message_id TEXT NOT NULL,sender TEXT NOT NULL,
                  state TEXT NOT NULL DEFAULT 'pending',next_attempt REAL NOT NULL DEFAULT 0,error TEXT,
                  PRIMARY KEY(intake_id,message_id));
            ''')
            intake_columns={row['name'] for row in db.execute('PRAGMA table_info(intakes)')}
            if 'binding_state' not in intake_columns:
                db.execute("ALTER TABLE intakes ADD COLUMN binding_state TEXT NOT NULL DEFAULT 'unbound'")
            if 'history_recovery' not in intake_columns:
                db.execute('ALTER TABLE intakes ADD COLUMN history_recovery INTEGER NOT NULL DEFAULT 0')
            if 'task_id' not in intake_columns:
                db.execute('ALTER TABLE intakes ADD COLUMN task_id INTEGER')
            if 'initial_reply' not in intake_columns:
                db.execute("ALTER TABLE intakes ADD COLUMN initial_reply TEXT NOT NULL DEFAULT ''")
            if 'initial_pending' not in intake_columns:
                db.execute("ALTER TABLE intakes ADD COLUMN initial_pending INTEGER NOT NULL DEFAULT 0")
            message_columns={row['name'] for row in db.execute('PRAGMA table_info(intake_messages)')}
            if 'assistant_reply' not in message_columns: db.execute("ALTER TABLE intake_messages ADD COLUMN assistant_reply TEXT NOT NULL DEFAULT ''")
            if 'publication_state' not in message_columns: db.execute("ALTER TABLE intake_messages ADD COLUMN publication_state TEXT NOT NULL DEFAULT 'pending'")
            if 'included_initial' not in message_columns: db.execute('ALTER TABLE intake_messages ADD COLUMN included_initial INTEGER NOT NULL DEFAULT 0')
            columns={row['name'] for row in db.execute('PRAGMA table_info(intake_attachments)')}
            if 'upload_state' not in columns: db.execute("ALTER TABLE intake_attachments ADD COLUMN upload_state TEXT NOT NULL DEFAULT 'pending'")
            if 'asset_url' not in columns: db.execute('ALTER TABLE intake_attachments ADD COLUMN asset_url TEXT')

    @contextmanager
    def connect(self):
        db=sqlite3.connect(self.path,timeout=10,isolation_level=None)
        db.row_factory=sqlite3.Row
        db.execute('PRAGMA busy_timeout=10000')
        try: yield db
        finally: db.close()

    def begin(self,request,now=None):
        now=time.time() if now is None else now
        values=[request[k] for k in ('channel','bot','tenant','chat','message','sender','project','text')]
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            cur=db.execute('''INSERT OR IGNORE INTO intakes(channel,bot,tenant,chat,request_message,requester,project,request_text,issue,repository,last_input)
                              VALUES(?,?,?,?,?,?,?,?,?,?,?)''',values+[request.get('issue'),request.get('repository'),now])
            row=db.execute('SELECT * FROM intakes WHERE channel=? AND bot=? AND tenant=? AND request_message=?',
                           (values[0],values[1],values[2],values[4])).fetchone()
            db.execute('COMMIT')
            return dict(row),bool(cur.rowcount)

    def get(self,ident):
        with self.connect() as db:
            row=db.execute('SELECT * FROM intakes WHERE id=?',(ident,)).fetchone()
            return dict(row) if row else None

    def by_thread(self,channel,bot,tenant,chat,thread):
        with self.connect() as db:
            row=db.execute('SELECT * FROM intakes WHERE channel=? AND bot=? AND tenant=? AND chat=? AND thread=?',
                           (channel,bot,tenant,chat,thread)).fetchone()
            return dict(row) if row else None

    def adopt_task(self,task):
        request={'channel':task['channel'],'bot':task['bot'],'tenant':task['tenant'],'chat':task['chat'],
                 'message':task['request_message'],'sender':task['requester'] or (task['initiator'] if task['initiator']!='github' else ''),
                 'project':task['project'],'text':task['request_text'],'issue':task['issue']}
        item,created=self.begin(request)
        if created:
            with self.connect() as db:
                db.execute("UPDATE intakes SET root=?,thread=?,binding_state='bound',state='promoted' WHERE id=?",
                           (task['root'],task['thread'],item['id']))
        return self.get(item['id'])

    def bind(self,ident,root,thread,*,initial_reply=None,initial_pending=False):
        with self.connect() as db:
            db.execute("""UPDATE intakes SET root=?,thread=?,binding_state='bound',
                          initial_reply=coalesce(?,initial_reply),initial_pending=? WHERE id=?""",
                       (root,thread,initial_reply,initial_pending,ident))

    def claim_binding(self,ident):
        with self.connect() as db:
            return db.execute("UPDATE intakes SET binding_state='binding' WHERE id=? AND binding_state='unbound'",(ident,)).rowcount==1

    def recover_bindings(self):
        with self.connect() as db:
            db.execute("UPDATE intakes SET binding_state='unknown' WHERE binding_state='binding' AND thread IS NULL")

    def save_attachment(self,ident,message,sender,name,path):
        with self.connect() as db:
            db.execute('INSERT OR IGNORE INTO intake_attachments(intake_id,message_id,sender,name,path) VALUES(?,?,?,?,?)',(ident,message,sender,name,str(path)))

    def attachments(self,ident):
        with self.connect() as db:
            return [dict(row) for row in db.execute('SELECT * FROM intake_attachments WHERE intake_id=? ORDER BY rowid',(ident,))]

    def claim_upload(self,ident,message):
        with self.connect() as db:
            return db.execute("UPDATE intake_attachments SET upload_state='uploading' WHERE intake_id=? AND message_id=? AND upload_state='pending'",(ident,message)).rowcount==1

    def finish_upload(self,ident,message,url):
        with self.connect() as db:
            return db.execute("UPDATE intake_attachments SET upload_state='uploaded',asset_url=? WHERE intake_id=? AND message_id=? AND upload_state='uploading'",(url,ident,message)).rowcount==1

    def unknown_upload(self,ident,message):
        with self.connect() as db:
            db.execute("UPDATE intake_attachments SET upload_state='unknown' WHERE intake_id=? AND message_id=? AND upload_state='uploading'",(ident,message))

    def require_manual_upload(self,ident,message):
        with self.connect() as db:
            db.execute("UPDATE intake_attachments SET upload_state='manual_required' WHERE intake_id=? AND message_id=? AND upload_state IN ('pending','uploading')",(ident,message))

    def mark_manual_uploaded(self,ident,message,url):
        with self.connect() as db:
            return db.execute("UPDATE intake_attachments SET upload_state='uploaded',asset_url=? WHERE intake_id=? AND message_id=? AND upload_state='manual_required'",(url,ident,message)).rowcount==1

    def complete_manual_upload(self,ident):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM intakes WHERE id=? AND state='manual_upload'",(ident,)).fetchone()
            pending=db.execute("SELECT 1 FROM intake_attachments WHERE intake_id=? AND upload_state!='uploaded' LIMIT 1",(ident,)).fetchone()
            notes=db.execute("SELECT 1 FROM intake_messages WHERE intake_id=? AND publication_state!='sent' LIMIT 1",(ident,)).fetchone()
            if not row or pending or notes: db.execute('COMMIT'); return False
            updated=db.execute("UPDATE tasks SET root=?,thread=?,binding_state='bound' WHERE id=? AND issue=? AND (thread IS NULL OR thread=?)",
                               (row['root'],row['thread'],row['task_id'],row['issue'],row['thread'])).rowcount
            if not updated: db.execute('ROLLBACK'); raise ValueError('issue task cannot be safely bound')
            for attachment in db.execute("SELECT * FROM intake_attachments WHERE intake_id=? AND upload_state='uploaded'",(ident,)).fetchall():
                text=f"附件：[{attachment['name']}]({attachment['asset_url']})"
                db.execute("UPDATE messages SET text=?,state='sent' WHERE task_id=? AND message_id=? AND state!='sent'",
                           (text,row['task_id'],attachment['message_id']))
            db.execute("UPDATE intakes SET state='promoted' WHERE id=?",(ident,))
            task=db.execute('SELECT * FROM tasks WHERE id=?',(row['task_id'],)).fetchone()
            has_watch=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone()
            merged=has_watch and db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND merged=1',(row['task_id'],)).fetchone()
            uncertain=db.execute("SELECT 1 FROM jobs WHERE task_id=? AND state='reconcile' AND merge_in_progress=1",(row['task_id'],)).fetchone()
            if task and task['state']=='unknown' and task['pr'] and (merged or uncertain):
                confirmation=db.execute('SELECT message_id,sender FROM intake_messages WHERE intake_id=? ORDER BY rowid DESC LIMIT 1',(ident,)).fetchone()
                if confirmation:
                    db.execute('INSERT OR IGNORE INTO manual_postmerge_resumes(intake_id,task_id,message_id,sender) VALUES(?,?,?,?)',
                               (ident,row['task_id'],confirmation['message_id'],confirmation['sender']))
            attachments=[r['message_id'] for r in db.execute('SELECT message_id FROM intake_attachments WHERE intake_id=? ORDER BY message_id',(ident,))]
            key=hashlib.sha256(f"intake-manual-complete:{ident}:{','.join(attachments)}".encode()).hexdigest()[:40]
            payload=json.dumps({'text':'已核对附件原文件。','mention':row['requester'] or None},ensure_ascii=False,sort_keys=True)
            db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (row['bot'],row['tenant'],key,row['root'],payload))
            db.execute('COMMIT'); return True

    def wait_for_manual_upload(self,ident,task_id,issue,filenames):
        repo,number=issue.rsplit('#',1)
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM intakes WHERE id=? AND state IN ('promoting','promoted')",(ident,)).fetchone()
            if not row: db.execute('ROLLBACK'); raise ValueError('intake promotion is not active')
            db.execute("UPDATE intakes SET state='manual_upload',issue=?,task_id=? WHERE id=?",(issue,task_id,ident))
            ids=[r['message_id'] for r in db.execute("SELECT message_id FROM intake_attachments WHERE intake_id=? AND upload_state='manual_required' ORDER BY message_id",(ident,))]
            key=hashlib.sha256(f"intake-manual-upload:{ident}:{','.join(ids)}:{','.join(filenames)}".encode()).hexdigest()[:40]
            text=(f'Issue 已创建：https://github.com/{repo}/issues/{number}。'
                  f'请将原文件上传到该 Issue：{ "、".join(filenames) }。上传完成后在这里告诉我；确认前不会开始 Spec 或开发。')
            payload=json.dumps({'text':text,'mention':row['requester']},ensure_ascii=False,sort_keys=True)
            db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (row['bot'],row['tenant'],key,row['root'],payload))
            db.execute('COMMIT')

    def recover_uploads(self):
        with self.connect() as db:
            db.execute("UPDATE intake_attachments SET upload_state='unknown' WHERE upload_state='uploading'")

    def prepare_history_recovery(self):
        with self.connect() as db:
            db.execute("UPDATE intakes SET history_recovery=1 WHERE state IN ('collecting','ready','select_repository','promotion_unknown','manual_upload') AND thread IS NOT NULL")

    def recovery_pending(self):
        with self.connect() as db:
            return [dict(row) for row in db.execute('SELECT * FROM intakes WHERE history_recovery=1')]

    def import_history(self,ident,payloads):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute('SELECT * FROM intakes WHERE id=? AND history_recovery=1',(ident,)).fetchone()
            if not row: db.execute('COMMIT'); return True
            busy=db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state='processing'
                AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                (row['bot'],row['tenant'],row['chat'],row['thread'])).fetchone()
            if busy: db.execute('ROLLBACK'); return False
            minimum=db.execute('SELECT coalesce(min(rowid),0) AS n FROM events').fetchone()['n']
            base=min(0,minimum)-len(payloads)-1
            for offset,payload in enumerate(payloads):
                event_id='history:'+hashlib.sha256((row['bot']+':'+row['tenant']+':'+payload['message_id']).encode()).hexdigest()
                db.execute('INSERT OR IGNORE INTO events(rowid,app,tenant,event_id,payload) VALUES(?,?,?,?,?)',
                           (base+offset,row['bot'],row['tenant'],event_id,json.dumps(payload,ensure_ascii=False)))
            db.execute('UPDATE intakes SET history_recovery=0 WHERE id=?',(ident,))
            db.execute('COMMIT'); return True

    def finish(self,ident,task_id,issue):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM intakes WHERE id=? AND state='promoting'",(ident,)).fetchone()
            if not row: db.execute('ROLLBACK'); raise ValueError('intake promotion is not active')
            updated=db.execute("UPDATE tasks SET root=?,thread=?,binding_state='bound' WHERE id=? AND issue=? AND (thread IS NULL OR thread=?)",
                               (row['root'],row['thread'],task_id,issue,row['thread'])).rowcount
            if not updated: db.execute('ROLLBACK'); raise ValueError('issue task cannot be safely bound')
            db.execute("UPDATE intakes SET state='promoted',issue=?,task_id=? WHERE id=?",(issue,task_id,ident))
            repo,number=issue.rsplit('#',1)
            key=hashlib.sha256(f'intake-issue:{ident}'.encode()).hexdigest()[:40]
            payload=json.dumps({'text':f'已关联 Issue：https://github.com/{repo}/issues/{number}，开始需求分析。',
                                'mention':row['requester']},ensure_ascii=False,sort_keys=True)
            db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (row['bot'],row['tenant'],key,row['root'],payload))
            db.execute('COMMIT')

    def await_repository(self,ident):
        with self.connect() as db:
            db.execute("UPDATE intakes SET state='select_repository' WHERE id=? AND state='promoting'",(ident,))

    def set_promoting_repository(self,ident,repository):
        with self.connect() as db:
            return db.execute("UPDATE intakes SET repository=? WHERE id=? AND state='promoting'",(repository,ident)).rowcount==1

    def select_repository(self,ident,repository):
        with self.connect() as db:
            return db.execute("UPDATE intakes SET repository=?,state='ready' WHERE id=? AND state='select_repository'",(repository,ident)).rowcount==1

    def claim_promotion(self,ident):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM intakes WHERE id=? AND state='ready' AND history_recovery=0",(ident,)).fetchone()
            has_events=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='events'").fetchone()
            if row and has_events:
                pending=db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                    AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                    (row['bot'],row['tenant'],row['chat'],row['thread'])).fetchone()
                if pending: db.execute('COMMIT'); return False
            changed=db.execute("UPDATE intakes SET state='promoting' WHERE id=? AND state='ready'",(ident,)).rowcount if row else 0
            db.execute('COMMIT'); return changed==1

    def ready_intakes(self):
        with self.connect() as db:
            return [dict(row) for row in db.execute("SELECT * FROM intakes WHERE state='ready' AND history_recovery=0 ORDER BY id")]

    def yield_if_pending(self,ident):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM intakes WHERE id=? AND state='promoting'",(ident,)).fetchone()
            if not row: db.execute('ROLLBACK'); raise ValueError('intake promotion is not active')
            has_events=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='events'").fetchone()
            pending=None
            if has_events:
                pending=db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                    AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                    (row['bot'],row['tenant'],row['chat'],row['thread'])).fetchone()
            if pending: db.execute("UPDATE intakes SET state='ready' WHERE id=?",(ident,))
            db.execute('COMMIT'); return bool(pending)

    def promotion_unknown(self,ident):
        with self.connect() as db:
            db.execute("UPDATE intakes SET state='promotion_unknown' WHERE id=? AND state='promoting'",(ident,))

    def recover_promotions(self):
        """Startup recovery for the inherited (non-DSH) promotion path. DSH
        intakes freeze through their durable dsh_promotions attempt instead;
        rewriting them to 'promotion_unknown' here would reopen frozen
        content (promotion_unknown was writable for DSH appends), so they are
        explicitly excluded and restored by the DSH migration."""
        with self.connect() as db:
            db.execute("UPDATE intakes SET state='promotion_unknown' "
                       "WHERE state='promoting' AND channel!='dsh'")

    def messages(self,ident):
        with self.connect() as db:
            return [dict(row) for row in db.execute('SELECT * FROM intake_messages WHERE intake_id=? ORDER BY rowid',(ident,))]

    def save_reply(self,ident,message,text):
        with self.connect() as db:
            db.execute('UPDATE intake_messages SET assistant_reply=? WHERE intake_id=? AND message_id=?',(text,ident,message))

    def finish_initial_reply(self,ident,reply,complete):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute('SELECT * FROM intakes WHERE id=? AND initial_pending=1',(ident,)).fetchone()
            if not row:
                db.execute('COMMIT')
                return
            text=reply
            if complete:
                now=time.time()
                db.execute("""INSERT INTO intake_messages(intake_id,message_id,sender,text,intent,received_at)
                              VALUES(?,?,?,?,'complete',?)""",
                           (ident,row['request_message'],row['requester'],row['request_text'],now))
                db.execute("UPDATE intakes SET state='ready',last_input=?,reminded=0 WHERE id=?",(now,ident))
                text=f'{reply}\n\n{INTAKE_COMPLETE_REPLY}' if reply else INTAKE_COMPLETE_REPLY
            if text:
                key=hashlib.sha256(f'intake-initial:{ident}'.encode()).hexdigest()[:40]
                payload=json.dumps({'text':text,'mention':row['requester'] if complete else None},
                                   ensure_ascii=False,sort_keys=True)
                db.execute('INSERT INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                           (row['bot'],row['tenant'],key,row['root'],payload))
            db.execute('UPDATE intakes SET initial_reply=?,initial_pending=0 WHERE id=?',
                       (reply or row['initial_reply'],ident))
            db.execute('COMMIT')

    def resume_collection(self,ident):
        with self.connect() as db:
            db.execute("UPDATE intakes SET state='collecting' WHERE id=? AND state='promoting'",(ident,))

    def seen_message(self,ident,message):
        with self.connect() as db:
            return bool(db.execute('SELECT 1 FROM intake_messages WHERE intake_id=? AND message_id=?',(ident,message)).fetchone())

    def mark_initial_published(self,ident):
        with self.connect() as db:
            db.execute("UPDATE intake_messages SET publication_state='sent',included_initial=1 WHERE intake_id=? AND publication_state='pending'",(ident,))

    def claim_note(self,ident,message):
        with self.connect() as db:
            return db.execute("UPDATE intake_messages SET publication_state='sending' WHERE intake_id=? AND message_id=? AND publication_state='pending'",(ident,message)).rowcount==1

    def finish_note(self,ident,message,state):
        if state not in ('sent','unknown'): raise ValueError('invalid note state')
        with self.connect() as db:
            db.execute("UPDATE intake_messages SET publication_state=? WHERE intake_id=? AND message_id=? AND publication_state='sending'",(state,ident,message))

    def recover_notes(self):
        with self.connect() as db:
            db.execute("UPDATE intake_messages SET publication_state='unknown' WHERE publication_state='sending'")

    def record(self,ident,message,sender,text,intent,now=None):
        if intent not in ('supplement','complete','cancel','unclear','hold'): raise ValueError('invalid intent')
        now=time.time() if now is None else now
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            intake=db.execute('SELECT * FROM intakes WHERE id=?',(ident,)).fetchone()
            if not intake or intake['state'] not in ('collecting','ready','select_repository','promotion_unknown','manual_upload'):
                duplicate=db.execute('SELECT 1 FROM intake_messages WHERE intake_id=? AND message_id=?',(ident,message)).fetchone()
                db.execute('COMMIT')
                if duplicate: return 'duplicate'
                raise ValueError('intake is not collecting')
            added=db.execute('INSERT OR IGNORE INTO intake_messages(intake_id,message_id,sender,text,intent,received_at) VALUES(?,?,?,?,?,?)',(ident,message,sender,text,intent,now)).rowcount
            if not added:
                db.execute('COMMIT'); return 'duplicate'
            db.execute('UPDATE intakes SET last_input=?,reminded=0 WHERE id=?',(now,ident))
            result=intake['state']
            if intent=='hold' and intake['state']=='ready':
                result='collecting'; db.execute("UPDATE intakes SET state='collecting' WHERE id=?",(ident,))
            if intent in ('complete','cancel') and intake['state'] not in ('promotion_unknown','manual_upload'):
                if sender!=intake['requester']: result='ask_requester'
                else:
                    result='ready' if intent=='complete' else 'cancelled'
                    db.execute('UPDATE intakes SET state=? WHERE id=?',(result,ident))
            db.execute('COMMIT'); return result

    def queue_reminders(self,now=None,delay=480):
        now=time.time() if now is None else now
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            rows=db.execute("SELECT * FROM intakes WHERE state IN ('collecting','select_repository') AND root IS NOT NULL AND thread IS NOT NULL AND reminded=0 AND last_input<=?",(now-delay,)).fetchall()
            for row in rows:
                key=hashlib.sha256(f"intake-reminder:{row['id']}:{row['last_input']}".encode()).hexdigest()[:40]
                text=('请说明这个需求属于哪个仓库，我会在确认后继续。' if row['state']=='select_repository'
                      else '还有需求、截图或文件要补充吗？如果已经说完，请告诉我，我再继续处理。')
                payload=json.dumps({'text':text,
                                    'mention':row['requester']},ensure_ascii=False,sort_keys=True)
                db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                           (row['bot'],row['tenant'],key,row['root'],payload))
                db.execute('UPDATE intakes SET reminded=1 WHERE id=?',(row['id'],))
            db.execute('COMMIT')
            return len(rows)
