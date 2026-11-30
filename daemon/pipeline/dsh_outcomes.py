"""Durable Spec outcomes for DSH conversations.

Tasks routed through ``channel='dsh'`` have no Feishu thread to reply in, so
Spec feedback (questions, blocked reasons, ready notices, reconcile markers
and development progress) is persisted here for the control plane to read
instead of being sent to a messaging channel. Rows are deduplicated per
(task_id, revision, kind) so crash/restart recovery never adds a second copy.
"""
from datetime import datetime, timezone


class DshOutcomes:
    def __init__(self, store):
        self.store = store
        with store.connection() as db:
            db.execute('''CREATE TABLE IF NOT EXISTS dsh_spec_outcomes (
                id INTEGER PRIMARY KEY, task_id INTEGER NOT NULL, revision INTEGER NOT NULL,
                kind TEXT NOT NULL, text TEXT NOT NULL, created_at TEXT NOT NULL)''')
            db.execute('''CREATE UNIQUE INDEX IF NOT EXISTS dsh_outcomes_unique
                ON dsh_spec_outcomes(task_id,revision,kind)''')

    def record(self, task, kind, text):
        with self.store.connection() as db:
            db.execute('''INSERT OR IGNORE INTO dsh_spec_outcomes(task_id,revision,kind,text,created_at)
                VALUES(?,?,?,?,?)''',
                       (task['id'], task['revision'], kind, text,
                        datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')))

    def read(self, task_id=None):
        """All recorded outcomes in stable insertion order, optionally per task."""
        with self.store.connection() as db:
            if task_id is None:
                return [dict(row) for row in db.execute('SELECT * FROM dsh_spec_outcomes ORDER BY id')]
            return [dict(row) for row in db.execute(
                'SELECT * FROM dsh_spec_outcomes WHERE task_id=? ORDER BY id', (task_id,))]

    def awaiting_questions(self):
        """Latest question per task whose revision matches the task's current revision
        and whose state is still 'spec' (awaiting a human answer).

        A newer revision, or a task that moved on (queued/running/reconciled/blocked),
        hides the obsolete question from the control plane.
        """
        with self.store.connection() as db:
            return [dict(row) for row in db.execute('''
                SELECT o.* FROM dsh_spec_outcomes o
                WHERE o.kind='question' AND o.id IN
                    (SELECT max(id) FROM dsh_spec_outcomes WHERE task_id=o.task_id AND kind='question')
                  AND o.revision=(SELECT revision FROM tasks WHERE id=o.task_id)
                  AND (SELECT state FROM tasks WHERE id=o.task_id)='spec'
                ORDER BY o.id''')]
