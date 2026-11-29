"""Channel-neutral durable issue workflow.

External calls can fail after their remote side effect. Ambiguous creation is retained
for reconciliation; it is never automatically repeated.
"""
from contextlib import contextmanager
import hashlib
import json
import sqlite3
import time


class DeliveryStarted(Exception):
    pass


class Store:
    def __init__(self, path):
        self.path = str(path)
        with self.connection() as db:
            db.executescript('''
                PRAGMA journal_mode=WAL;
                CREATE TABLE IF NOT EXISTS tasks (
                  id INTEGER PRIMARY KEY, channel TEXT NOT NULL, bot TEXT NOT NULL,
                  tenant TEXT NOT NULL, chat TEXT NOT NULL, request_message TEXT NOT NULL,
                  requester TEXT NOT NULL, initiator TEXT NOT NULL, project TEXT NOT NULL, request_text TEXT NOT NULL,
                  issue TEXT, repository TEXT, root TEXT, thread TEXT, binding_state TEXT NOT NULL DEFAULT 'unbound', state TEXT NOT NULL,
                  revision INTEGER NOT NULL DEFAULT 1, analyzed_revision INTEGER NOT NULL DEFAULT 0, contract TEXT, pr TEXT,
                  UNIQUE(channel,bot,tenant,request_message));
                CREATE TABLE IF NOT EXISTS spec_claims (task_id INTEGER PRIMARY KEY, worker TEXT NOT NULL, revision INTEGER NOT NULL, pid INTEGER, process_marker TEXT, event_path TEXT, log_path TEXT, state TEXT NOT NULL DEFAULT 'running');
                CREATE TABLE IF NOT EXISTS resume_requests (task_id INTEGER NOT NULL, message_id TEXT NOT NULL, sender TEXT NOT NULL,
                  PRIMARY KEY(task_id,message_id));
                CREATE TABLE IF NOT EXISTS messages (
                  task_id INTEGER NOT NULL, message_id TEXT NOT NULL, sender TEXT NOT NULL,
                  text TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', PRIMARY KEY(task_id,message_id));
                CREATE TABLE IF NOT EXISTS jobs (
                  id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, issue TEXT NOT NULL,
                  revision INTEGER NOT NULL, state TEXT NOT NULL, worker TEXT,
                  pid INTEGER, process_marker TEXT, event_path TEXT, log_path TEXT);
                DROP INDEX IF EXISTS active_issue;
                CREATE UNIQUE INDEX active_issue ON jobs(issue)
                  WHERE state IN ('running','reconcile');
            ''')
            if 'revision' not in {row['name'] for row in db.execute('PRAGMA table_info(messages)')}:
                db.execute('ALTER TABLE messages ADD COLUMN revision INTEGER')
            for table in ('tasks','jobs'):
                columns={row['name'] for row in db.execute(f'PRAGMA table_info({table})')}
                if 'retry_after' not in columns:
                    db.execute(f'ALTER TABLE {table} ADD COLUMN retry_after REAL NOT NULL DEFAULT 0')
                if 'retry_error' not in columns:
                    db.execute(f'ALTER TABLE {table} ADD COLUMN retry_error TEXT')
            for table in ('spec_claims','jobs'):
                if 'holds_slot' not in {row['name'] for row in db.execute(f'PRAGMA table_info({table})')}:
                    db.execute(f'ALTER TABLE {table} ADD COLUMN holds_slot INTEGER NOT NULL DEFAULT 1')
            if 'merge_in_progress' not in {row['name'] for row in db.execute('PRAGMA table_info(jobs)')}:
                db.execute('ALTER TABLE jobs ADD COLUMN merge_in_progress INTEGER NOT NULL DEFAULT 0')
            if 'run_generation' not in {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}:
                db.execute('ALTER TABLE tasks ADD COLUMN run_generation INTEGER NOT NULL DEFAULT 0')
            if 'spec_order' not in {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}:
                db.execute('ALTER TABLE tasks ADD COLUMN spec_order INTEGER NOT NULL DEFAULT 0')
            db.execute('CREATE TABLE IF NOT EXISTS scheduling_counters (name TEXT PRIMARY KEY,value INTEGER NOT NULL)')
            db.execute("INSERT OR IGNORE INTO scheduling_counters(name,value) VALUES('spec',0)")
            db.execute('UPDATE tasks SET spec_order=id WHERE spec_order=0')
            db.execute("UPDATE scheduling_counters SET value=max(value,(SELECT coalesce(max(spec_order),0) FROM tasks)) WHERE name='spec'")
            db.executescript('''
                CREATE TRIGGER IF NOT EXISTS spec_order_insert AFTER INSERT ON tasks WHEN NEW.state='spec'
                BEGIN
                  UPDATE scheduling_counters SET value=value+1 WHERE name='spec';
                  UPDATE tasks SET spec_order=(SELECT value FROM scheduling_counters WHERE name='spec') WHERE id=NEW.id;
                END;
                CREATE TRIGGER IF NOT EXISTS spec_order_requeue AFTER UPDATE OF state,revision,analyzed_revision ON tasks
                WHEN NEW.state='spec' AND (OLD.state!='spec' OR NEW.revision>OLD.revision OR NEW.analyzed_revision<OLD.analyzed_revision)
                BEGIN
                  UPDATE scheduling_counters SET value=value+1 WHERE name='spec';
                  UPDATE tasks SET spec_order=(SELECT value FROM scheduling_counters WHERE name='spec') WHERE id=NEW.id;
                END;
                CREATE TRIGGER IF NOT EXISTS development_order_queue AFTER UPDATE OF state ON tasks
                WHEN NEW.state='queued' AND OLD.state!='queued'
                BEGIN
                  UPDATE scheduling_counters SET value=value+1 WHERE name='spec';
                  UPDATE tasks SET spec_order=(SELECT value FROM scheduling_counters WHERE name='spec') WHERE id=NEW.id;
                END;
            ''')
            db.execute('''CREATE TABLE IF NOT EXISTS task_run_history (
                task_id INTEGER NOT NULL, generation INTEGER NOT NULL, merged_pr TEXT NOT NULL,
                PRIMARY KEY(task_id,generation))''')

    @contextmanager
    def connection(self):
        db = sqlite3.connect(self.path, timeout=10, isolation_level=None)
        db.row_factory = sqlite3.Row
        db.execute('PRAGMA busy_timeout=10000')
        try: yield db
        finally: db.close()

    def task(self, ident):
        with self.connection() as db:
            row = db.execute('SELECT * FROM tasks WHERE id=?', (ident,)).fetchone()
            return dict(row) if row else None

    def transcript(self, ident):
        with self.connection() as db:
            task=db.execute('SELECT * FROM tasks WHERE id=?',(ident,)).fetchone()
            if not task: raise ValueError('unknown issue task')
            rows=db.execute('SELECT sender,text FROM messages WHERE task_id=? ORDER BY rowid',(ident,)).fetchall()
            if task['requester']:
                lines=[f"需求提出人 {task['requester']}: {task['request_text']}"]
            else:
                lines=[f"需求提出人：未确定；本次处理发起人 {task['initiator']}: {task['request_text']}"]
            lines.extend(f"回复人 {row['sender']}: {row['text']}" for row in rows)
            exists=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='intake_attachments'").fetchone()
            if exists:
                files=db.execute('''SELECT a.name,a.path,a.sender FROM intake_attachments a JOIN intakes i ON i.id=a.intake_id
                    WHERE i.channel=? AND i.bot=? AND i.tenant=? AND i.request_message=? ORDER BY a.rowid''',
                    (task['channel'],task['bot'],task['tenant'],task['request_message'])).fetchall()
                lines.extend(f"需求附件（发送人 {f['sender']}）：{f['name']}；本地文件：{f['path']}" for f in files)
                additional=db.execute('''SELECT m.sender,m.text FROM intake_messages m JOIN intakes i ON i.id=m.intake_id
                    WHERE i.channel=? AND i.bot=? AND i.tenant=? AND i.request_message=? AND m.included_initial=0
                    ORDER BY m.rowid''',(task['channel'],task['bot'],task['tenant'],task['request_message'])).fetchall()
                lines.extend(f"补充人 {m['sender']}：{m['text']}" for m in additional)
            return '\n\n'.join(lines)+'\n'

    def task_by_thread(self, channel, bot, tenant, chat, thread):
        with self.connection() as db:
            row = db.execute('SELECT * FROM tasks WHERE channel=? AND bot=? AND tenant=? AND chat=? AND thread=?',
                             (channel,bot,tenant,chat,thread)).fetchone()
            return dict(row) if row else None

    def history_pending(self,ident):
        with self.connection() as db:
            if not db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone():
                return False
            return bool(db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND history_recovery=1',(ident,)).fetchone())

    def seen_task_message(self,ident,message_id):
        with self.connection() as db:
            if db.execute('SELECT 1 FROM messages WHERE task_id=? AND message_id=?',(ident,message_id)).fetchone():
                return True
            if not db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='intake_messages'").fetchone():
                return False
            return bool(db.execute('''SELECT 1 FROM intake_messages m JOIN intakes i ON i.id=m.intake_id
                JOIN tasks t ON t.channel=i.channel AND t.bot=i.bot AND t.tenant=i.tenant
                  AND t.chat=i.chat AND t.request_message=i.request_message
                WHERE t.id=? AND m.message_id=? LIMIT 1''',(ident,message_id)).fetchone())

    def mark_postmerge_followup(self,ident):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            task=db.execute("SELECT * FROM tasks WHERE id=? AND state='merged'",(ident,)).fetchone()
            if not task:
                db.execute('COMMIT'); return False
            db.execute("UPDATE tasks SET state='unknown',revision=revision+1 WHERE id=?",(ident,))
            exists=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone()
            if exists:
                db.execute("INSERT OR IGNORE INTO issue_watches(task_id,snapshot,tracking,merged) VALUES(?,'{}',0,1)",(ident,))
                db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(ident,))
            db.execute('COMMIT'); return True

    def task_by_issue(self,channel,bot,tenant,issue):
        with self.connection() as db:
            row=db.execute('SELECT * FROM tasks WHERE channel=? AND bot=? AND tenant=? AND lower(issue)=lower(?) ORDER BY id LIMIT 1',
                           (channel,bot,tenant,issue)).fetchone()
            return dict(row) if row else None

    def begin(self, request):
        values = [request[k] for k in ('channel','bot','tenant','chat','message','sender','project','text')]
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row = db.execute('SELECT * FROM tasks WHERE channel=? AND bot=? AND tenant=? AND request_message=?',
                             (values[0],values[1],values[2],values[4])).fetchone()
            if not row and request.get('issue'):
                row = db.execute('SELECT * FROM tasks WHERE channel=? AND bot=? AND tenant=? AND lower(issue)=lower(?)',
                                 (values[0],values[1],values[2],request['issue'])).fetchone()
            if row:
                db.execute('COMMIT')
                return dict(row), False
            initiator=values[5]
            if request.get('issue'):
                values[5] = request.get('requester', '')
            values.insert(6,initiator)
            repository=request.get('repository')
            if request.get('issue'):
                cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,project,request_text,issue,state)
                                    VALUES(?,?,?,?,?,?,?,?,?,?,'spec')''',values+[request['issue']])
            else:
                cur = db.execute('''INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,project,request_text,state)
                                    VALUES(?,?,?,?,?,?,?,?,?, 'creating')''',values)
                if request.get('await_repository'):
                    db.execute("UPDATE tasks SET state='select_repository' WHERE id=?",(cur.lastrowid,))
            if repository:
                db.execute('UPDATE tasks SET repository=? WHERE id=?',(repository,cur.lastrowid))
            row = db.execute('SELECT * FROM tasks WHERE id=?',(cur.lastrowid,)).fetchone()
            db.execute('COMMIT')
            return dict(row), True

    def select_repository(self, ident, repository, issue=None):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            current=db.execute("SELECT * FROM tasks WHERE id=? AND state='select_repository'",(ident,)).fetchone()
            if not current:
                db.execute('ROLLBACK'); raise ValueError('repository selection is no longer pending')
            if issue:
                existing=db.execute("SELECT * FROM tasks WHERE channel=? AND bot=? AND tenant=? AND lower(issue)=lower(?) AND id!=?",
                                    (current['channel'],current['bot'],current['tenant'],issue,ident)).fetchone()
                if existing:
                    db.execute('ROLLBACK'); raise ValueError('existing issue already has a conversation; use its original thread')
                db.execute("UPDATE tasks SET repository=?,issue=?,requester='',state='spec' WHERE id=?",(repository,issue,ident))
            else:
                db.execute("UPDATE tasks SET repository=?,state='creating' WHERE id=?",(repository,ident))
            db.execute('COMMIT')

    def attach_issue(self, ident, issue):
        with self.connection() as db:
            db.execute("UPDATE tasks SET issue=?,state='spec' WHERE id=? AND state='creating'",(issue,ident))

    def resolve_issue(self, ident, issue):
        with self.connection() as db:
            cur=db.execute("UPDATE tasks SET issue=?,state='spec' WHERE id=? AND state='creating' AND issue IS NULL",(issue,ident))
            if cur.rowcount != 1: raise ValueError('task is not awaiting issue reconciliation')

    def resolve_binding(self, ident, root, thread):
        if not root or not thread: raise ValueError('root and thread are required')
        with self.connection() as db:
            cur=db.execute("UPDATE tasks SET root=?,thread=?,binding_state='bound' WHERE id=? AND binding_state='unknown' AND thread IS NULL",
                           (root,thread,ident))
            if cur.rowcount != 1: raise ValueError('task is not awaiting thread reconciliation')

    def claim_binding(self, ident):
        with self.connection() as db:
            return db.execute("UPDATE tasks SET binding_state='binding' WHERE id=? AND binding_state='unbound' AND thread IS NULL",(ident,)).rowcount == 1

    def recover_bindings(self):
        with self.connection() as db:
            db.execute("UPDATE tasks SET binding_state='unknown' WHERE binding_state='binding' AND thread IS NULL")

    def binding_unknown(self, ident):
        with self.connection() as db:
            db.execute("UPDATE tasks SET binding_state='unknown' WHERE id=? AND binding_state='binding'",(ident,))

    def bind(self, ident, root, thread):
        with self.connection() as db:
            db.execute("UPDATE tasks SET root=?,thread=?,binding_state='bound' WHERE id=?",(root,thread,ident))

    def append_reply(self, ident, message_id, sender, text, preserve_unknown=False):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if db.execute("SELECT 1 FROM jobs WHERE task_id=? AND (pid IS NOT NULL OR state='running') LIMIT 1",(ident,)).fetchone():
                db.execute('ROLLBACK')
                raise DeliveryStarted()
            inserted = db.execute('INSERT OR IGNORE INTO messages(task_id,message_id,sender,text) VALUES(?,?,?,?)',(ident,message_id,sender,text)).rowcount
            if inserted:
                if preserve_unknown:
                    db.execute("UPDATE tasks SET revision=revision+1 WHERE id=?",(ident,))
                else:
                    db.execute("UPDATE tasks SET revision=revision+1,state='spec',retry_after=0,retry_error=NULL WHERE id=?",(ident,))
                db.execute('UPDATE messages SET revision=(SELECT revision FROM tasks WHERE id=?) WHERE task_id=? AND message_id=?',
                           (ident,ident,message_id))
                db.execute("UPDATE jobs SET state='superseded' WHERE task_id=? AND state='queued'",(ident,))
            db.execute('COMMIT')
            return bool(inserted)

    def delivery_started(self, ident):
        with self.connection() as db:
            return bool(db.execute("SELECT 1 FROM jobs WHERE task_id=? AND (pid IS NOT NULL OR state='running') LIMIT 1",(ident,)).fetchone())

    def delivery_reply_exists(self, task, message_id):
        key=hashlib.sha256(f"delivery-started:{task['id']}:{message_id}".encode()).hexdigest()[:40]
        with self.connection() as db:
            if not db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='outbox'").fetchone(): return False
            return bool(db.execute('SELECT 1 FROM outbox WHERE app=? AND tenant=? AND id=?',
                                   (task['bot'],task['tenant'],key)).fetchone())

    def resume_blocked_message(self, ident, message_id, sender):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if db.execute('SELECT 1 FROM resume_requests WHERE task_id=? AND message_id=?',(ident,message_id)).fetchone():
                db.execute('COMMIT'); return 'resumed'
            task=db.execute('SELECT state FROM tasks WHERE id=?',(ident,)).fetchone()
            active=db.execute("SELECT 1 FROM jobs WHERE task_id=? AND state IN ('running','reconcile')",(ident,)).fetchone()
            claim=db.execute('SELECT 1 FROM spec_claims WHERE task_id=?',(ident,)).fetchone()
            if not task or task['state']!='blocked' or active or claim:
                db.execute('ROLLBACK'); return 'unknown'
            db.execute("UPDATE tasks SET state='spec',analyzed_revision=min(analyzed_revision,revision-1),retry_after=0,retry_error=NULL WHERE id=?",(ident,))
            db.execute('INSERT INTO resume_requests(task_id,message_id,sender) VALUES(?,?,?)',(ident,message_id,sender))
            db.execute('COMMIT'); return 'resumed'

    def pending_notes(self, ident):
        with self.connection() as db:
            return [dict(r) for r in db.execute("SELECT * FROM messages WHERE task_id=? AND state!='sent'",(ident,))]

    def note_state(self, ident, message_id, state):
        with self.connection() as db:
            db.execute('UPDATE messages SET state=? WHERE task_id=? AND message_id=?',(state,ident,message_id))

    def set_requester_from_participant(self, ident, requester):
        with self.connection() as db:
            task=db.execute('SELECT * FROM tasks WHERE id=?',(ident,)).fetchone()
            if not task: raise ValueError('unknown task')
            seen=db.execute('SELECT 1 FROM messages WHERE task_id=? AND sender=? LIMIT 1',(ident,requester)).fetchone()
            if requester not in (task['initiator'],task['requester']) and not seen:
                raise ValueError('requester is not a known participant')
            db.execute('UPDATE tasks SET requester=? WHERE id=?',(requester,ident))

    @staticmethod
    def _capacity_used(db):
        return db.execute("""SELECT COUNT(*) FROM (
            SELECT lower(t.issue) FROM spec_claims s JOIN tasks t ON t.id=s.task_id WHERE s.state IN ('running','reconcile') AND s.holds_slot=1
            UNION SELECT lower(issue) FROM jobs WHERE state IN ('running','reconcile') AND holds_slot=1)""").fetchone()[0]

    @staticmethod
    def _ready_filters(db):
        has_events=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='events'").fetchone()
        has_watches=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone()
        has_bots=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bot_connections'").fetchone()
        events=("AND NOT EXISTS (SELECT 1 FROM events e WHERE e.app=t.bot AND e.tenant=t.tenant "
                "AND e.state IN ('pending','processing','reconcile') AND json_extract(e.payload,'$.chat')=t.chat "
                "AND json_extract(e.payload,'$.thread')=t.thread)" if has_events else '')
        history=("AND NOT EXISTS (SELECT 1 FROM issue_watches w WHERE w.task_id=t.id AND w.history_recovery=1)" if has_watches else '')
        offline=("AND NOT EXISTS (SELECT 1 FROM bot_connections bc WHERE bc.bot=t.bot AND bc.online=0)" if has_bots else '')
        return events+history+offline

    @staticmethod
    def _spec_candidate(db,now,filters):
        return db.execute("""SELECT * FROM tasks t WHERE t.state='spec' AND t.retry_after<=? AND t.root IS NOT NULL AND t.thread IS NOT NULL AND t.analyzed_revision<t.revision
            AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.task_id=t.id AND m.state!='sent')
            AND NOT EXISTS (SELECT 1 FROM spec_claims sc WHERE sc.task_id=t.id)
            AND NOT EXISTS (SELECT 1 FROM spec_claims sc JOIN tasks active ON active.id=sc.task_id WHERE lower(active.issue)=lower(t.issue))
            AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.issue=lower(t.issue) AND j.state IN ('running','reconcile'))
            """+filters+" ORDER BY t.spec_order,t.id LIMIT 1",(now,)).fetchone()

    @staticmethod
    def _job_candidate(db,now,filters):
        return db.execute("""SELECT j.*,t.spec_order AS ready_order FROM jobs j JOIN tasks t ON t.id=j.task_id
            WHERE j.state='queued' AND j.retry_after<=? AND t.state='queued' AND j.revision=t.revision
            AND NOT EXISTS (SELECT 1 FROM jobs a WHERE a.issue=j.issue AND a.state IN ('running','reconcile'))
            AND NOT EXISTS (SELECT 1 FROM spec_claims sc JOIN tasks active ON active.id=sc.task_id WHERE lower(active.issue)=j.issue)
            AND NOT EXISTS (SELECT 1 FROM tasks w WHERE lower(w.issue)=j.issue AND w.state='waiting' AND w.pr IS NOT NULL)
            """+filters+" ORDER BY t.spec_order,t.id,j.id LIMIT 1",(now,)).fetchone()

    def claim_spec(self, worker, limit=None):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if limit is not None and self._capacity_used(db) >= limit:
                db.execute('COMMIT'); return None
            now=time.time(); filters=self._ready_filters(db)
            row=self._spec_candidate(db,now,filters); job=self._job_candidate(db,now,filters)
            if row and job and (job['ready_order'],job['task_id'])<(row['spec_order'],row['id']): row=None
            if row:
                db.execute('INSERT INTO spec_claims(task_id,worker,revision) VALUES(?,?,?)',(row['id'],worker,row['revision']))
            db.execute('COMMIT')
            return dict(row) if row else None

    def register_spec_process(self, ident, worker, revision, pid, marker, event_path, log_path):
        with self.connection() as db:
            cur=db.execute("UPDATE spec_claims SET pid=?,process_marker=?,event_path=?,log_path=? WHERE task_id=? AND worker=? AND revision=? AND state='running'",
                           (pid,marker,event_path,log_path,ident,worker,revision))
            if cur.rowcount != 1: raise ValueError('Spec is not held by worker')

    def running_specs(self):
        with self.connection() as db:
            return [dict(row) for row in db.execute("SELECT * FROM spec_claims WHERE state='running' ORDER BY task_id")]

    def mark_spec_uncertain(self, ident, worker, revision, known_stopped=False):
        with self.connection() as db:
            row=db.execute('SELECT * FROM spec_claims WHERE task_id=? AND worker=? AND revision=?',
                           (ident,worker,revision)).fetchone()
            if not row: raise ValueError('Spec is not held by worker')
            db.execute("UPDATE spec_claims SET state='reconcile',holds_slot=? WHERE task_id=? AND worker=? AND revision=?",(0 if known_stopped else 1,ident,worker,revision))
            db.execute("UPDATE tasks SET state='unknown' WHERE id=? AND revision=?",(ident,revision))

    def release_spec(self, ident, is_alive):
        with self.connection() as db:
            claim=db.execute("SELECT * FROM spec_claims WHERE task_id=? AND state='reconcile'",(ident,)).fetchone()
        if not claim: raise ValueError('Spec is not awaiting reconciliation')
        if claim['pid'] and claim['process_marker'] and is_alive(claim['pid'],claim['process_marker']):
            raise ValueError('Spec process is still running')
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur=db.execute("DELETE FROM spec_claims WHERE task_id=? AND state='reconcile' AND pid IS ? AND process_marker IS ?",
                           (ident,claim['pid'],claim['process_marker']))
            if cur.rowcount != 1:
                db.execute('ROLLBACK'); raise ValueError('Spec state changed')
            db.execute("UPDATE tasks SET state='spec' WHERE id=? AND state='unknown'",(ident,))
            db.execute('COMMIT')

    def resumed_message(self, ident, message_id):
        with self.connection() as db:
            return bool(db.execute('SELECT 1 FROM resume_requests WHERE task_id=? AND message_id=?',(ident,message_id)).fetchone())

    def resume_spec_message(self, ident, message_id, sender, is_alive):
        from pathlib import Path
        with self.connection() as db:
            claim=db.execute("SELECT * FROM spec_claims WHERE task_id=? AND state='reconcile'",(ident,)).fetchone()
        if not claim: return 'unknown'
        if claim['pid'] and claim['process_marker'] and is_alive(claim['pid'],claim['process_marker']): return 'running'
        # The executor records retryable failures before publishing results.
        # The log fallback recognizes the same legacy error from older runs.
        try:
            log=Path(claim['log_path']).read_text(encoding='utf-8')
            events=Path(claim['event_path']) if claim['event_path'] else None
            records=[json.loads(line) for line in events.read_text(encoding='utf-8').splitlines()] if events and events.exists() else []
            safe=(bool(records) and records[-1].get('stage')=='spec' and records[-1].get('status')=='retryable'
                  and all((r.get('stage')=='spec' and r.get('status') in ('requester','retryable')) or
                          (r.get('stage')=='model' and r.get('status')=='error') for r in records))
            if not records: safe=log.rstrip().endswith('ERROR: Spec Agent 缺失有效结果')
        except (OSError,TypeError,ValueError,AttributeError): safe=False
        if not safe: return 'unknown'
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if db.execute('SELECT 1 FROM resume_requests WHERE task_id=? AND message_id=?',(ident,message_id)).fetchone():
                db.execute('COMMIT'); return 'resumed'
            task=db.execute('SELECT state FROM tasks WHERE id=?',(ident,)).fetchone()
            if not task or task['state']!='unknown':
                db.execute('ROLLBACK'); return 'unknown'
            if db.execute("SELECT 1 FROM jobs WHERE task_id=? AND state IN ('running','reconcile')",(ident,)).fetchone():
                db.execute('ROLLBACK'); return 'unknown'
            cur=db.execute("DELETE FROM spec_claims WHERE task_id=? AND state='reconcile' AND pid IS ? AND process_marker IS ? AND log_path IS ?",
                           (ident,claim['pid'],claim['process_marker'],claim['log_path']))
            if cur.rowcount!=1:
                db.execute('ROLLBACK'); return 'unknown'
            db.execute("UPDATE tasks SET state='spec',analyzed_revision=min(analyzed_revision,revision-1) WHERE id=? AND state='unknown'",(ident,))
            db.execute('INSERT INTO resume_requests(task_id,message_id,sender) VALUES(?,?,?)',(ident,message_id,sender))
            db.execute('COMMIT'); return 'resumed'

    def finish_spec(self, ident, worker, revision):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute('SELECT * FROM spec_claims WHERE task_id=? AND worker=? AND revision=?',
                           (ident,worker,revision)).fetchone()
            if not row:
                db.execute('ROLLBACK'); raise ValueError('Spec is not held by worker')
            db.execute('UPDATE tasks SET analyzed_revision=max(analyzed_revision,?) WHERE id=?',(revision,ident))
            db.execute('DELETE FROM spec_claims WHERE task_id=?',(ident,))
            db.execute('COMMIT')

    def defer_spec(self, ident, worker, revision, error=None):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur=db.execute("DELETE FROM spec_claims WHERE task_id=? AND worker=? AND revision=? AND state='running' AND pid IS NULL",
                           (ident,worker,revision))
            if cur.rowcount!=1:
                db.execute('ROLLBACK'); raise ValueError('Spec cannot be deferred after a process starts')
            db.execute('UPDATE tasks SET retry_after=?,retry_error=? WHERE id=?',(time.time()+60,error,ident))
            db.execute('COMMIT')

    def discard_completed_spec(self, ident, worker, revision):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur=db.execute("DELETE FROM spec_claims WHERE task_id=? AND worker=? AND revision=? AND state='running'",
                           (ident,worker,revision))
            if cur.rowcount!=1:
                db.execute('ROLLBACK'); raise ValueError('Spec claim is no longer active')
            db.execute("UPDATE scheduling_counters SET value=value+1 WHERE name='spec'")
            db.execute("UPDATE tasks SET spec_order=(SELECT value FROM scheduling_counters WHERE name='spec') WHERE id=?",(ident,))
            db.execute('COMMIT')

    def ready(self, ident, contract, expected_revision):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row = db.execute('SELECT * FROM tasks WHERE id=?',(ident,)).fetchone()
            if not row or row['revision'] != expected_revision or row['state'] != 'spec':
                db.execute('ROLLBACK'); raise ValueError('spec context changed')
            db.execute("UPDATE tasks SET state='queued',contract=? WHERE id=?",(contract,ident))
            try:
                db.execute("INSERT INTO jobs(task_id,issue,revision,state) VALUES(?,?,?,'queued')",(ident,row['issue'].lower(),row['revision']))
            except sqlite3.IntegrityError:
                db.execute('ROLLBACK'); raise ValueError('issue already active')
            db.execute('COMMIT')

    def claim(self, worker, limit):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            if self._capacity_used(db) >= limit:
                db.execute('COMMIT'); return None
            now=time.time(); filters=self._ready_filters(db)
            row=self._job_candidate(db,now,filters); spec=self._spec_candidate(db,now,filters)
            if row and spec and (spec['spec_order'],spec['id'])<(row['ready_order'],row['task_id']): row=None
            if row:
                db.execute("UPDATE jobs SET state='running',worker=? WHERE id=?",(worker,row['id']))
                db.execute("UPDATE tasks SET state='running' WHERE id=?",(row['task_id'],))
            db.execute('COMMIT')
            return dict(row) if row else None

    def conversation_ready(self,ident):
        with self.connection() as db:
            task=db.execute('SELECT * FROM tasks WHERE id=?',(ident,)).fetchone()
            if not task: return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bot_connections'").fetchone():
                if db.execute('SELECT 1 FROM bot_connections WHERE bot=? AND online=0',(task['bot'],)).fetchone(): return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone():
                if db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND history_recovery=1',(ident,)).fetchone(): return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='events'").fetchone():
                if db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                    AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                    (task['bot'],task['tenant'],task['chat'],task['thread'])).fetchone(): return False
            return True

    def running_jobs(self):
        with self.connection() as db:
            return [dict(row) for row in db.execute("SELECT * FROM jobs WHERE state='running' ORDER BY id")]

    def merge_pending(self,job_id):
        with self.connection() as db:
            row=db.execute('SELECT merge_in_progress FROM jobs WHERE id=?',(job_id,)).fetchone()
            return bool(row and row['merge_in_progress'])

    def defer_job(self, job_id, worker, retry, error=None, delay=60):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            job=db.execute("SELECT * FROM jobs WHERE id=? AND worker=? AND state='running' AND pid IS NULL",(job_id,worker)).fetchone()
            if not job:
                db.execute('ROLLBACK'); raise ValueError('job cannot be deferred after a process starts')
            task=db.execute('SELECT * FROM tasks WHERE id=?',(job['task_id'],)).fetchone()
            if retry and task['revision']==job['revision'] and task['state']=='running':
                db.execute("UPDATE jobs SET state='queued',worker=NULL,retry_after=?,retry_error=? WHERE id=?",(time.time()+delay,error,job_id))
                db.execute("UPDATE tasks SET state='queued' WHERE id=?",(task['id'],))
            else:
                db.execute("UPDATE jobs SET state='superseded' WHERE id=?",(job_id,))
            db.execute('COMMIT')

    def register_process(self, job_id, worker, pid, marker, event_path, log_path):
        with self.connection() as db:
            cur=db.execute("UPDATE jobs SET pid=?,process_marker=?,event_path=?,log_path=? WHERE id=? AND worker=? AND state='running'",
                           (pid,marker,event_path,log_path,job_id,worker))
            if cur.rowcount != 1: raise ValueError('job is not held by worker')

    def recover_jobs(self, is_alive):
        with self.connection() as db:
            rows=db.execute("SELECT * FROM jobs WHERE state='running'").fetchall()
        candidates=[r for r in rows if not r['pid'] or not r['process_marker'] or not is_alive(r['pid'],r['process_marker'])]
        uncertain=[]
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            for row in candidates:
                cur=db.execute("UPDATE jobs SET state='reconcile' WHERE id=? AND state='running' AND pid IS ? AND process_marker IS ?",
                               (row['id'],row['pid'],row['process_marker']))
                if cur.rowcount:
                    db.execute("UPDATE tasks SET state='unknown' WHERE id=? AND state='running'",(row['task_id'],))
                    uncertain.append(row['id'])
            db.execute('COMMIT')
        return uncertain

    def release_job(self, job_id, is_alive, confirmed_unmerged=False):
        with self.connection() as db:
            job=db.execute("SELECT * FROM jobs WHERE id=? AND state='reconcile'",(job_id,)).fetchone()
        if not job: raise ValueError('job is not awaiting reconciliation')
        if job['merge_in_progress'] and not confirmed_unmerged:
            raise ValueError('merge outcome must be reconciled before resuming this job')
        if job['pid'] and job['process_marker'] and is_alive(job['pid'],job['process_marker']):
            raise ValueError('development process is still running')
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            cur=db.execute("UPDATE jobs SET state='finished',merge_in_progress=0 WHERE id=? AND state='reconcile' AND pid IS ? AND process_marker IS ?",
                           (job_id,job['pid'],job['process_marker']))
            if cur.rowcount!=1:
                db.execute('ROLLBACK'); raise ValueError('job state changed')
            db.execute("UPDATE tasks SET state='spec',analyzed_revision=min(analyzed_revision,revision-1) WHERE id=? AND state='unknown'",
                       (job['task_id'],))
            self._refresh_queued_issue(db,job['issue'],job['task_id'])
            db.execute('COMMIT')

    def finish_job(self, job_id, worker, status, pr=None, message=None, known_stopped=False):
        if status not in ('merged','waiting','blocked','unknown'):
            raise ValueError('invalid development outcome')
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM jobs WHERE id=? AND worker=? AND state='running'",(job_id,worker)).fetchone()
            if not row:
                db.execute('ROLLBACK'); raise ValueError('job is not held by worker')
            state='reconcile' if status=='unknown' else 'finished'
            db.execute('UPDATE jobs SET state=?,holds_slot=? WHERE id=?',(state,0 if known_stopped else 1,job_id))
            task=db.execute('SELECT * FROM tasks WHERE id=?',(row['task_id'],)).fetchone()
            if pr:
                db.execute('UPDATE tasks SET pr=? WHERE id=?',(pr,row['task_id']))
            if task['revision']==row['revision']:
                db.execute('UPDATE tasks SET state=?,pr=coalesce(?,pr) WHERE id=?',(status,pr,row['task_id']))
            if status in ('merged','blocked'):
                self._refresh_queued_issue(db,row['issue'],row['task_id'])
            if message:
                app,tenant,ident,root,payload=message
                db.execute('INSERT INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                           (app,tenant,ident,root,json.dumps(payload,ensure_ascii=False,sort_keys=True)))
            db.execute('COMMIT')

    def mark_merged_issue_uncertain(self,job_id,worker,reason):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            job=db.execute("SELECT * FROM jobs WHERE id=? AND worker=? AND state='running'",(job_id,worker)).fetchone()
            if not job:
                db.execute('ROLLBACK'); raise ValueError('job is not held by worker')
            task=db.execute('SELECT * FROM tasks WHERE id=?',(job['task_id'],)).fetchone()
            if task['state']!='unknown':
                db.execute("UPDATE tasks SET state='unknown',revision=revision+1 WHERE id=?",(task['id'],))
                key=hashlib.sha256(f'merge-final-issue-reconcile:{job_id}'.encode()).hexdigest()[:40]
                text='PR 已合并，但合并期间或之后的 Issue 变化尚未确认纳入，需要核对后继续。'+reason
                db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                           (task['bot'],task['tenant'],key,task['root'],json.dumps({'text':text},ensure_ascii=False)))
            db.execute('COMMIT')

    @staticmethod
    def _refresh_queued_issue(db, issue, completed_task):
        # Other conversations analyzed the issue before this execution changed it.
        db.execute("""UPDATE tasks SET revision=revision+1
                      WHERE lower(issue)=? AND id!=? AND state='spec'
                        AND EXISTS (SELECT 1 FROM spec_claims s WHERE s.task_id=tasks.id)""",
                   (issue,completed_task))
        db.execute("""UPDATE tasks SET state='spec',analyzed_revision=min(analyzed_revision,revision-1)
                      WHERE id IN (SELECT task_id FROM jobs WHERE issue=? AND state='queued' AND task_id!=?)
                        AND state='queued'""",(issue,completed_task))
        db.execute("UPDATE jobs SET state='superseded' WHERE issue=? AND state='queued' AND task_id!=?",(issue,completed_task))

    def waiting_tasks(self):
        with self.connection() as db:
            return [dict(row) for row in db.execute("SELECT * FROM tasks WHERE state IN ('waiting','spec','queued','running') AND pr IS NOT NULL")]

    def mark_external_merged_with_changes(self,task_id,pr,message_id):
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            task=db.execute("SELECT * FROM tasks WHERE id=? AND state IN ('spec','queued','running','unknown') AND pr=?",(task_id,pr)).fetchone()
            if not task:
                db.execute('COMMIT'); return False
            if task['state']!='unknown':
                db.execute("UPDATE tasks SET state='unknown',revision=revision+1 WHERE id=?",(task_id,))
            db.execute("UPDATE jobs SET state='superseded' WHERE task_id=? AND state='queued'",(task_id,))
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone():
                db.execute('UPDATE issue_watches SET merged=1 WHERE task_id=?',(task_id,))
            text=f'PR #{pr} 已合并（由外部操作），但任务有尚未核对的新需求；请确认后再继续。'
            db.execute('INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (task['bot'],task['tenant'],message_id,task['root'],json.dumps({'text':text},ensure_ascii=False)))
            db.execute('COMMIT'); return True

    def mark_external_merged(self, task_id, pr, message_id, text):
        import json
        with self.connection() as db:
            db.execute('BEGIN IMMEDIATE')
            task=db.execute("SELECT * FROM tasks WHERE id=? AND state='waiting' AND pr=?",(task_id,pr)).fetchone()
            if not task:
                db.execute('COMMIT'); return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='issue_watches'").fetchone():
                if db.execute('SELECT 1 FROM issue_watches WHERE task_id=? AND history_recovery=1',(task_id,)).fetchone():
                    db.execute('COMMIT'); return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bot_connections'").fetchone():
                if db.execute('SELECT 1 FROM bot_connections WHERE bot=? AND online=0',(task['bot'],)).fetchone():
                    db.execute('COMMIT'); return False
            if db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='events'").fetchone():
                if db.execute("""SELECT 1 FROM events WHERE app=? AND tenant=? AND state IN ('pending','processing','reconcile')
                    AND json_extract(payload,'$.chat')=? AND json_extract(payload,'$.thread')=? LIMIT 1""",
                    (task['bot'],task['tenant'],task['chat'],task['thread'])).fetchone():
                    db.execute('COMMIT'); return False
            db.execute("UPDATE tasks SET state='merged' WHERE id=?",(task_id,))
            self._refresh_queued_issue(db,task['issue'].lower(),task_id)
            db.execute("INSERT OR IGNORE INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)",
                       (task['bot'],task['tenant'],message_id,task['root'],json.dumps({'text':text},ensure_ascii=False)))
            db.execute('COMMIT'); return True

    def may_merge(self, job_id):
        with self.connection() as db:
            row = db.execute('''SELECT jobs.revision AS jrev,tasks.revision AS trev,jobs.state AS js,
                                       tasks.state AS ts FROM jobs JOIN tasks ON tasks.id=jobs.task_id
                                       WHERE jobs.id=?''',(job_id,)).fetchone()
            return bool(row and row['jrev']==row['trev'] and row['js']=='running' and row['ts']=='running')


class Pipeline:
    def __init__(self, store, github, channel):
        self.store, self.github, self.channel = store, github, channel

    def start(self, request):
        task, created = self.store.begin(request)
        if not created:
            if task['state']=='creating': raise RuntimeError('issue creation outcome requires reconciliation')
            return task
        if not request.get('issue'):
            identity=json.dumps([request['channel'],request['bot'],request['tenant'],request['message']],ensure_ascii=False,separators=(',',':'))
            request_id=hashlib.sha256(identity.encode('utf-8')).hexdigest()[:32]
            if request.get('repository'):
                issue = self.github.create_issue(request['project'],request['text'],request['sender'],request_id,repository=request['repository'])
            else:
                issue = self.github.create_issue(request['project'],request['text'],request['sender'],request_id)
            self.store.attach_issue(task['id'],issue)
        return self.store.task(task['id'])

    def bind_thread(self, task_id, root, thread):
        self.store.bind(task_id, root, thread)

    def reply(self, task_id, message_id, sender, text, preserve_unknown=False):
        inserted = self.store.append_reply(task_id,message_id,sender,text,preserve_unknown=preserve_unknown)
        pending = {note['message_id']:note for note in self.store.pending_notes(task_id)}
        note = pending.get(message_id)
        if not inserted:
            if note: raise RuntimeError('comment delivery requires reconciliation')
            return False
        task = self.store.task(task_id)
        try:
            self.github.append_note(task['issue'],text,sender,task['project'])
        except Exception:
            self.store.note_state(task_id,message_id,'unknown')
            raise
        self.store.note_state(task_id,message_id,'sent')
        return True

    def spec_result(self, task_id, result, expected_revision):
        task = self.store.task(task_id)
        if not task or task['revision'] != expected_revision or task['state'] != 'spec':
            raise ValueError('spec context changed')
        if result.get('requester') and not task['requester']:
            try:
                self.store.set_requester_from_participant(task_id,result['requester'])
                task=self.store.task(task_id)
            except ValueError:
                pass  # The group can continue the discussion without a verified mention.
        if result['status']=='question':
            self.channel.reply(task,result['text'],f"spec-{task_id}-{task['revision']}")
        elif result['status']=='ready':
            self.store.ready(task_id,result['contract'],expected_revision)
            try:
                self.channel.reply(task,'需求分析完成，已进入开发队列。',f"spec-ready-{task_id}-{expected_revision}")
            except Exception as exc:
                import sys
                print(f'队列通知保存失败：{type(exc).__name__}',file=sys.stderr)
        elif result['status']=='blocked':
            self.channel.reply(task,result.get('reason','当前任务无法继续'),f"spec-blocked-{task_id}-{expected_revision}")
            with self.store.connection() as db:
                db.execute("UPDATE tasks SET state='blocked' WHERE id=? AND revision=?",(task_id,expected_revision))
        else:
            raise ValueError('invalid spec result')
