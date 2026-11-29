"""Durable Wave progress evidence + SSE delivery (#197 P1).

Raw rows (turn/file/bash, with only ACTUALLY observed provider usage) are
persisted with a stable autoincrement source id. Rows carry tokens only when
the stream really reported ``message.usage`` — never fabricated. SSE-shaped
events are emitted when usage is known (file/bash rows reuse the actually
observed counters); unknown-usage raw rows wait until the first real turn.
Undelivered rows are replayed at run start (stable ids, stable job mapping).
"""
import json

from pipeline.wave_store import WaveStore


class WaveProgress:
    def __init__(self, store, issue, job_id=None, event_file=None):
        self.store: WaveStore = store
        self.issue, self.job_id, self.event_file = issue, job_id, event_file
        self.last_tokens = {}

    def _emit(self, payload):
        if not self.event_file:
            return
        with open(self.event_file, 'a', encoding='utf-8') as f:
            f.write(json.dumps({'stage': 'wave', 'status': 'progress',
                                'detail': json.dumps(payload, ensure_ascii=False)}) + '\n')

    def record(self, run_id, chunk, row, progress):
        """One worker progress dict -> durable row (+ SSE when usage known)."""
        chunk_id = chunk['id']
        tokens = progress.get('tokens')
        if tokens:
            self.last_tokens[chunk_id] = tokens
        source_id = self.store.record_progress(
            run_id, row.get('wave'), chunk_id, turn=progress.get('turn'),
            file=progress.get('file'), bash=progress.get('bash'), tokens=tokens)
        known = tokens or self.last_tokens.get(chunk_id)
        if not known:
            return  # raw row kept; emitted after the first real turn reports usage
        self._emit({'source_id': source_id, 'job_id': self.job_id,
                    'issue': self.issue, 'run_id': run_id,
                    'wave': row.get('wave'), 'chunk': chunk_id, 'tokens': known,
                    **{k: v for k, v in progress.items() if v is not None}})

    def replay(self, run_id):
        """Republish undelivered rows for this job at run start, before new work.

        The producer NEVER marks publication: the API sink claims each
        wave_progress row inside its own atomic append transaction, so a
        producer-side mark would make the sink reject the real publish and
        lose the replay on restart. Rows without actually observed tokens stay
        DB evidence only (no fabricated usage is ever SSE-published)."""
        if not self.event_file or not self.job_id:
            return
        for row in self.store.unpublished_progress(self.job_id):
            if not row['tokens']:
                continue
            try:
                tokens = json.loads(row['tokens'])
            except ValueError:
                continue
            payload = {'source_id': row['id'], 'job_id': self.job_id,
                       'issue': self.issue, 'run_id': row['run_id'],
                       'wave': row['wave'], 'chunk': row['chunk_id'],
                       'tokens': tokens}
            for key in ('turn', 'file', 'bash'):
                if row[key] is not None:
                    payload[key] = row[key]
            self._emit(payload)
