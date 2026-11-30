"""Background event bridges for the ClickVibe control API.

Extracted from ``pipeline.api.service``: the wave-progress publisher hook,
the scheduler observation bridge (durable ``task.updated`` /
``attention.changed`` deltas), the attention payload helper, and the node
heartbeat loop. ``ApiState`` is defined in ``pipeline.api.service`` and
binds these helpers as class-body aliases; nothing here imports service.
"""
from pipeline.api.serialize import TaskView, global_id
from pipeline.api.events import utc_now

POLL_SECONDS = 0.5
HEARTBEAT_SECONDS = 15


# Wave 进度钩子 (#197)：runner 把 coding 子进程经 PIPELINE_EVENT_FILE
# 上报的 wave 记录转发到这里；此处按已批准 OpenAPI 的 WaveProgressData
# 形状解析 job -> 全局任务 id 并发布 SSE wave.progress。usage 未上报前
# 不发布事件（不伪造用量）；未知任务/字段残缺的记录被丢弃而非猜测。
def _publish_wave_progress(self, detail):
    job_id = detail.get('job_id')
    tokens = detail.get('tokens')
    if job_id is None or not isinstance(tokens, dict):
        return None
    source_id = detail.get('source_id')
    payload = {'task': None, 'wave': detail['wave'],
               'turn': int(detail.get('turn') or 0),
               'tokens': {'input': int(tokens.get('input') or 0),
                          'output': int(tokens.get('output') or 0),
                          'cache': int(tokens.get('cache') or 0)}}
    if isinstance(detail.get('file'), str) and detail['file']:
        payload['file'] = detail['file']
    if isinstance(detail.get('bash'), str) and detail['bash']:
        payload['bash'] = detail['bash']
    # One transaction: durable dedupe by the wave_progress row id, the
    # event append and the published mark commit atomically, so a restart
    # replay never double-publishes and SSE reconnect never sees a
    # duplicate; readers wake via a single flush afterwards.
    with self.store.connection() as db:
        db.execute('BEGIN IMMEDIATE')
        try:
            row = db.execute('SELECT task_id FROM jobs WHERE id=?',
                             (job_id,)).fetchone()
            if not row:
                db.execute('ROLLBACK')
                return None
            if source_id is not None:
                if not db.execute("SELECT 1 FROM sqlite_master WHERE "
                                  "type='table' AND name='wave_progress'").fetchone():
                    db.execute('ROLLBACK')
                    return None
                claimed = db.execute('UPDATE wave_progress SET published=1 '
                                     'WHERE id=? AND published=0',
                                     (source_id,)).rowcount
                if not claimed:
                    # Already published (or unknown row): never duplicate.
                    db.execute('ROLLBACK')
                    return None
            payload['task'] = global_id(self.config.node_id, row['task_id'])
            event_id = self.events.insert(db, 'wave.progress', payload)
            db.execute('COMMIT')
        except Exception:
            db.execute('ROLLBACK')
            raise
    self.events.flush()
    return event_id


def _bridge_loop(self):
    """Observe the scheduler by polling SQLite; publish durable deltas.

    Every changed/revised task emits a valid ``task.updated`` whose payload
    carries the actual Task object (TaskView projection, shared SQL — no
    duplicated queries). Attention transitions emit the contract-shaped
    attention entry; clearing rides on ``task.updated``. Emissions are
    marked in ``api_task_emissions`` inside the same transaction as the
    event append, so restarts never reemit published snapshots and a crash
    never loses a marked event."""
    state = self.state
    observations = state.tasks.observations
    while not self.stop_event.is_set():
        state.events.wait(POLL_SECONDS)
        if self.stop_event.is_set():
            return
        try:
            with state.store.connection() as db:
                db.execute('BEGIN IMMEDIATE')
                try:
                    for row in db.execute('SELECT * FROM tasks ORDER BY id').fetchall():
                        entry = state.tasks._project(db, dict(row), full=True)
                        if entry is None:
                            continue
                        ident = row['id']
                        revision = entry['revision']
                        attention_signature = f"{entry['status']}|" \
                            f"{entry.get('question', {}).get('question_id', '')}"
                        previous = observations.emission(db, ident)
                        if previous == (revision, attention_signature):
                            continue
                        observations.record_emission(db, ident, revision, attention_signature)
                        state.events.insert(db, 'task.updated',
                                            {'task': entry, 'revision': revision})
                        attention = entry.get('attention')
                        if attention and (previous is None or previous[1] != attention_signature):
                            state.events.insert(db, 'attention.changed', {
                                'task': entry['global_task_id'],
                                'attention': self._attention_payload(entry),
                                'ts': entry['updated_at']})
                    db.execute('COMMIT')
                except Exception:
                    db.execute('ROLLBACK')
                    raise
            state.events.flush()
            state.healthy = True
        except Exception:
            state.healthy = False


def _attention_payload(entry):
    level = TaskView.ATTENTION_LEVELS.get(entry['status'], 'reconcile')
    payload = {'level': level}
    question = entry.get('question')
    if question:
        payload['question_id'] = question['question_id']
        payload['question'] = question['question']
    return payload


def _heartbeat_loop(self):
    state = self.state
    while not self.stop_event.wait(HEARTBEAT_SECONDS):
        try:
            info = state.node_info()
            state.events.publish('node.heartbeat', {'node_id': state.config.node_id,
                                                    'slots': info['slots'], 'ts': utc_now()})
        except Exception:
            pass
