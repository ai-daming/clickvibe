"""Durable observed task state: monotonic public revisions and update times.

The legacy ``tasks.revision`` only bumps when Spec re-analysis is queued, so a
pure status/progress change would otherwise be invisible to clients. This
module keeps one SQLite row per task with an observed signature (never
containing volatile timestamps); whenever the signature changes, the public
revision is incremented and a stable UTC observation time is recorded. Reads
happen inside the caller's explicit transaction so snapshot, detail and SSE
payloads all agree.
"""
from pipeline.api.events import utc_now


def task_signature(row, claim, job, question, progress, session=None, parent=None,
                   candidate=None, gate=None, review=None):
    """Deterministic signature of everything the control plane observes.
    The #199 dependency gate participates (deps/error/woken); ``review`` is
    the compact monotonic #198 review-report stamp (latest report id:version
    within the task scope) — arming/waking a gate or a new/repaired report
    bumps the public revision and wakes the #194 board via SSE."""
    return '|'.join(str(part) for part in (
        row['state'], row['revision'], row['issue'], row['repository'], row['pr'],
        row['binding_state'],
        claim and (claim.get('state'), claim.get('pid'), claim.get('process_marker')),
        job and (job.get('state'), job.get('pid'), job.get('process_marker'),
                 job.get('merge_in_progress')),
        question and question.get('id'),
        tuple((item['id'], item['finished']) for item in progress),
        session, parent,
        candidate and candidate.get('state'),
        gate and (gate['deps'], gate['error'], gate['woken']),
        review,
    ))


class TaskObservations:
    def __init__(self, store):
        self.store = store
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS api_task_observations (
                task_id INTEGER PRIMARY KEY, signature TEXT NOT NULL,
                public_revision INTEGER NOT NULL DEFAULT 1, observed_at TEXT NOT NULL)''')
            db.execute('''CREATE TABLE IF NOT EXISTS api_snapshot_seq (
                name TEXT PRIMARY KEY, value INTEGER NOT NULL)''')
            db.execute("INSERT OR IGNORE INTO api_snapshot_seq(name,value) VALUES('snapshot',0)")
            db.execute('''CREATE TABLE IF NOT EXISTS api_task_emissions (
                task_id INTEGER PRIMARY KEY, revision INTEGER NOT NULL,
                attention_signature TEXT NOT NULL)''')

    def observe(self, db, task_id, signature):
        """Update/observe inside the caller's transaction; returns (revision, ts)."""
        row = db.execute('SELECT * FROM api_task_observations WHERE task_id=?',
                         (task_id,)).fetchone()
        now = utc_now()
        if row is None:
            db.execute('''INSERT INTO api_task_observations
                (task_id,signature,public_revision,observed_at) VALUES(?,?,1,?)''',
                       (task_id, signature, now))
            return 1, now
        if row['signature'] == signature:
            return row['public_revision'], row['observed_at']
        db.execute('''UPDATE api_task_observations SET signature=?,public_revision=public_revision+1,
            observed_at=? WHERE task_id=?''', (signature, now, task_id))
        return row['public_revision'] + 1, now

    def peek(self, db, task_id):
        row = db.execute('SELECT public_revision,observed_at FROM api_task_observations WHERE task_id=?',
                         (task_id,)).fetchone()
        return (row['public_revision'], row['observed_at']) if row else (1, None)

    def next_snapshot_revision(self, db):
        db.execute('UPDATE api_snapshot_seq SET value=value+1 WHERE name=?', ('snapshot',))
        return db.execute("SELECT value FROM api_snapshot_seq WHERE name='snapshot'").fetchone()['value']

    def emission(self, db, task_id):
        """Previously published (revision, attention_signature) or None."""
        row = db.execute('SELECT revision,attention_signature FROM api_task_emissions WHERE task_id=?',
                         (task_id,)).fetchone()
        return (row['revision'], row['attention_signature']) if row else None

    def record_emission(self, db, task_id, revision, attention_signature):
        """Mark a published snapshot inside the same transaction as the event
        append, so restarts never reemit and a crash never loses the marker."""
        db.execute('''INSERT OR REPLACE INTO api_task_emissions
            (task_id,revision,attention_signature) VALUES(?,?,?)''',
                   (task_id, revision, attention_signature))
