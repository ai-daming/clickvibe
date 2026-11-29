"""Durable scheduler occupancy and task duration counters (#192 correction).

Additive-only SQLite triggers over the existing Store tables. The slot
holder predicate mirrors Store._capacity_used exactly: a spec claim or job
holds a slot while state IN ('running','reconcile') AND holds_slot=1.

Slot holders get primary-key-independent durable keys
('<kind>:<task/job id>') mapped to one open stats_intervals row per actual
acquisition (SQLite random suffix in the interval id). Reuse after
release/restart opens a fresh interval instead of duplicating the old one,
and closing closes only that holder's open interval. No backfilled slots
for migrated holders that never recorded a start.

stats_task_durations is the exact union of ended machine_run/human_wait
intervals per task; triggers refresh tasks.running_seconds /
tasks.waiting_human_seconds from the view whenever an interval gains an
end. Open human waits close at the next evidenced stats_state_log
transition; a late-recorded wait is clipped to the first transition after
its start instead of spanning unknown time.
"""
import sqlite3
import sys

SCHEMA = '''
CREATE TABLE IF NOT EXISTS stats_slot_holders (
  holder TEXT PRIMARY KEY, interval_id TEXT NOT NULL UNIQUE,
  task_id INTEGER NOT NULL);
CREATE VIEW IF NOT EXISTS stats_task_durations AS
SELECT task_id, kind,
       SUM(MAX(0, ended_at - MAX(started_at, COALESCE(prior_end, started_at)))) AS total
FROM (
  SELECT task_id, kind, started_at, ended_at,
         MAX(ended_at) OVER (PARTITION BY task_id, kind
                             ORDER BY started_at, ended_at, id
                             ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS prior_end
  FROM stats_intervals
  WHERE kind IN ('machine_run','human_wait') AND ended_at IS NOT NULL)
GROUP BY task_id, kind;
'''

_DURATION_REFRESH = '''
  UPDATE tasks SET
    running_seconds=(SELECT total FROM stats_task_durations
                     WHERE task_id=NEW.task_id AND kind='machine_run'),
    waiting_human_seconds=(SELECT total FROM stats_task_durations
                           WHERE task_id=NEW.task_id AND kind='human_wait')
  WHERE id=NEW.task_id;
'''


def _slot_triggers(table, prefix, id_column):
    """Open/close triggers for one scheduler table; the holder key is the
    stable '<prefix>:<row id>' plus a per-acquisition random interval id.
    Acquisition happens either by INSERT of an active row (spec_claims) or
    by UPDATE into the active state (Store.claim flips queued jobs to
    running), so the shared open body fires on both, guarded to open only
    when the holder is genuinely new; staying active retains the interval."""
    key = f"'{prefix}:'||OLD.{id_column}"
    new_key = f"'{prefix}:'||NEW.{id_column}"
    clock = "(julianday('now')-2440587.5)*86400.0"
    open_body = f"""\
  INSERT INTO stats_slot_holders(holder,interval_id,task_id)
  VALUES({new_key},
         {new_key}||':'||lower(hex(randomblob(8))),NEW.task_id);
  INSERT INTO stats_intervals(id,task_id,kind,started_at,ended_at)
  VALUES((SELECT interval_id FROM stats_slot_holders
          WHERE holder={new_key}),
         NEW.task_id,'slot',{clock},NULL);"""
    close = (f"UPDATE stats_intervals SET ended_at=MAX(started_at,{clock}) "
             f"WHERE id=(SELECT interval_id FROM stats_slot_holders WHERE holder={key}) "
             f"AND ended_at IS NULL;\n"
             f"DELETE FROM stats_slot_holders WHERE holder={key};")
    return f'''
CREATE TRIGGER IF NOT EXISTS stats_slot_{prefix}_open AFTER INSERT ON {table}
WHEN NEW.state IN ('running','reconcile') AND NEW.holds_slot=1
BEGIN
  {open_body}
END;
CREATE TRIGGER IF NOT EXISTS stats_slot_{prefix}_open_update AFTER UPDATE OF state, holds_slot ON {table}
WHEN NEW.state IN ('running','reconcile') AND NEW.holds_slot=1
 AND NOT (OLD.state IN ('running','reconcile') AND OLD.holds_slot=1)
BEGIN
  {open_body}
END;
CREATE TRIGGER IF NOT EXISTS stats_slot_{prefix}_close AFTER UPDATE OF state, holds_slot ON {table}
WHEN (OLD.state IN ('running','reconcile') AND OLD.holds_slot=1)
 AND NOT (NEW.state IN ('running','reconcile') AND NEW.holds_slot=1)
BEGIN
  {close}
END;
CREATE TRIGGER IF NOT EXISTS stats_slot_{prefix}_delete AFTER DELETE ON {table}
BEGIN
  {close}
END;
'''


TRIGGERS = (
    # spec_claims: the claim INSERT is the acquisition (claimed before any
    # worker executes); release/finish/defer are deletions. The shared open
    # body also covers a later UPDATE into the active predicate.
    _slot_triggers('spec_claims', 'claim', 'task_id')
    # jobs: rows are created 'queued'; acquisition and release are state
    # transitions of the same row (retry re-queues close the slot).
    + _slot_triggers('jobs', 'job', 'id')
    + f'''
CREATE TRIGGER IF NOT EXISTS stats_wait_close AFTER INSERT ON stats_state_log
BEGIN
  UPDATE stats_intervals SET ended_at=NEW.occurred_at
  WHERE task_id=NEW.task_id AND kind='human_wait' AND ended_at IS NULL
    AND started_at<=NEW.occurred_at;
END;
CREATE TRIGGER IF NOT EXISTS stats_wait_clip AFTER INSERT ON stats_intervals
WHEN NEW.kind='human_wait' AND NEW.ended_at IS NULL AND EXISTS(
  SELECT 1 FROM stats_state_log WHERE task_id=NEW.task_id AND occurred_at>NEW.started_at)
BEGIN
  UPDATE stats_intervals SET ended_at=(
    SELECT MIN(occurred_at) FROM stats_state_log
    WHERE task_id=NEW.task_id AND occurred_at>NEW.started_at)
  WHERE id=NEW.id;
END;
CREATE TRIGGER IF NOT EXISTS stats_duration_insert AFTER INSERT ON stats_intervals
WHEN NEW.ended_at IS NOT NULL AND NEW.kind IN ('machine_run','human_wait')
BEGIN
  {_DURATION_REFRESH}
END;
CREATE TRIGGER IF NOT EXISTS stats_duration_update AFTER UPDATE OF ended_at ON stats_intervals
WHEN NEW.ended_at IS NOT NULL AND NEW.kind IN ('machine_run','human_wait')
BEGIN
  {_DURATION_REFRESH}
END;
''')


def ensure(db):
    """Idempotent additive migration; keeps every row of old databases."""
    try:
        db.executescript(SCHEMA)
        db.executescript(TRIGGERS)
    except sqlite3.Error as exc:
        print(f'stats: lifecycle migration failed: {exc}', file=sys.stderr)
