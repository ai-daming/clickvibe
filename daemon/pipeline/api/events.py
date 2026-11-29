"""Durable append-only event store backing the SSE stream.

Events live in the same SQLite database as tasks, with monotonic ids that
survive restarts. A retention window keeps the most recent ``retention`` rows;
``boundary()`` exposes the oldest retained id so clients that reconnect with an
older cursor receive a ``resync`` frame instead of a silent gap.
"""
import json
import threading
from datetime import datetime, timezone

TS_FORMAT = '%Y-%m-%dT%H:%M:%SZ'


def utc_now():
    return datetime.now(timezone.utc).strftime(TS_FORMAT)


class EventBus:
    def __init__(self, store, retention=10000):
        self.store = store
        self.retention = retention
        self._cond = threading.Condition()
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS api_events (
                id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL,
                type TEXT NOT NULL, payload TEXT NOT NULL)''')

    def publish(self, event_type, payload):
        with self.store.connection() as db:
            event_id = self.insert(db, event_type, payload)
            self._prune(db)
        with self._cond:
            self._cond.notify_all()
        return event_id

    def insert(self, db, event_type, payload):
        """Append inside the caller's transaction (no commit here)."""
        cur = db.execute('INSERT INTO api_events(ts,type,payload) VALUES(?,?,?)',
                         (utc_now(), event_type, json.dumps(payload, ensure_ascii=False)))
        return cur.lastrowid

    def flush(self):
        """Prune retention and wake stream readers after a batch of inserts."""
        with self.store.connection() as db:
            self._prune(db)
        with self._cond:
            self._cond.notify_all()

    def _prune(self, db):
        db.execute('''DELETE FROM api_events WHERE id <=
            (SELECT max(id) FROM api_events) - ?''', (self.retention,))

    def boundary(self):
        """Oldest retained event id (clients below boundary-1 must resync)."""
        with self.store.connection() as db:
            row = db.execute('SELECT min(id) AS lo, max(id) AS hi FROM api_events').fetchone()
        if row is None or row['lo'] is None:
            return 0, 0
        return row['lo'], row['hi']

    def boundary_and_after(self, cursor, limit=500):
        """Events with id > cursor plus the retention boundary, read in one
        transaction so gap detection and replay agree."""
        with self.store.connection() as db:
            db.execute('BEGIN')
            try:
                row = db.execute('SELECT min(id) AS lo, max(id) AS hi FROM api_events').fetchone()
                lo = row['lo'] or 0
                hi = row['hi'] or 0
                frames = [self._frame(item) for item in db.execute(
                    'SELECT id,ts,type,payload FROM api_events WHERE id>? ORDER BY id LIMIT ?',
                    (cursor, limit)).fetchall()]
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
        return lo, hi, frames

    @staticmethod
    def _frame(row):
        return {'id': row['id'], 'ts': row['ts'], 'type': row['type'],
                'payload': json.loads(row['payload'])}

    def wait(self, timeout):
        """Block until a new event is published or the timeout elapses."""
        with self._cond:
            self._cond.wait(timeout)
