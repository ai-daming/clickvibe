"""Durable inbound events and single-host development queue."""
import json
from contextlib import contextmanager
import sqlite3
import time


class Store:
    def __init__(self, path):
        self.path = str(path)
        with self.connect() as db:
            db.executescript('''
                PRAGMA journal_mode=WAL;
                CREATE TABLE IF NOT EXISTS events (
                    app TEXT NOT NULL, tenant TEXT NOT NULL, event_id TEXT NOT NULL,
                    payload TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', worker TEXT, error_type TEXT,
                    PRIMARY KEY(app, tenant, event_id));
                CREATE TABLE IF NOT EXISTS outbox (
                    app TEXT NOT NULL, tenant TEXT NOT NULL, id TEXT NOT NULL,
                    root TEXT NOT NULL, payload TEXT NOT NULL,
                    state TEXT NOT NULL DEFAULT 'pending', remote_id TEXT, worker TEXT, first_attempt REAL, next_attempt REAL NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0,
                    PRIMARY KEY(app,tenant,id));
                CREATE TABLE IF NOT EXISTS reactions (
                    app TEXT NOT NULL, tenant TEXT NOT NULL, message_id TEXT NOT NULL,
                    role TEXT NOT NULL, desired TEXT, applied TEXT, reaction_id TEXT,
                    state TEXT NOT NULL DEFAULT 'ready', PRIMARY KEY(app,tenant,message_id));
            ''')
            if 'next_attempt' not in {row['name'] for row in db.execute('PRAGMA table_info(events)')}:
                db.execute('ALTER TABLE events ADD COLUMN next_attempt REAL NOT NULL DEFAULT 0')

    @contextmanager
    def connect(self):
        db = sqlite3.connect(self.path, timeout=10, isolation_level=None)
        db.row_factory = sqlite3.Row
        db.execute('PRAGMA busy_timeout=10000')
        try:
            yield db
        finally:
            db.close()

    def receive_event(self, app, tenant, event_id, payload):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            cur = db.execute('INSERT OR IGNORE INTO events(app,tenant,event_id,payload) VALUES(?,?,?,?)',
                             (app, tenant, event_id, json.dumps(payload, ensure_ascii=False)))
            db.execute('COMMIT')
            return cur.rowcount == 1

    def bound_thread(self,app,tenant,chat,thread):
        if not thread: return False
        with self.connect() as db:
            for table in ('tasks','intakes'):
                exists=db.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?",(table,)).fetchone()
                if exists and db.execute(f'SELECT 1 FROM {table} WHERE bot=? AND tenant=? AND chat=? AND thread=?',
                                         (app,tenant,chat,thread)).fetchone():
                    return True
            return False

    def retry_event(self, app, tenant, event_id):
        with self.connect() as db:
            cur=db.execute("UPDATE events SET state='pending',worker=NULL,error_type=NULL,next_attempt=0 WHERE app=? AND tenant=? AND event_id=? AND state='reconcile'",
                           (app,tenant,event_id))
            if cur.rowcount!=1: raise ValueError('event is not awaiting reconciliation')

    def retry_uncertain_message(self, app, tenant, message_id):
        with self.connect() as db:
            cur=db.execute("UPDATE outbox SET state='pending',worker=NULL,first_attempt=NULL,next_attempt=0,attempts=0 WHERE app=? AND tenant=? AND id=? AND state='reconcile'",
                           (app,tenant,message_id))
            if cur.rowcount!=1: raise ValueError('message is not awaiting reconciliation')

    def pending_events(self):
        with self.connect() as db:
            rows = db.execute("SELECT * FROM events WHERE state='pending' ORDER BY rowid").fetchall()
            return [{**dict(row), 'payload':json.loads(row['payload'])} for row in rows]

    def claim_event(self, worker, now=None):
        now=time.time() if now is None else now
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row = db.execute("""SELECT e.* FROM events e WHERE e.state='pending' AND e.next_attempt<=?
                AND (json_extract(e.payload,'$.thread') IS NULL OR NOT EXISTS (
                  SELECT 1 FROM events earlier WHERE earlier.rowid<e.rowid AND earlier.app=e.app AND earlier.tenant=e.tenant
                    AND earlier.state IN ('pending','processing','reconcile')
                    AND json_extract(earlier.payload,'$.chat')=json_extract(e.payload,'$.chat')
                    AND json_extract(earlier.payload,'$.thread')=json_extract(e.payload,'$.thread')))
                ORDER BY e.rowid LIMIT 1""",(now,)).fetchone()
            if row:
                db.execute("UPDATE events SET state='processing',worker=? WHERE app=? AND tenant=? AND event_id=?",
                           (worker,row['app'],row['tenant'],row['event_id']))
            db.execute('COMMIT')
            return {**dict(row),'payload':json.loads(row['payload'])} if row else None

    def finish_event(self, app, tenant, event_id, worker, state, error_type=None, next_attempt=0):
        if state not in ('done','reconcile','pending'): raise ValueError('invalid event outcome')
        with self.connect() as db:
            cur = db.execute("UPDATE events SET state=?,worker=NULL,error_type=?,next_attempt=? WHERE app=? AND tenant=? AND event_id=? AND worker=? AND state='processing'",
                             (state,error_type,next_attempt,app,tenant,event_id,worker))
            if cur.rowcount != 1: raise ValueError('event is not held by worker')

    def recover_event_claims(self, live_workers, retry_safe=False):
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            rows=db.execute("SELECT app,tenant,event_id,worker FROM events WHERE state='processing'").fetchall()
            for row in rows:
                if row['worker'] not in live_workers:
                    db.execute("UPDATE events SET state=?,worker=NULL,next_attempt=0 WHERE app=? AND tenant=? AND event_id=?",
                               ('pending' if retry_safe else 'reconcile',row['app'],row['tenant'],row['event_id']))
            db.execute('COMMIT')

    def reconciling_events(self):
        with self.connect() as db:
            return [dict(row) for row in db.execute("SELECT * FROM events WHERE state='reconcile'")]

    def queue_message(self, app, tenant, message_id, root, payload):
        encoded=json.dumps(payload,ensure_ascii=False,sort_keys=True)
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute('SELECT root,payload FROM outbox WHERE app=? AND tenant=? AND id=?',
                           (app,tenant,message_id)).fetchone()
            if row:
                if row['root'] != root or json.loads(row['payload']) != payload:
                    db.execute('ROLLBACK'); raise ValueError('delivery key conflicts with earlier message')
                db.execute('COMMIT'); return False
            db.execute('INSERT INTO outbox(app,tenant,id,root,payload) VALUES(?,?,?,?,?)',
                       (app,tenant,message_id,root,encoded))
            db.execute('COMMIT'); return True

    def claim_message(self, worker, now=None):
        now=time.time() if now is None else now
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            row=db.execute("SELECT * FROM outbox WHERE state='pending' AND next_attempt<=? ORDER BY rowid LIMIT 1",(now,)).fetchone()
            if row:
                db.execute("UPDATE outbox SET state='sending',worker=?,first_attempt=coalesce(first_attempt,?),attempts=attempts+1 WHERE app=? AND tenant=? AND id=?",
                           (worker,now,row['app'],row['tenant'],row['id']))
                row=db.execute('SELECT * FROM outbox WHERE app=? AND tenant=? AND id=?',(row['app'],row['tenant'],row['id'])).fetchone()
            db.execute('COMMIT')
            return {**dict(row),'payload':json.loads(row['payload'])} if row else None

    def finish_message(self, app, tenant, ident, worker, state, remote_id=None):
        if state not in ('sent','reconcile'): raise ValueError('invalid delivery outcome')
        with self.connect() as db:
            cur=db.execute("UPDATE outbox SET state=?,remote_id=? WHERE app=? AND tenant=? AND id=? AND worker=? AND state='sending'",
                           (state,remote_id,app,tenant,ident,worker))
            if cur.rowcount != 1: raise ValueError('message is not held by worker')

    def retry_message(self, app, tenant, ident, worker, next_attempt):
        with self.connect() as db:
            cur=db.execute("UPDATE outbox SET state='pending',worker=NULL,next_attempt=? WHERE app=? AND tenant=? AND id=? AND worker=? AND state='sending'",
                           (next_attempt,app,tenant,ident,worker))
            if cur.rowcount != 1: raise ValueError('message is not held by worker')

    def recover_message_claims(self, live_workers, retry_window=0, now=None):
        now=time.time() if now is None else now
        with self.connect() as db:
            db.execute('BEGIN IMMEDIATE')
            rows=db.execute("SELECT app,tenant,id,worker,first_attempt FROM outbox WHERE state='sending'").fetchall()
            for row in rows:
                if row['worker'] not in live_workers:
                    safe=retry_window and row['first_attempt'] is not None and now-row['first_attempt'] < retry_window
                    state='pending' if safe else 'reconcile'
                    db.execute("UPDATE outbox SET state=?,worker=NULL,next_attempt=? WHERE app=? AND tenant=? AND id=?",
                               (state,now,row['app'],row['tenant'],row['id']))
            db.execute('COMMIT')

    def reconciling_messages(self):
        with self.connect() as db:
            return [dict(row) for row in db.execute("SELECT * FROM outbox WHERE state='reconcile'")]

    def pending_messages(self):
        with self.connect() as db:
            return [dict(row) for row in db.execute("SELECT * FROM outbox WHERE state='pending' ORDER BY rowid")]

    def mark_message_sent(self, app, tenant, message_id, remote_id):
        with self.connect() as db:
            db.execute("UPDATE outbox SET state='sent',remote_id=? WHERE app=? AND tenant=? AND id=?",
                       (remote_id, app, tenant, message_id))
