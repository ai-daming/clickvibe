"""Wave recovery lineage helpers (#197).

The persisted ``wave_applies`` journal is the only resume truth. This module
owns the lineage/state part of the Wave executor:

- resume identity: an unfinished run resumes only when the current worktree
  head is exactly the validated end of its recorded adopted chain — or
  exactly the prepared proposal of the next wave (crash between the
  fast-forward and SQLite adoption). Unknown commits force a fresh identity;
  commit subjects are never trusted (spoofable).
- ``WaveExecutor`` mixes in :class:`WaveJournalMixin`, so the public API
  (``_resume_base`` / ``_prepared_proposal`` / ``_validate_chain``) stays
  unchanged.
"""
import json
import os
import sqlite3
import subprocess
from contextlib import closing
from pathlib import Path

from pipeline.process_identity import is_alive as process_is_alive
from pipeline.process_identity import marker as process_marker
from pipeline.wave_agent import resume_subtask as agent_resume_subtask


class WaveExecutionError(Exception):
    """Deterministic refusal or hard failure; evidence is preserved."""


class WaveHoldError(WaveExecutionError):
    """Wave gate (#198 seam) held; evidence preserved, exit GATE_HOLD_EXIT."""


GATE_HOLD_EXIT = 9


def _git(repo, *args, check=True):
    result = subprocess.run(['git', '-C', str(repo), *args],
                            capture_output=True, text=True)
    if check and result.returncode != 0:
        raise WaveExecutionError(
            f'git {" ".join(args)} failed in {repo}: {result.stderr.strip()}')
    return result


class WaveJournalMixin:
    """Recovery-lineage methods for ``WaveExecutor`` (journal-state only)."""

    def _resume_base(self):
        """Resume identity: an unfinished run resumes only when the current
        worktree head is exactly the validated end of its recorded adopted
        chain (verified via the journal) — or exactly the prepared proposal
        of the next wave (crash between fast-forward and adoption).
        Unknown commits force a fresh identity; commit subjects are never
        trusted."""
        current = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        candidate = self.store.find_resumable(self.issue, self.contract_fp,
                                              job_id=self.job_id,
                                              worktree_scope=str(self.wt))
        if not candidate or candidate['base_head'] == current:
            return current
        chain = [a for a in self.store.applies(candidate['id']) if a['adopted']]
        chain_end = chain[-1]['proposal_head'] if chain else candidate['base_head']
        if current == chain_end:
            return candidate['base_head']
        if self._prepared_proposal(candidate['id'], chain_end, current):
            return candidate['base_head']
        # A prepared #198 review repair (pre- or post-fast-forward crash) is
        # a known recoverable state too: recognized WITHOUT mutating here;
        # the run entry recovers it once via ``_pending_repair``.
        repair = self.store.pending_repair(candidate['id'])
        if repair and repair['expected_old_head'] == chain_end and \
                repair['proposed_head'] == current and \
                _git(self.repo, 'cat-file', '-e', f'{current}^{{commit}}',
                     check=False).returncode == 0:
            return candidate['base_head']
        return current

    def _prepared_proposal(self, run_id, chain_end, head):
        """A prepared (adopted=0) journal record whose parent is the current
        adopted-chain end and whose recorded proposal commit exists and is
        exactly ``head``: recoverable, never a stranger. Empty declared
        waves share the parent hash, so recovery is keyed by wave + DB
        status, never by subject."""
        if not head or head == chain_end:
            return None
        adopted_waves = {a['wave'] for a in self.store.applies(run_id) if a['adopted']}
        for record in self.store.applies(run_id):
            if record['adopted'] or not record['proposal_head']:
                continue
            if record['wave'] in adopted_waves or record['parent_head'] != chain_end:
                continue
            if record['proposal_head'] != head:
                continue
            if _git(self.repo, 'cat-file', '-e', f'{head}^{{commit}}',
                    check=False).returncode != 0:
                continue
            return record
        return None

    def _validate_chain(self, base_head):
        """The persisted ``wave_applies`` journal is the only resume truth:
        adopted waves must form a parent->proposal chain rooted at the run
        base with existing proposal commits. Returns (adopted indices, end)."""
        previous, seen = base_head, set()
        for record in self.store.applies(self.run_id):
            if not record['adopted']:
                continue
            if record['parent_head'] != previous:
                raise WaveExecutionError(
                    f'adopted wave {record["wave"]} parent {record["parent_head"]} '
                    f'does not continue the validated chain at {previous}; '
                    'refusing to resume')
            if _git(self.repo, 'cat-file', '-e', f'{record["proposal_head"]}^{{commit}}',
                    check=False).returncode != 0:
                raise WaveExecutionError(
                    f'adopted wave {record["wave"]} proposal '
                    f'{record["proposal_head"]} is missing; refusing to resume')
            previous = record['proposal_head']
            seen.add(record['wave'])
        return seen, previous

    def _pending_repair(self, run_id, chain_end, head):
        """#198 review repair recovery (mirror of ``_prepared_proposal``):
        a prepared repair journal row whose expected_old_head is exactly the
        adopted-chain end and whose correction commit exists with that head
        as its IMMEDIATE git parent. Recovered ONCE at either known state
        (old head = pre-fast-forward crash: fast-forward then reconcile;
        proposal head = crash after ff, before journal/marker): the apply
        journal is moved to the repaired head without duplicate adoption and
        the repair row is marked applied. A dirty scene is never mutated.
        Returns the recovery record or None."""
        record = self.store.pending_repair(run_id)
        if not record or record['expected_old_head'] != chain_end:
            return None
        proposal = record['proposed_head']
        if not proposal or head not in (chain_end, proposal):
            return None
        if _git(self.repo, 'cat-file', '-e', f'{proposal}^{{commit}}',
                check=False).returncode != 0:
            return None
        # prove the IMMEDIATE parent of the correction commit is exactly the
        # journaled old head (proposal^{commit} would resolve to itself)
        if _git(self.repo, 'rev-parse', f'{proposal}^',
                check=False).stdout.strip() != chain_end:
            return None  # not the journaled correction commit; never guess
        if _git(self.wt, 'status', '--porcelain', check=False).stdout.strip():
            return None  # dirty scene: hold, reconcile first, never mutate
        apply = self.store.get_apply(run_id, record['wave'])
        if apply and apply['adopted'] and apply['proposal_head'] == proposal:
            # Journal already updated; only the marker was missing.
            self.store.mark_repair_applied(record['id'])
            return {'wave': record['wave'], 'repaired_head': proposal}
        if head == chain_end:
            _git(self.wt, 'merge', '--ff-only', proposal)
        if apply and apply['adopted'] and \
                apply['proposal_head'] == record['expected_old_head']:
            self.store.save_apply(run_id, record['wave'], apply['parent_head'],
                                  proposal_head=proposal, adopted=1)
        self.store.mark_repair_applied(record['id'])
        return {'wave': record['wave'], 'repaired_head': proposal}

    # -- #198 gate seam ---------------------------------------------------------

    def _gate_replay_ok(self, gate, expected, apply_record):
        """A persisted approval only skips a gate for the EXACT reviewed
        head + original wave parent + current full contract fingerprints +
        current task revision + run scope (see
        ``review_publish.gate_replay_current``). Bare #197 fixtures (no
        daemon job) keep the legacy head+contract check."""
        if self.job_id:
            from pipeline.review_publish import gate_replay_current
            from pipeline.review_runtime import (db_identity,
                                                 legacy_contract_fingerprint)
            return gate_replay_current(
                gate, expected, apply_record, self.contract_fp,
                legacy_contract_fingerprint(self.work), str(self.wt),
                db_identity(self.store.path, self.job_id, required=True))
        if not gate or gate['head'] != expected:
            return False
        try:
            gate_ev = json.loads(gate['evidence'] or '{}')
        except ValueError:
            gate_ev = {}
        fp = (gate_ev.get('review') or {}).get('contract_fingerprint') or \
            gate_ev.get('contract_fingerprint')
        return not fp or fp == self.contract_fp

    def _wave_gate(self, wave_index, base_head):
        """#198 seam: external gate command between waves, with durable wave
        evidence; non-zero holds without any fallback path. Each pass is
        journaled (wave + head + evidence) so a resume can recheck only the
        gates that never ran or held."""
        record = self.store.get_apply(self.run_id, wave_index) or {}
        # Safe fallback: last_apply may be unset on a resumed process; exact
        # chunk IDs come from the durable wave subtask rows then.
        last_apply = self.last_apply or {}
        chunk_ids = last_apply.get('chunks') or \
            [row['chunk_id'] for row in self.store.subtasks(self.run_id, wave_index)]
        evidence = {'run_id': self.run_id, 'wave': wave_index, 'head': base_head,
                    'chunks': chunk_ids,
                    'apply': {**last_apply, 'chunks': chunk_ids}, **record}
        if self.gate:
            result = self.gate(wave_index, base_head, evidence)
            if isinstance(result, dict):
                # The gate may hotfix-forward the candidate: journal the
                # EXACT reviewed final head, never the historical one.
                evidence = {**evidence, 'review': result.get('review') or result}
                if result.get('head'):
                    base_head = result['head']
        command = os.environ.get('PIPELINE_WAVE_GATE_CMD')
        if not command:
            self.store.save_gate(self.run_id, wave_index, base_head, evidence)
            return
        result = subprocess.run([command], shell=True, capture_output=True, text=True,
                                env={**os.environ, 'PIPELINE_WAVE_GATE_WAVE': str(wave_index),
                                     'PIPELINE_WAVE_GATE_HEAD': base_head,
                                     'PIPELINE_WAVE_GATE_EVIDENCE': json.dumps(evidence)})
        if result.returncode != 0:
            self.store.finish_run(self.run_id, 'failed',
                                  {'reason': f'wave gate held at wave {wave_index}'})
            raise WaveHoldError(f'wave gate held at wave {wave_index}: '
                                f'{result.stdout.strip()} {result.stderr.strip()}')
        self.store.save_gate(self.run_id, wave_index, base_head, evidence)

    # -- hotfix resume primitive (same exact session) --------------------------

    def resume_subtask(self, session_id, feedback, thinking='low'):
        """Continue the EXACT persisted session (same cwd/--session-id/per-run
        session dir; the typed ID must be an exact persisted entry).
        Re-validates scope AND the original line budget; re-collects the
        patch. Known-live worker refuses; non-pi is a fresh run, never
        declared resumed."""
        session = self.store.session(session_id)
        if not session:
            raise WaveExecutionError(f'unknown session {session_id}; nothing to resume')
        with closing(sqlite3.connect(self.store.path)) as db:
            db.row_factory = sqlite3.Row
            row = db.execute('SELECT * FROM wave_subtasks WHERE session_id=?',
                             (session_id,)).fetchone()
        if not row:
            raise WaveExecutionError(f'session {session_id} is not a Wave worker session')
        row = dict(row)
        if row['state'] == 'running' and row['pid'] and \
                process_is_alive(row['pid'], row['process_marker']):
            raise WaveExecutionError(
                f'worker pid {row["pid"]} for session {session_id} is known-live; '
                'reconcile before hotfix resume')
        worktree = Path(session['cwd'])
        prompt = worktree.parent / f'{row["chunk_id"]}-resume-prompt.md'
        evidence = worktree.parent / f'{row["chunk_id"]}-resume-evidence.ndjson'
        entry = {'backend': session['backend'] or 'pi', 'model': session['model'] or '',
                 'thinking': thinking}
        self.store.save_session(session_id, worktree, backend=entry['backend'],
                                prompt_path=str(prompt), evidence_path=str(evidence),
                                session_dir=session['session_dir'], resumed=True)

        def sink(sid, progress, row=row):
            # Progress binds to the PERSISTED run, not whatever run the
            # calling executor happens to have open.
            self.progress.record(row['run_id'], {'id': row['chunk_id']}, row, progress)

        def register(pid):
            stamp = process_marker(pid)
            if not stamp:
                raise WaveExecutionError('unable to record hotfix worker identity')
            self.store.set_subtask(row['id'], 'running', pid=pid, process_marker=stamp)

        result = agent_resume_subtask(prompt, worktree, session_id, feedback, evidence,
                                thinking=thinking, sink=sink,
                                # Pi backend entry is retained with the stored
                                # original model; the requested thinking is
                                # passed through on top.
                                backend_entry=entry,
                                session_dir=session['session_dir'], on_start=register,
                                event_file=self.event_file)
        if result['limitation']:
            self.limitations.append(f'{row["chunk_id"]}: {result["limitation"]}')
        wave_base = row['base_head']
        chunk = {'id': row['chunk_id'], 'files': json.loads(row['files']),
                 'max_lines': row['max_lines'] or 10 ** 6, 'expects_no_change': False}
        self._validate_chunk(chunk, row, worktree, wave_base)
        self._collect_chunk_patch(chunk, row, worktree, wave_base)
        return {**result, 'chunk': row['chunk_id'], 'session_id': session_id,
                'resumed': result.get('resumed', False)}
