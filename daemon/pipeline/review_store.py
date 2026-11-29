"""Common durable review report store (#198; shared by Wave gate and the
final PR reviewer).

One SQLite table (lazily created by the write path, same DB as tasks/jobs)
with the frozen schema: ``id, task_id, job_id, run_id, scope, wave, pr,
round, base, head, contract, task_revision, verdict, data, markdown,
updated_at``. Every round/attempt is APPENDED (history is never
overwritten); a repair updates the LATEST row of its scope in place (the
history id stays the anchor). Indexed task lookup and the latest persisted
revision signature give the Task-level API (Part B) its read paths without
new endpoints here.
"""
import json
import sqlite3
from contextlib import closing
from datetime import datetime, timezone

SCHEMA = '''
CREATE TABLE IF NOT EXISTS review_reports (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id INTEGER, job_id INTEGER, run_id INTEGER,
    scope TEXT NOT NULL, wave INTEGER, pr INTEGER,
    round INTEGER NOT NULL, base TEXT NOT NULL, head TEXT NOT NULL,
    contract TEXT NOT NULL, task_revision INTEGER,
    verdict TEXT, data TEXT, markdown TEXT, updated_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_review_reports_task
    ON review_reports(task_id, id);
CREATE INDEX IF NOT EXISTS idx_review_reports_scope
    ON review_reports(run_id, scope, wave, round);
'''


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%S.%fZ')


class ReviewReportStore:
    """Append/update store; schema is created lazily on first write."""

    def __init__(self, db_path, busy_timeout_ms=2000):
        self.path = str(db_path)
        self.busy_timeout_ms = busy_timeout_ms
        self._schema_ready = False

    def _connect(self):
        db = sqlite3.connect(self.path, timeout=self.busy_timeout_ms / 1000,
                             isolation_level=None)
        db.row_factory = sqlite3.Row
        db.execute(f'PRAGMA busy_timeout={self.busy_timeout_ms}')
        if not self._schema_ready:
            db.executescript(SCHEMA)
            self._migrate_task_revision(db)
            self._schema_ready = True
        return db

    def _migrate_task_revision(self, db):
        """task_revision is INTEGER in the authoritative schema; a stale TEXT
        table (pre-fix draft) is rebuilt once so fresh and old DBs agree."""
        info = db.execute('PRAGMA table_info(review_reports)').fetchall()
        if not any(c['name'] == 'task_revision' and
                   'INT' not in (c['type'] or '').upper() for c in info):
            return
        db.executescript('ALTER TABLE review_reports RENAME TO review_reports_old;')
        db.executescript(SCHEMA)
        db.execute('''INSERT INTO review_reports
            (task_id,job_id,run_id,scope,wave,pr,round,base,head,
             contract,task_revision,verdict,data,markdown,updated_at)
            SELECT task_id,job_id,run_id,scope,wave,pr,round,base,head,
                   contract,CAST(task_revision AS INTEGER),verdict,
                   data,markdown,updated_at FROM review_reports_old''')
        db.execute('DROP TABLE review_reports_old')

    # -- writes ---------------------------------------------------------------

    def record(self, scope, round, base, head, contract, task_id=None,
               job_id=None, run_id=None, wave=None, pr=None,
               task_revision=None, verdict=None, data=None, markdown=None):
        """Append one review attempt (history row; never overwritten)."""
        with closing(self._connect()) as db:
            cur = db.execute('''INSERT INTO review_reports
                (task_id,job_id,run_id,scope,wave,pr,round,base,head,contract,
                 task_revision,verdict,data,markdown,updated_at)
                VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)''',
                            (task_id, job_id, run_id, scope, wave, pr, round,
                             base, head, contract, task_revision, verdict,
                             json.dumps(data, ensure_ascii=False)
                             if data is not None else None,
                             markdown, utc_now()))
            return cur.lastrowid

    def attach_repair(self, run_id, wave, repair, scope='wave'):
        """Update the LATEST history row of this scope with the repair
        actions (the row id itself is the stable history anchor). ``wave IS ?``
        matches both integer wave scopes and the NULL PR scope."""
        with closing(self._connect()) as db:
            row = db.execute('SELECT id, data FROM review_reports WHERE '
                             'run_id=? AND scope=? AND wave IS ? '
                             'ORDER BY id DESC LIMIT 1',
                             (run_id, scope, wave)).fetchone()
            if row is None:
                return None
            try:
                data = json.loads(row['data'] or '{}')
            except ValueError:
                data = {}
            data['hotfix'] = repair
            db.execute('UPDATE review_reports SET data=?, updated_at=? '
                       'WHERE id=?',
                       (json.dumps(data, ensure_ascii=False), utc_now(),
                        row['id']))
            return row['id']

    # -- reads ----------------------------------------------------------------

    def attempts(self, run_id, wave, scope='wave'):
        """Persisted review-call count for this exact scope (the round
        counter; never derived from files). ``wave IS ?`` counts the NULL
        PR scope as well."""
        with closing(self._connect()) as db:
            row = db.execute('SELECT COUNT(*) AS n FROM review_reports '
                             'WHERE run_id=? AND scope=? AND wave IS ?',
                             (run_id, scope, wave)).fetchone()
        return row['n'] if row else 0

    def latest(self, run_id, wave, scope='wave'):
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM review_reports WHERE run_id=? '
                             'AND scope=? AND wave IS ? ORDER BY id DESC '
                             'LIMIT 1',
                             (run_id, scope, wave)).fetchone()
        return dict(row) if row else None

    def latest_for_task(self, task_id):
        """Indexed task-level lookup for the API (Part B)."""
        if task_id is None:
            return None
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM review_reports WHERE task_id=? '
                             'ORDER BY id DESC LIMIT 1', (task_id,)).fetchone()
        return dict(row) if row else None

    def revision_signature(self, task_id):
        """Latest persisted revision signature for this task: the exact
        (id, run, scope, wave/pr, round, base, head, contract, revision,
        verdict) tuple the API compares against live state."""
        row = self.latest_for_task(task_id)
        if not row:
            return None
        return {'report_id': row['id'], 'run_id': row['run_id'],
                'scope': row['scope'], 'wave': row['wave'], 'pr': row['pr'],
                'round': row['round'], 'base': row['base'], 'head': row['head'],
                'contract': row['contract'],
                'task_revision': row['task_revision'],
                'verdict': row['verdict'], 'updated_at': row['updated_at']}
