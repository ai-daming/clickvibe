"""Durable Wave-boundary steering claims (#197 P0.1).

The API-disabled Daemon normal job has no ``DshIntakeControl``, so nothing
else guarantees the ``steering_notes`` table exists. This module owns the
Wave side of steering end to end:

- ``SteeringStore`` is instantiated through a minimal Store-shaped adapter over
  the Wave sqlite path, so the table is created on first use exactly once and
  ``pending/claim/mark_applied`` semantics stay in one place.
- The claim for a wave is one ``BEGIN IMMEDIATE`` transaction: pending notes
  of the job's task move to ``in_wave`` AND the exact selection plus a
  wave-boundary marker (``note_id = 0``, present even for an empty note set)
  are persisted into ``wave_steering``. Notes arriving mid-wave therefore
  belong to the NEXT wave — including on retry of a failed wave.
- Finalization marks ONLY the exact claimed IDs, filtered by task so a note
  can never be applied on behalf of the wrong job.
"""
import os
import sqlite3
from contextlib import closing, contextmanager

from pipeline.steering import SteeringStore


class StoreAdapter:
    """Minimal Store over the Wave sqlite path (connection() context)."""

    def __init__(self, path):
        self.path = str(path)

    @contextmanager
    def connection(self):
        db = sqlite3.connect(self.path, timeout=10, isolation_level=None)
        db.row_factory = sqlite3.Row
        try:
            yield db
        finally:
            db.close()


class WaveSteering:
    def __init__(self, db_path, job_id=None):
        self.db_path = str(db_path)
        self.job_id = job_id
        # Creating SteeringStore here guarantees steering_notes exists even
        # when the Control API (DshIntakeControl) never ran.
        self.notes = SteeringStore(StoreAdapter(self.db_path))

    def _job(self):
        return self.job_id or os.environ.get('PIPELINE_GUARD_JOB')

    def _task_id(self, db):
        job = self._job()
        if not job:
            return None
        row = db.execute('SELECT task_id FROM jobs WHERE id=?', (int(job),)).fetchone()
        return row['task_id'] if row else None

    def claim_for_wave(self, run_id, wave):
        """Atomically claim this wave's steering notes and persist the exact
        selection + boundary marker; returns the claimed note IDs."""
        with closing(sqlite3.connect(self.db_path, timeout=10,
                                     isolation_level=None)) as db:
            db.row_factory = sqlite3.Row
            db.execute('BEGIN IMMEDIATE')
            try:
                claimed = []
                task_id = self._task_id(db)
                if task_id is not None:
                    # Single source of truth for pending/claim semantics.
                    for row in self.notes.pending(task_id, 'steering', db=db):
                        if self.notes.claim(row['id'], db=db):
                            claimed.append(row['id'])
                db.execute("INSERT OR IGNORE INTO wave_steering"
                           "(run_id,wave,note_id,state) VALUES(?,?,0,'claimed')",
                           (run_id, wave))
                for note_id in claimed:
                    db.execute("INSERT OR IGNORE INTO wave_steering"
                               "(run_id,wave,note_id,state) VALUES(?,?,?,'claimed')",
                               (run_id, wave, note_id))
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
        return claimed

    def load(self, note_ids):
        """The exact claimed notes (oldest first); IDs only ever come from the
        persisted wave_steering selection."""
        if not note_ids:
            return []
        marks = ','.join('?' * len(note_ids))
        with closing(sqlite3.connect(self.db_path)) as db:
            db.row_factory = sqlite3.Row
            return [dict(row) for row in db.execute(
                f'SELECT id,kind,text FROM steering_notes WHERE id IN ({marks}) '
                'ORDER BY id', note_ids)]

    def finalize(self, wave, notes):
        """Mark ONLY the exact note IDs this wave consumed, task-scoped."""
        ids = [note['id'] for note in notes]
        if not ids:
            return
        with closing(sqlite3.connect(self.db_path, isolation_level=None)) as db:
            db.row_factory = sqlite3.Row
            db.execute('BEGIN IMMEDIATE')
            try:
                task_id = self._task_id(db)
                for note_id in ids:
                    self.notes.mark_applied(note_id, wave, db=db, task_id=task_id)
                db.execute('COMMIT')
            except Exception:
                db.execute('ROLLBACK')
                raise
