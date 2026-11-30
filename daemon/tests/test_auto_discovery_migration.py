import sqlite3
import tempfile
import unittest
from contextlib import closing
from pathlib import Path
from pipeline.core import Store
from pipeline.issue_watch import IssueWatch
from pipeline.task_history import TaskHistory


class MigrationTest(unittest.TestCase):
    def test_old_database_preserves_queued_job_and_can_recover_history(self):
        with tempfile.TemporaryDirectory() as tmp:
            path=Path(tmp)/'db'
            with closing(sqlite3.connect(path)) as db:
                db.executescript('''
                CREATE TABLE tasks(id INTEGER PRIMARY KEY, channel TEXT NOT NULL,bot TEXT NOT NULL,tenant TEXT NOT NULL,
                  chat TEXT NOT NULL,request_message TEXT NOT NULL,requester TEXT NOT NULL,initiator TEXT NOT NULL,
                  project TEXT NOT NULL,request_text TEXT NOT NULL,issue TEXT,repository TEXT,root TEXT,thread TEXT,
                  binding_state TEXT NOT NULL DEFAULT 'unbound',state TEXT NOT NULL,revision INTEGER NOT NULL DEFAULT 1,
                  analyzed_revision INTEGER NOT NULL DEFAULT 0,contract TEXT,pr TEXT,UNIQUE(channel,bot,tenant,request_message));
                CREATE TABLE jobs(id INTEGER PRIMARY KEY,task_id INTEGER NOT NULL,issue TEXT NOT NULL,revision INTEGER NOT NULL,
                  state TEXT NOT NULL,worker TEXT,pid INTEGER,process_marker TEXT,event_path TEXT,log_path TEXT);
                CREATE TABLE spec_claims(task_id INTEGER PRIMARY KEY,worker TEXT NOT NULL,revision INTEGER NOT NULL,pid INTEGER,
                  process_marker TEXT,event_path TEXT,log_path TEXT,state TEXT NOT NULL DEFAULT 'running');
                INSERT INTO tasks(channel,bot,tenant,chat,request_message,requester,initiator,project,request_text,issue,root,thread,state,revision,contract)
                  VALUES('feishu','b','t','g','m','u','u','p','历史需求','a/r#1','root','thread','queued',1,'契约');
                INSERT INTO jobs(task_id,issue,revision,state) VALUES(1,'a/r#1',1,'queued');
                ''')
                db.commit()
            store=Store(path)
            watch=IssueWatch(store,object(),{'p':{'identity':'dev'}})
            history=TaskHistory(store,read=lambda task:[])
            history.prepare(bot='b',hold=True)
            self.assertIsNone(store.claim('worker',2))
            history.connected('b')
            # The runtime normally creates the event/outbox tables before recovery.
            from pipeline.store import Store as Events
            Events(path)
            self.assertTrue(history.recover_one(1))
            self.assertEqual(store.claim('worker',2)['task_id'],1)
            self.assertEqual(store.task(1)['request_text'],'历史需求')
            self.assertEqual(watch.check(1),'untracked')
