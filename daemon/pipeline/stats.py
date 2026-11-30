"""Stage/usage measurement and GET /api/v1/stats aggregation (#192).

Standalone, additive module usable with or without the HTTP control API.
Everything is best-effort: recording never changes delivery results (errors
go to stderr), and aggregation never invents values lacking evidence —
pre-migration rows with NULL timestamps stay out of the statistics.

Evidence sources
- stats_state_log: exact task state transitions (queued/merged/failed/
  cancelled/blocked/...) captured by additive SQLite triggers on tasks.state;
  merges are therefore verified daemon state, not shell emits.
- stats_stage_events: run.sh stage transitions and per-call model usage,
  deduplicated by a stable key derived from the durable run event file and
  line position (replays dedupe; distinct attempts persist distinctly).
- stats_intervals: half-open machine/human-wait intervals plus durable
  scheduler slot occupancy (stats_lifecycle triggers) with real
  timestamps; open intervals are closed by the next evidenced transition or
  clipped to the query window. Overlapping spans are unioned per task (slot
  per distinct issue, as the scheduler counts), never double counted.
"""
import hashlib
import json
import math
import sqlite3
import sys
import time
from datetime import datetime, timedelta, timezone

from pipeline.stats_lifecycle import ensure as ensure_lifecycle

USAGE_ROLE_BY_STAGE = {
    'spec': 'orchestrator', 'conversation': 'intake',
    'coding': 'worker', 'review': 'reviewer',
}

BLOCKED_REASONS = {
    ('spec', 'waiting'): 'spec_question',
    ('spec', 'blocked'): 'spec_blocked',
    ('spec', 'retryable'): 'spec_retryable',
    ('review', 'CHANGES_REQUIRED'): 'review_failed',
    ('review', 'WAIT'): 'review_wait',
    ('review', 'MISSING'): 'review_uncertain',
    ('review', 'BASE_MOVED'): 'review_uncertain',
    ('review', 'HEAD_MOVED'): 'review_uncertain',
}
STATE_REASONS = {'blocked': 'blocked', 'awaiting_reply': 'awaiting_reply',
                 'waiting_dependency': 'waiting_dependency'}

# Repo of a task: explicit repository, else the owner/repo prefix of issue.
_REPO_EXPR = ("lower(coalesce(nullif(tasks.repository,''),"
              "CASE WHEN instr(tasks.issue,'#')>0 THEN substr(tasks.issue,1,instr(tasks.issue,'#')-1)"
              "ELSE coalesce(tasks.issue,'') END))")

SCHEMA = '''
CREATE TABLE IF NOT EXISTS stats_stage_events (
  id TEXT PRIMARY KEY, task_id INTEGER NOT NULL, stage TEXT NOT NULL,
  status TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '', occurred_at REAL NOT NULL);
CREATE INDEX IF NOT EXISTS stats_stage_time ON stats_stage_events(occurred_at);
CREATE TABLE IF NOT EXISTS stats_usage_events (
  id TEXT PRIMARY KEY, task_id INTEGER NOT NULL, role TEXT NOT NULL,
  backend TEXT, model TEXT, input_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0, cache_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL, cost_known INTEGER NOT NULL DEFAULT 0, occurred_at REAL NOT NULL);
CREATE INDEX IF NOT EXISTS stats_usage_time ON stats_usage_events(occurred_at);
CREATE TABLE IF NOT EXISTS stats_intervals (
  id TEXT PRIMARY KEY, task_id INTEGER NOT NULL, kind TEXT NOT NULL,
  started_at REAL NOT NULL, ended_at REAL);
CREATE INDEX IF NOT EXISTS stats_intervals_task ON stats_intervals(task_id, kind);
CREATE TABLE IF NOT EXISTS stats_state_log (
  task_id INTEGER NOT NULL, state TEXT NOT NULL, revision INTEGER NOT NULL,
  occurred_at REAL NOT NULL, PRIMARY KEY(task_id, state, revision, occurred_at));
CREATE INDEX IF NOT EXISTS stats_state_time ON stats_state_log(occurred_at);
CREATE TABLE IF NOT EXISTS stats_capacity_log (
  occurred_at REAL PRIMARY KEY, capacity INTEGER NOT NULL);
'''

TRIGGERS = '''
CREATE TRIGGER IF NOT EXISTS stats_state_insert AFTER INSERT ON tasks
BEGIN
  INSERT OR IGNORE INTO stats_state_log(task_id,state,revision,occurred_at)
  VALUES(NEW.id,NEW.state,NEW.revision,strftime('%s','now')+0.0);
END;
CREATE TRIGGER IF NOT EXISTS stats_state_update AFTER UPDATE OF state, revision ON tasks
WHEN NEW.state!=OLD.state OR NEW.revision!=OLD.revision
BEGIN
  INSERT OR IGNORE INTO stats_state_log(task_id,state,revision,occurred_at)
  VALUES(NEW.id,NEW.state,NEW.revision,strftime('%s','now')+0.0);
END;
'''

TASK_COLUMNS = ('intake_started_at', 'promoted_at', 'merged_at',
                'waiting_human_seconds', 'running_seconds')


def ensure_schema(db):
    """Idempotent additive migration; old databases keep every row."""
    columns = {row['name'] for row in db.execute('PRAGMA table_info(tasks)')}
    for name in TASK_COLUMNS:
        if name not in columns:
            db.execute(f'ALTER TABLE tasks ADD COLUMN {name} REAL')
    db.executescript(SCHEMA)
    db.executescript(TRIGGERS)
    # Durable scheduler slot triggers + task duration counters (#192).
    ensure_lifecycle(db)


def _digest(*parts):
    return hashlib.sha256(json.dumps(parts, ensure_ascii=False).encode()).hexdigest()[:40]


def _clean_detail(detail):
    """Keep only evidence that carries meaning for metrics (round/PR numbers);
    never persist prompts or artifact paths."""
    text = str(detail)
    return text if text.isdigit() else ''


def _finite_nonneg(value):
    return (isinstance(value, (int, float)) and not isinstance(value, bool)
            and math.isfinite(value) and value >= 0)


def classify_cost(usage):
    """(cost_usd, cost_known) from a Pi usage object.

    Positive cost.total is known; provider-confirmed zero is known zero; an
    explicit cost_usd (including 0) is known; a bare legacy total=0 without
    totalFromProvider stays unknown. Never synthesized.
    """
    cost = usage.get('cost') if isinstance(usage.get('cost'), dict) else {}
    total = cost.get('total')
    provider = cost.get('totalFromProvider')
    if _finite_nonneg(total) and total > 0:
        return float(total), True
    if total == 0 and provider is True:
        return 0.0, True
    explicit = usage.get('cost_usd')
    if _finite_nonneg(explicit):
        return float(explicit), True
    return None, False


class StatsRecorder:
    """Persist measurement events; never raises, never double counts."""

    def __init__(self, store):
        self.store = store

    def _write(self, sql, params):
        try:
            with self.store.connection() as db:
                db.execute(sql, params)
        except sqlite3.Error as exc:
            print(f'stats: record failed: {exc}', file=sys.stderr)

    def task_id_for_job(self, job_id):
        try:
            with self.store.connection() as db:
                row = db.execute('SELECT task_id FROM jobs WHERE id=?', (job_id,)).fetchone()
                return row['task_id'] if row else None
        except sqlite3.Error:
            return None

    def observe_capacity(self, capacity, occurred_at=None):
        """Capacity observation for real slot-utilization windows (app startup
        and any later workers change); no synthetic history is produced."""
        occurred_at = occurred_at if occurred_at is not None else time.time()
        self._write('INSERT OR IGNORE INTO stats_capacity_log(occurred_at,capacity) VALUES(?,?)',
                    (occurred_at, max(1, int(capacity))))

    def stage(self, task_id, stage, status, detail='', occurred_at=None, event_id=None):
        occurred_at = occurred_at if occurred_at is not None else time.time()
        event_id = event_id or _digest('stage', task_id, stage, status, _clean_detail(detail))
        self._write('INSERT OR IGNORE INTO stats_stage_events(id,task_id,stage,status,detail,occurred_at) VALUES(?,?,?,?,?,?)',
                    (event_id, task_id, stage, status, _clean_detail(detail), occurred_at))

    def usage(self, task_id, role, backend=None, model=None, input_tokens=0, output_tokens=0,
              cache_tokens=0, cost_usd=None, cost_known=False, occurred_at=None, event_id=None):
        """cost_usd=None + cost_known=False means price unknown; explicit 0 is a known zero."""
        occurred_at = occurred_at if occurred_at is not None else time.time()
        values = (input_tokens, output_tokens, cache_tokens)
        if not all(_finite_nonneg(v) for v in values):
            print('stats: dropped usage event with invalid token quantities', file=sys.stderr)
            return
        event_id = event_id or _digest('usage', task_id, role, model, *values)
        self._write('''INSERT OR IGNORE INTO stats_usage_events
            (id,task_id,role,backend,model,input_tokens,output_tokens,cache_tokens,cost_usd,cost_known,occurred_at)
            VALUES(?,?,?,?,?,?,?,?,?,?,?)''',
                    (event_id, task_id, role, backend, model, int(input_tokens), int(output_tokens),
                     int(cache_tokens), cost_usd, 1 if cost_known else 0, occurred_at))

    def interval(self, task_id, kind, started_at, ended_at=None, event_id=None):
        event_id = event_id or _digest('interval', task_id, kind, started_at)
        self._write('INSERT OR IGNORE INTO stats_intervals(id,task_id,kind,started_at,ended_at) VALUES(?,?,?,?,?)',
                    (event_id, task_id, kind, started_at, ended_at))

    def close_intervals(self, task_id, kind, ended_at):
        """Close open intervals of a kind at an evidenced transition time."""
        try:
            with self.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                rows = db.execute('SELECT id,started_at FROM stats_intervals WHERE task_id=? AND kind=? AND ended_at IS NULL',
                                  (task_id, kind)).fetchall()
                for row in rows:
                    db.execute('UPDATE stats_intervals SET ended_at=? WHERE id=?', (ended_at, row['id']))
                db.execute('COMMIT')
        except sqlite3.Error as exc:
            print(f'stats: close_intervals failed: {exc}', file=sys.stderr)

    def mark_task_time(self, task_id, column, value=None):
        if column not in TASK_COLUMNS:
            return
        value = value if value is not None else time.time()
        self._write(f'UPDATE tasks SET {column}=coalesce({column},?) WHERE id=?', (value, task_id))

    @staticmethod
    def _event_time(record, occurred_at):
        ts = record.get('ts')
        return ts if _finite_nonneg(ts) and ts > 0 else occurred_at

    def observe_spec(self, task_id, records, occurred_at=None, source=None):
        """Spec events: spec transitions plus run.sh usage events (stage='usage')."""
        occurred_at = occurred_at if occurred_at is not None else time.time()
        for index, record in enumerate(records):
            event_id = _digest('spec', source or task_id, index, record.get('stage'), record.get('status'))
            stage, status, detail = record.get('stage'), record.get('status'), record.get('detail', '')
            at = self._event_time(record, occurred_at)
            if stage == 'usage':
                self._observe_usage_record(task_id, status, detail, at, event_id)
            elif stage == 'spec':
                self.stage(task_id, 'spec', status, detail, event_id=event_id, occurred_at=at)
                if status in ('waiting', 'blocked'):
                    self.interval(task_id, 'human_wait', at,
                                  event_id=_digest('wait', source or task_id, index, at))

    def observe_loop(self, task_id, records, occurred_at=None, source=None, job_id=None):
        """Loop events: coding/review/merge transitions, usage events; persists
        evidence before the temporary event file disappears."""
        if task_id is None and job_id is not None:
            task_id = self.task_id_for_job(job_id)
        if task_id is None:
            return
        occurred_at = occurred_at if occurred_at is not None else time.time()
        for index, record in enumerate(records):
            event_id = _digest('loop', source or task_id, index, record.get('stage'), record.get('status'))
            stage, status, detail = record.get('stage'), record.get('status'), record.get('detail', '')
            at = self._event_time(record, occurred_at)
            if stage in ('coding', 'review'):
                self.stage(task_id, stage, status, detail, event_id=event_id, occurred_at=at)
                if status == 'started':
                    self.interval(task_id, 'machine_run', at,
                                  event_id=_digest('run', source or task_id, index, at))
                else:
                    self.close_intervals(task_id, 'machine_run', at)
            elif stage == 'merge':
                self.stage(task_id, stage, status, detail, event_id=event_id, occurred_at=at)
                if status == 'merged':
                    self.close_intervals(task_id, 'machine_run', at)
            elif stage == 'usage':
                self._observe_usage_record(task_id, status, detail, at, event_id)
        last = max((self._event_time(r, occurred_at) for r in records), default=occurred_at)
        self.close_intervals(task_id, 'machine_run', last)

    def observe_spec_runtime(self, task_id, source, started_at, ended_at):
        """Actual Spec invocation runtime (real start/end captured by the runner)."""
        self.interval(task_id, 'machine_run', started_at, ended_at,
                      event_id=_digest('specrun', 'machine_run', source))

    def _observe_usage_record(self, task_id, role_stage, detail, occurred_at, event_id):
        try:
            payload = json.loads(detail)
            call_id = payload.get("call_id")
            usage = payload.get('usage')
            if not isinstance(usage, dict):
                return
            # The shell embeds the real model-call timestamp (Pi ms -> s) in the
            # payload; prefer it over observation time so UTC day boundaries
            # land on the actual call, keeping measurements immutable.
            payload_ts = payload.get('ts')
            if _finite_nonneg(payload_ts) and payload_ts > 0:
                occurred_at = float(payload_ts)
            input_tokens = usage.get('input', usage.get('input_tokens'))
            output_tokens = usage.get('output', usage.get('output_tokens'))
            # Native Pi counters take precedence; aliases only fill in when the
            # native cache keys are absent, never summed on top of them.
            if usage.get('cacheRead') is not None or usage.get('cacheWrite') is not None:
                cache = sum(v for v in (usage.get('cacheRead'), usage.get('cacheWrite'))
                            if _finite_nonneg(v))
            else:
                cache = next((v for v in (usage.get('cache'), usage.get('cache_tokens'))
                              if _finite_nonneg(v)), 0)
            if not (_finite_nonneg(input_tokens) and _finite_nonneg(output_tokens)):
                return  # no usage evidence: never synthesize a zero call
            cost_usd, cost_known = classify_cost(usage)
            # Wave immutable call id (#197): the same observed call replayed
            # from a different events file (even after restart) dedupes via its
            # stable call id; older evidence without one keeps the positional
            # event id. Distinct worker/hotfix calls never coalesce because
            # each carries its own unique call id.
            if isinstance(call_id, str) and call_id:
                event_id = _digest('provider-call', task_id, role_stage, call_id)
            self.usage(task_id, USAGE_ROLE_BY_STAGE.get(role_stage, role_stage),
                       backend=payload.get('backend'),
                       model=payload.get('model') or usage.get('model'),
                       input_tokens=input_tokens, output_tokens=output_tokens,
                       cache_tokens=cache, cost_usd=cost_usd, cost_known=cost_known,
                       occurred_at=occurred_at, event_id=event_id)
        except (ValueError, TypeError, AttributeError):
            pass


# --------------------------------------------------------------------------
# Aggregation
# --------------------------------------------------------------------------

def _window(range_, now):
    if range_ not in ('7d', '30d'):
        raise ValueError('range must be 7d or 30d')
    days = 7 if range_ == '7d' else 30
    to = datetime.fromtimestamp(now, timezone.utc).replace(hour=0, minute=0, second=0, microsecond=0)
    from_ = to - timedelta(days=days)
    return from_.timestamp(), to.timestamp(), days


def _ratio(numerator, denominator):
    return round(numerator / denominator, 4) if denominator else None


def _union_sum(spans, lo, hi):
    """Union of clipped half-open spans; overlapping time counted once."""
    clipped = sorted((max(s, lo), min(hi if e is None else min(e, hi), hi))
                     for s, e in spans)
    total = 0.0
    current_start = current_end = None
    for start, end in clipped:
        if end <= start:
            continue
        if current_end is not None and start <= current_end:
            current_end = max(current_end, end)
        else:
            if current_end is not None:
                total += current_end - current_start
            current_start, current_end = start, end
    if current_end is not None:
        total += current_end - current_start
    return total


class StatsAggregator:
    """Build the contract-shaped Stats object; raw numerators/denominators kept."""

    def __init__(self, store, node_id, capacity):
        self.store = store
        self.node_id = node_id
        self.capacity = max(1, int(capacity))

    def compute(self, range_='7d', repo=None, now=None):
        now = now if now is not None else time.time()
        lo, hi, days = _window(range_, now)
        with self.store.connection() as db:
            db.execute('BEGIN')  # consistent read snapshot across all queries
            try:
                return self._compute(db, lo, hi, days, range_, repo)
            finally:
                db.execute('COMMIT')

    def _compute(self, db, lo, hi, days, range_, repo):
        repo_clause, repo_params = '', []
        if repo:
            repo_clause = f' AND {_REPO_EXPR}=lower(?)'
            repo_params = [repo]

        def sql(base, *params, order_by=''):
            # scoped clause appended after base placeholders and before ORDER BY;
            # bind order follows placeholder order (base params, then repo).
            return base + repo_clause + order_by, list(params) + list(repo_params)

        def scoped(base):
            return base + repo_clause, list(repo_params)

        # -- intervals: union per (task, kind), clipped to [lo, hi) ----------
        spans = {}
        slot_spans = {}  # keyed by lower(issue): scheduler counts distinct issues
        for row in db.execute(*scoped(
                'SELECT i.task_id AS task_id,i.kind AS kind,i.started_at AS started_at,'
                'tasks.issue AS issue,i.ended_at AS ended_at FROM stats_intervals i '
                'JOIN tasks ON tasks.id=i.task_id')):
            if row['kind'] == 'slot':
                slot_spans.setdefault(str(row['issue']).lower(), []).append(
                    (row['started_at'], row['ended_at']))
            else:
                spans.setdefault((row['task_id'], row['kind']), []).append(
                    (row['started_at'], row['ended_at']))
        # Open human waits close at the task's next evidenced state transition.
        state_times = {}
        for row in db.execute('SELECT task_id,occurred_at FROM stats_state_log ORDER BY occurred_at'):
            state_times.setdefault(row['task_id'], []).append(row['occurred_at'])
        for (task_id, kind), task_spans in list(spans.items()):
            if kind == 'human_wait':
                times = state_times.get(task_id, [])
                spans[(task_id, kind)] = [
                    (s, next((t for t in times if s < t <= hi), hi) if e is None else e)
                    for s, e in task_spans]
        human = sum(_union_sum(s, lo, hi) for (t, k), s in spans.items() if k == 'human_wait')
        machine = sum(_union_sum(s, lo, hi) for (t, k), s in spans.items() if k == 'machine_run')
        # Slot occupancy: parallel distinct holders sum, overlapping holders of
        # the same issue union — exactly how the scheduler counts capacity.
        slot = sum(_union_sum(s, lo, hi) for s in slot_spans.values())

        # -- terminal throughput from verified daemon state log ---------------
        daily = {str((datetime.fromtimestamp(hi, timezone.utc) - timedelta(days=offset)).date()):
                 {'merged': 0, 'completed': 0} for offset in range(days, 0, -1)}
        terminal = []
        for row in db.execute(*sql(
                'SELECT stats_state_log.task_id AS task_id,'
                'stats_state_log.state AS state,'
                'stats_state_log.revision AS revision,'
                'stats_state_log.occurred_at AS occurred_at '
                'FROM stats_state_log '
                'JOIN tasks ON tasks.id=stats_state_log.task_id '
                "WHERE stats_state_log.state IN ('merged','failed','cancelled','closed') "
                'AND stats_state_log.occurred_at>=? AND stats_state_log.occurred_at<?',
                lo, hi, order_by=' ORDER BY stats_state_log.occurred_at')):
            terminal.append(dict(row))
        merged_count = sum(1 for r in terminal if r['state'] == 'merged')
        completed_total = len(terminal)
        for r in terminal:
            date = str(datetime.fromtimestamp(r['occurred_at'], timezone.utc).date())
            if date in daily:
                if r['state'] == 'merged':
                    daily[date]['merged'] += 1
                daily[date]['completed'] += 1
        # Lead time: evidential queue to verified merge, matched per generation
        # (task, revision) when known, else the task's first evidenced queue.
        queue_by_generation = {}
        for row in db.execute(*sql(
                'SELECT stats_state_log.task_id AS task_id,'
                'stats_state_log.revision AS revision,'
                'stats_state_log.occurred_at AS occurred_at FROM stats_state_log '
                'JOIN tasks ON tasks.id=stats_state_log.task_id '
                "WHERE stats_state_log.state='queued'",
                order_by=' ORDER BY stats_state_log.occurred_at')):
            key = (row['task_id'], row['revision'])
            if key not in queue_by_generation:
                queue_by_generation[key] = row['occurred_at']
        earliest_queue = {}
        for (task_id, _revision), at in sorted(queue_by_generation.items(), key=lambda kv: kv[1]):
            earliest_queue.setdefault(task_id, at)
        lead_total = 0.0
        lead_samples = 0
        for r in terminal:
            if r['state'] != 'merged':
                continue
            queued = queue_by_generation.get((r['task_id'], r['revision']),
                                             earliest_queue.get(r['task_id']))
            if queued is not None and r['occurred_at'] >= queued:
                lead_total += r['occurred_at'] - queued
                lead_samples += 1

        # -- review rounds (window), first pass judged on full verdict history --
        verdicts = db.execute(*sql(
            'SELECT s.task_id AS task_id,status,detail,occurred_at '
            # join the real `tasks` table (no alias): the shared sql() repo
            # scope references tasks.repository and must stay resolvable.
            'FROM stats_stage_events s JOIN tasks ON tasks.id=s.task_id '
            # 'approved' = #191 candidate handoff, NOT a review round.
            "WHERE s.stage='review' AND s.status NOT IN ('started','approved') "
            'AND s.occurred_at>=? AND s.occurred_at<? '
            'ORDER BY s.occurred_at, s.rowid', lo, hi)).fetchall()
        rounds_by_task = {}
        for row in verdicts:
            round_number = int(row['detail']) if row['detail'].isdigit() else 0
            rounds_by_task.setdefault(row['task_id'], []).append(
                (round_number, row['occurred_at'], row['status']))
        history = {}
        if rounds_by_task:
            marks = ','.join('?' * len(rounds_by_task))
            for row in db.execute(
                    f"SELECT task_id,detail,status FROM stats_stage_events WHERE stage='review' "
                    f"AND status NOT IN ('started','approved') AND task_id IN ({marks}) "
                    'ORDER BY occurred_at, rowid', tuple(rounds_by_task)):
                round_number = int(row['detail']) if row['detail'].isdigit() else 0
                history.setdefault(row['task_id'], []).append((round_number, row['status']))
        total_rounds = sum(len(v) for v in rounds_by_task.values())
        reviewed_count = len(rounds_by_task)
        # First pass requires an evidenced successful round 1 as the first
        # verdict; a lone later-round APPROVE never fabricates a first pass.
        first_pass = sum(1 for task_id in rounds_by_task
                         if history.get(task_id) and history[task_id][0] == (1, 'APPROVE'))

        # -- blocked reasons: genuinely blocking evidence only -----------------
        reasons = {}
        for row in db.execute(*sql(
                'SELECT stage,status FROM stats_stage_events '
                'JOIN tasks ON tasks.id=stats_stage_events.task_id '
                'WHERE stats_stage_events.occurred_at>=? AND stats_stage_events.occurred_at<?', lo, hi)):
            reason = BLOCKED_REASONS.get((row['stage'], row['status']))
            if reason:
                reasons[reason] = reasons.get(reason, 0) + 1
        for row in db.execute(*sql(
                'SELECT stats_state_log.state AS state FROM stats_state_log '
                'JOIN tasks ON tasks.id=stats_state_log.task_id '
                'WHERE stats_state_log.occurred_at>=? AND stats_state_log.occurred_at<?', lo, hi)):
            reason = STATE_REASONS.get(row['state'])
            if reason:
                reasons[reason] = reasons.get(reason, 0) + 1

        # -- usage per call; groups may mix known and unknown prices ----------
        groups = {}
        known_usd = 0.0
        known_count = unknown_count = 0
        for row in db.execute(*sql(
                'SELECT role,backend,model,input_tokens,output_tokens,cache_tokens,cost_usd,cost_known '
                'FROM stats_usage_events JOIN tasks ON tasks.id=stats_usage_events.task_id '
                'WHERE stats_usage_events.occurred_at>=? AND stats_usage_events.occurred_at<?', lo, hi)):
            key = (row['role'], row['backend'] or '', row['model'] or '')
            entry = groups.setdefault(key, {'input_tokens': 0, 'output_tokens': 0,
                                            'cache_tokens': 0, 'known_usd': 0.0, 'known': True})
            entry['input_tokens'] += row['input_tokens']
            entry['output_tokens'] += row['output_tokens']
            entry['cache_tokens'] += row['cache_tokens']
            if row['cost_known']:
                known_usd += row['cost_usd'] or 0.0
                entry['known_usd'] += row['cost_usd'] or 0.0
                known_count += 1
            else:
                entry['known'] = False
                unknown_count += 1

        # Capacity: integral of observed capacity samples as a step function;
        # each sample holds until the next one, clipped to [lo, hi). A sample
        # before lo carries forward naturally; no data, no synthetic denominator.
        capacity_samples = [dict(r) for r in db.execute(
            'SELECT occurred_at,capacity FROM stats_capacity_log '
            'WHERE occurred_at<=? ORDER BY occurred_at', (hi,))]
        capacity_slot_seconds = 0.0
        for index, sample in enumerate(capacity_samples):
            segment_start = max(sample['occurred_at'], lo)
            segment_end = (capacity_samples[index + 1]['occurred_at']
                           if index + 1 < len(capacity_samples) else hi)
            capacity_slot_seconds += sample['capacity'] * max(0.0, min(segment_end, hi) - segment_start)
        return {
            'range': range_,
            'window': {
                'from': datetime.fromtimestamp(lo, timezone.utc).isoformat().replace('+00:00', 'Z'),
                'to': datetime.fromtimestamp(hi, timezone.utc).isoformat().replace('+00:00', 'Z'),
                'days': days,
            },
            'human_machine': {
                'human_wait_seconds': round(human, 3),
                'machine_run_seconds': round(machine, 3),
                'ratio': _ratio(human, machine),
            },
            'throughput': {
                'merged_count': merged_count,
                'completed_count': completed_total,
                'days': days,
                'per_day': _ratio(completed_total, days),
                'daily': [{'date': date, 'merged': v['merged'], 'completed': v['completed']}
                          for date, v in sorted(daily.items())],
            },
            'lead_time': {
                'total_seconds': round(lead_total, 3),
                'sample_count': lead_samples,
                'avg_seconds': _ratio(lead_total, lead_samples),
            },
            'review': {
                'total_rounds': total_rounds,
                'reviewed_count': reviewed_count,
                'first_pass_count': first_pass,
                'first_pass_rate': _ratio(first_pass, reviewed_count),
                'avg_rounds': _ratio(total_rounds, reviewed_count),
            },
            'blocked': {'reason_counts': reasons},
            'nodes': [{
                'node_id': self.node_id,
                'slot_used_seconds': round(slot, 3),
                'capacity_slot_seconds': round(capacity_slot_seconds, 3),
                'avg_slot_util': _ratio(slot, capacity_slot_seconds),
            }],
            'breakdown': [{
                'phase': key[0], 'role': key[0],
                'backend': key[1] or 'pi', 'model': key[2],
                'input_tokens': entry['input_tokens'], 'output_tokens': entry['output_tokens'],
                'cache_tokens': entry['cache_tokens'],
                # Known groups show their subtotal; mixed groups report null.
                'cost_usd': round(entry['known_usd'], 6) if entry['known'] else None,
            } for key, entry in sorted(groups.items())],
            'cost': {'known_usd': round(known_usd, 6),
                     'known_count': known_count, 'unknown_count': unknown_count},
        }
