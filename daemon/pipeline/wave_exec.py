"""Wave concurrent execution engine (#197).

The orchestrator's validated plan is executed wave by wave. Chunks of one
wave run as真 concurrent subprocesses in isolated detached git worktrees cut
from the same wave base; at the wave barrier outputs are validated (declared
file scope and actual changed-line budget measured against the recorded wave
base from an isolated staged index — uncommitted edits, deletions and
worker-made commits alike, binary ambiguity refused) and then applied
ALL-OR-NOTHING on a detached assembly worktree at the known parent head; the
proposal commit is persisted BEFORE the real PR worktree is fast-forwarded.
Crashes between commit and bookkeeping recover on re-entry; stale/dirty/
conflicting parents are refused, never guessed. Failures keep the full scene.

Resume identity: (issue, delivery base head, contract fingerprint). An
unfinished run resumes only when the persisted ``wave_applies`` journal
(parent->proposal chain, commits verified) ends exactly at the current head
— commit subjects are never trusted (spoofable). Completed waves are skipped;
validated chunks are reused; pending/failed chunks rerun with the same stable
``--session-id``; recorded-running rows go through process-marker
reconciliation (known-live worker refuses without racing it; a recorded-but-
stopped worker safely reuses its exact session); a crash between a wave's
fast-forward and its adoption journal recovers onto the exact prepared
proposal (journal chain parent/proposal hashes, commit existence verified —
never commit subjects).

#198 seam: ``gate`` (or ``PIPELINE_WAVE_GATE_CMD``) runs between waves with
durable evidence; non-zero holds the run (exit 9) with evidence intact. Worker
worktrees are kept after adoption so #198 review/hotfix can inspect the scene.
"""
import json
import re
import sqlite3
import subprocess
import tempfile
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

from pipeline.process_identity import is_alive as process_is_alive
from pipeline.process_identity import marker as process_marker
from pipeline.wave_agent import AgentRun, AgentRunError, entry_from_env
from pipeline.wave_journal import (GATE_HOLD_EXIT, WaveExecutionError,
                                   WaveHoldError, WaveJournalMixin, _git)
from pipeline.wave_plan import WavePlanError, extract_plan
from pipeline.wave_progress import WaveProgress
from pipeline.wave_steering import WaveSteering
from pipeline.wave_store import WaveStore, contract_fingerprint
from pipeline.wave_worktree import (GitWorktreeError, stage, staged_line_count,
                                    staged_patch, staged_paths)

# GATE_HOLD_EXIT and WaveHoldError are re-exported from wave_journal
# (legacy import path preserved; the gate seam lives there now).
RESUME_THINKING = 'low'


def _safe(text):
    """Session-id safe form (pi ids accept [A-Za-z0-9._-])."""
    return re.sub(r'[^A-Za-z0-9._-]', '-', str(text))


def _run(command, cwd, check=True):
    result = subprocess.run(command, cwd=str(cwd), capture_output=True, text=True)
    if check and result.returncode != 0:
        raise WaveExecutionError(
            f'{" ".join(command)} failed in {cwd}: {result.stderr.strip()}')
    return result


class WaveExecutor(WaveJournalMixin):
    def __init__(self, repo, wt, work, issue, base, db_path, job_id=None,
                 event_file=None, sink=None, gate=None, agent_factory=None):
        self.repo, self.wt, self.work = Path(repo), Path(wt), Path(work)
        self.issue, self.base, self.job_id = issue, base, job_id
        self.store = WaveStore(db_path)
        self.steering = WaveSteering(db_path, job_id=job_id)
        self.event_file, self.sink, self.gate = event_file, sink, gate
        self.progress = WaveProgress(self.store, issue, job_id=job_id,
                                     event_file=event_file)
        self.agent_factory = agent_factory or self._default_agent
        self.runs_dir = self.work / 'waves'
        self.limitations = []
        self.contract_fp = None
        self.run_id = None
        self.last_apply = None

    # -- entry --------------------------------------------------------------

    def run(self, plan_text=None):
        """Execute to completion and return an applied summary. plan_text
        bypasses the orchestrator only when a validated plan is replayed
        (tests / exact resume)."""
        self.contract_fp = self._contract_fingerprint()
        base_head = self._resume_base()
        # The run identity is allocated BEFORE orchestrator planning so the
        # plan session/dir (and every worker id) bind to the persisted run.
        # worktree_scope is the resolved actual issue worktree path: runs of
        # another task/revision (even on the same GitHub issue and base) are
        # never reused.
        scope = str(self.wt)
        self.run_id = self.store.open_run(self.issue, self.job_id, base_head,
                                          self.contract_fp, worktree_scope=scope)
        plan = self._load_plan(base_head, plan_text)
        self.store.open_run(self.issue, self.job_id, base_head,
                            self.contract_fp, plan=json.dumps(plan, ensure_ascii=False),
                            worktree_scope=scope)
        adopted, chain_head = self._validate_chain(base_head)
        current = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        if current != chain_head:
            # The exact prepared proposal of the next wave (crash between the
            # fast-forward and SQLite adoption) is a known recoverable state.
            if not self._prepared_proposal(self.run_id, chain_head, current) \
                    and not self._pending_repair(self.run_id, chain_head, current):
                raise WaveExecutionError(
                    f'worktree head {current} is not the validated adopted-chain end '
                    f'{chain_head}; refusing to resume past recorded waves')
        self.progress.replay(self.run_id)
        for wave in plan['waves']:
            if wave['index'] in adopted:
                # Crash just after SQLite adoption: replay the recorded apply
                # bookkeeping idempotently (subtask states, note finalize)
                # before the gate check so the durable scene is consistent.
                apply_record = self.store.get_apply(self.run_id, wave['index'])
                if apply_record:
                    rows = {row['chunk_id']: row
                            for row in self.store.subtasks(self.run_id, wave['index'])}
                    self._post_adopt(wave, rows, self._wave_steering(wave['index']),
                                     apply_record)
                # Adopted git changes never imply gate approval (#198): a
                # persisted approval only skips the gate for the EXACT
                # reviewed head + its original wave parent + current full
                # contract fingerprints + current task revision + run scope
                # (a prior approved wave may sit behind a later local HEAD;
                # the journal SHA is the check). Anything else re-runs.
                gate = self.store.gate_passed(self.run_id, wave['index'])
                expected = apply_record['proposal_head'] if apply_record \
                    else current
                repair = self.store.pending_repair(self.run_id)
                if repair and repair['expected_old_head'] == expected:
                    recovered = self._pending_repair(self.run_id, expected,
                                                     current)
                    if recovered:
                        expected = current = recovered['repaired_head']
                        # refresh the apply row: proposal_head moved to the
                        # repaired candidate; the stale value is never used
                        apply_record = self.store.get_apply(self.run_id,
                                                            wave['index'])
                if not self._gate_replay_ok(gate, expected, apply_record):
                    # Re-run the unresolved gate on THIS wave's exact
                    # recovered/recorded candidate, never a guessed head.
                    head = expected
                    self._wave_gate(wave['index'], head)
                continue  # completed waves are never run again
            base_head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
            self._run_wave(wave, base_head)
            head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
            self._wave_gate(wave['index'], head)
        head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        self.store.finish_run(self.run_id, 'applied',
                              {'head': head,
                               'limitations': sorted(set(self.limitations))})
        return self._publish()

    # -- planning -----------------------------------------------------------

    def _contract_fingerprint(self):
        contract = self.work / 'contract.md'
        if not contract.is_file():
            raise WaveExecutionError(f'missing {contract}; run the Spec stage first')
        return contract_fingerprint(contract.read_text(encoding='utf-8'))

    def _load_plan(self, base_head, plan_text):
        if plan_text is None:
            existing = self._existing_plan(base_head)
            if existing:
                return existing
            plan_text = self._orchestrate(base_head)
        try:
            return extract_plan(plan_text)
        except WavePlanError as exc:
            raise WaveExecutionError(f'orchestrator plan rejected: {exc}') from exc

    def _existing_plan(self, base_head):
        row = self.store.run(self.store.open_run(self.issue, self.job_id, base_head,
                                                 self.contract_fp,
                                                 worktree_scope=str(self.wt)))
        if row and row['plan'] and row['state'] in ('planned', 'running', 'failed'):
            return json.loads(row['plan'])
        return None

    def _orchestrate(self, base_head):
        """Orchestrator plan call: session id + dir tied to the exact
        persisted run; native pi runs read-only from the repo cwd; RoleRouter
        bindings respected via PIPELINE_SPEC_* env (role_entry routing)."""
        run_dir = self.runs_dir / f'run-{self.run_id}'
        run_dir.mkdir(parents=True, exist_ok=True)
        prompt = run_dir / 'plan-prompt.md'
        contract = (self.work / 'contract.md').read_text(encoding='utf-8')
        prompt.write_text(
            '你是 orchestrator。基于以下契约产出 Wave 计划 JSON（只输出 JSON，不要多余文本）。\n'
            '输出必须是如下确切结构的 JSON 对象（与已批准计划模型一致）：\n'
            '{"contract": "<契约全文，必须原样包含下面的契约文本>", '
            '"contract_fingerprint": "<契约指纹，原样使用下方给定 fingerprint>", '
            '"waves": [{"index": 1, "chunks": [{"id": "全局唯一 id", '
            '"title": "标题", "files": ["仓库相对路径"], "max_lines": 400, '
            '"thinking": "low|medium|high", "barrier": true|false, '
            '"instructions": "子任务说明"}]}]}\n'
            '规则：wave 1 先落契约/签名/Schema barrier（barrier:true）；单 chunk ≤2 文件、'
            '≤400 行、thinking ∈ low|medium|high；同 wave 内文件所有权不得重叠；'
            'chunk id 全局唯一；files 为仓库相对路径；无变更的 chunk 须声明 expects_no_change。\n\n'
            f'# 契约（fingerprint {self.contract_fp}，base {base_head}）\n{contract}\n',
            encoding='utf-8')
        session = f'wave-plan-r{self.run_id}-{_safe(self.issue)}'
        evidence = run_dir / 'plan-evidence.ndjson'
        entry = entry_from_env('PIPELINE_SPEC') or {}
        # Native planner is strictly read-only: it only produces the plan
        # JSON, never mutates the repo.
        entry = {**entry, 'readonly': True}
        agent = self.agent_factory(prompt, self.repo, session, entry, evidence)
        result = agent.run()
        if result['limitation']:
            self.limitations.append(result['limitation'])
        self._save_session(session, self.repo, entry, prompt, evidence,
                           str(run_dir / 'pi-sessions'))
        return result['text']

    # -- wave execution -----------------------------------------------------

    def _run_wave(self, wave, wave_base):
        index = wave['index']
        existing = {row['chunk_id']: row for row in self.store.subtasks(self.run_id, index)}
        for chunk in wave['chunks']:
            row = existing.get(chunk['id'])
            if row and row['state'] in ('applied', 'done'):
                continue  # validated work is never redone
            worktree = self._chunk_worktree(index, chunk['id'], wave_base, row)
            session = row['session_id'] if row else \
                f'wave-{_safe(self.issue)}-r{self.run_id}-w{index}-{chunk["id"]}'
            self.store.add_subtask(self.run_id, index, chunk, session, str(worktree), wave_base)
        rows = {row['chunk_id']: row for row in self.store.subtasks(self.run_id, index)}
        # Recorded 'running' rows MUST go through _run_chunk's process-marker
        # reconciliation: a known-live worker is refused without racing it; a
        # genuinely stopped worker resumes its exact persisted session.
        pending = [c for c in wave['chunks']
                   if rows[c['id']]['state'] in ('pending', 'failed', 'running')]
        notes = self._wave_steering(index)
        if pending:
            with ThreadPoolExecutor(max_workers=len(pending)) as pool:
                futures = {pool.submit(self._run_chunk, chunk, rows[chunk['id']],
                                       wave_base, notes): chunk for chunk in pending}
                failures = []
                for future, chunk in futures.items():
                    try:
                        future.result()
                    except (WaveExecutionError, AgentRunError, GitWorktreeError,
                            sqlite3.Error) as exc:
                        failures.append((chunk['id'], str(exc)))
            if failures:
                self.store.finish_run(self.run_id, 'failed')
                detail = '; '.join(f'{cid}: {msg}' for cid, msg in failures)
                raise WaveExecutionError(f'wave {index} failed; scene preserved ({detail})')
        rows = {row['chunk_id']: row for row in self.store.subtasks(self.run_id, index)}
        self._recollect_missing_patches(wave, rows)
        self._apply_wave(wave, rows, wave_base, notes)

    def _chunk_worktree(self, wave, chunk_id, wave_base, row=None):
        parent = self.runs_dir / f'run-{self.run_id}'
        parent.mkdir(parents=True, exist_ok=True)
        target = parent / f'w{wave}-{chunk_id}'
        if (target / '.git').exists():
            # Never reset a failed worker's scene on retry: the same session
            # continues from the preserved working state (partial edits stay).
            return target
        _git(self.repo, 'worktree', 'add', '--detach', str(target), wave_base)
        return target

    def _run_chunk(self, chunk, row, wave_base, notes):
        if row['state'] == 'running' and row['pid']:
            if process_is_alive(row['pid'], row['process_marker']):
                raise WaveExecutionError(
                    f'chunk {chunk["id"]} worker pid {row["pid"]} is known-live; '
                    'refusing to race it — reconcile first')
            # Recorded worker is safely stopped (restart/restart-candidate
            # reconciliation): reuse the exact same session, never a new one.
            self.limitations.append(
                f'{chunk["id"]}: recorded worker pid {row["pid"]} is no longer '
                'live; resuming the exact same session')
        self.store.set_subtask(row['id'], 'running')
        worktree = Path(row['worktree'])
        prompt = worktree.parent / f'{row["chunk_id"]}-prompt.md'
        prompt.write_text(self._chunk_prompt(chunk, wave_base, notes), encoding='utf-8')
        evidence = worktree.parent / f'{row["chunk_id"]}-evidence.ndjson'
        entry = entry_from_env('PIPELINE_CODING') or {}
        entry = {**entry, 'thinking': entry.get('thinking') or chunk['thinking']}

        def sink(session_id, progress, row=row, chunk=chunk):
            self.progress.record(self.run_id, chunk, row, progress)

        def register(pid, row=row):
            stamp = process_marker(pid)
            if not stamp:
                raise WaveExecutionError(
                    f'unable to record worker process identity for {chunk["id"]}; '
                    'refusing to run an untracked worker')
            self.store.set_subtask(row['id'], 'running', pid=pid, process_marker=stamp)

        try:
            agent = self.agent_factory(prompt, worktree, row['session_id'],
                                       entry, evidence, sink=sink, on_start=register)
            result = agent.run()
            if result['limitation']:
                self.limitations.append(f'{chunk["id"]}: {result["limitation"]}')
            # One private staged-index snapshot per chunk: validation and
            # patch bytes come from the exact same staged env.
            staged = self._stage_chunk(worktree, wave_base)
            self._validate_chunk(chunk, row, worktree, wave_base, env=staged)
            self.store.set_subtask(row['id'], 'done')
            self._collect_chunk_patch(chunk, row, worktree, wave_base, env=staged)
        except (WaveExecutionError, AgentRunError, GitWorktreeError) as exc:
            self.store.set_subtask(row['id'], 'failed', error=str(exc)[:500],
                                   evidence_path=str(evidence))
            raise

    def _session_dir(self):
        """Native pi sessions live in a per-run directory (exact run)."""
        return str(self.runs_dir / f'run-{self.run_id}' / 'pi-sessions')

    def _default_agent(self, prompt, cwd, session_id, entry, evidence,
                       sink=None, on_start=None):
        session_dir = self._session_dir()
        self.store.save_session(session_id=session_id, cwd=cwd,
                                backend=(entry or {}).get('backend') or 'pi',
                                model=(entry or {}).get('model') or '',
                                prompt_path=str(prompt), evidence_path=str(evidence),
                                session_dir=session_dir)
        return AgentRun(str(prompt), str(cwd), session_id, entry.get('thinking') or '',
                        evidence, sink=sink, backend_entry=entry or None,
                        session_dir=session_dir, on_start=on_start,
                        event_file=self.event_file,
                        usage_status=('spec' if session_id.startswith('wave-plan-')
                                      else 'review' if session_id.startswith(
                                          ('wave-review', 'pr-review'))
                                      else 'coding'))

    def _chunk_prompt(self, chunk, wave_base, notes):
        contract = (self.work / 'contract.md').read_text(encoding='utf-8')
        steering_text = '\n'.join(f"- [{n['kind']}] {n['text']}" for n in notes) or '（无）'
        return (
            f'# Wave 子任务 {chunk["id"]}：{chunk["title"]}\n\n'
            '只允许修改下列文件（其他文件一律不动）或其边界内内容：\n'
            + ''.join(f'- {f}\n' for f in chunk['files'])
            + f'\n变更预算：≤ {chunk["max_lines"]} 行 git 变更。\n\n'
            f'# 子任务说明\n{chunk["instructions"]}\n\n'
            f'# 契约（base {wave_base}）\n{contract}\n\n'
            f'# Steering 约束（必须遵守）\n{steering_text}\n'
            '仓库 AGENTS.md 已自动加载，请严格遵守。不要执行 git push 或创建 PR。')

    # -- validation / patch ---------------------------------------------------

    def _stage_chunk(self, worktree, wave_base):
        """One isolated staged index; scope, budget and patch read the exact
        same staged bytes (worktree edits + worker commits)."""
        return stage(worktree, f'{worktree}.stage-index')

    def _validate_chunk(self, chunk, row, worktree, wave_base, env=None):
        env = env or self._stage_chunk(worktree, wave_base)
        touched = staged_paths(worktree, wave_base, env)
        outside = sorted(touched - set(chunk['files']))
        if outside:
            raise WaveExecutionError(
                f'out-of-plan changes refused: {outside} not owned by chunk {chunk["id"]}')
        lines = staged_line_count(worktree, wave_base, env)
        if lines > chunk['max_lines']:
            raise WaveExecutionError(
                f'chunk {chunk["id"]} produced {lines} changed lines > {chunk["max_lines"]}')

    def _collect_chunk_patch(self, chunk, row, worktree, wave_base, env=None):
        patch_path = f'{row["worktree"]}-patch.diff'
        env = env or self._stage_chunk(worktree, wave_base)
        staged_patch(worktree, wave_base, env, patch_path)
        self.store.set_subtask(row['id'], 'done', patch_path=patch_path)

    # -- all-or-nothing wave assembly -----------------------------------------

    def _recollect_missing_patches(self, wave, rows):
        """A crash between validation and patch collection leaves a 'done'
        chunk without a patch; rebuild it from the preserved worktree."""
        for chunk in wave['chunks']:
            row = rows[chunk['id']]
            if row['state'] != 'done':
                continue
            # Validate the patch is actually present on disk before trusting
            # it; a lost patch file is recomputed from the preserved scene.
            if row['patch_path'] and Path(row['patch_path']).is_file():
                continue
            worktree = Path(row['worktree'])
            if not (worktree / '.git').exists():
                raise WaveExecutionError(
                    f'chunk {chunk["id"]} is done but its worktree scene is gone; '
                    'cannot rebuild the patch — refusing to guess')
            self._collect_chunk_patch(chunk, row, worktree, row['base_head'])

    def _apply_wave(self, wave, rows, wave_base, notes):
        index = wave['index']
        recorded = self.store.get_apply(self.run_id, index)
        head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        if recorded and recorded['adopted']:
            if head == recorded['proposal_head']:
                self._post_adopt(wave, rows, notes, recorded)
                return
            later = [a for a in self.store.applies(self.run_id)
                     if a['adopted'] and a['wave'] > index]
            if later and head == later[-1]['proposal_head']:
                # This wave is part of a validated adopted chain whose later
                # wave head is current: recover bookkeeping, never re-run.
                self._post_adopt(wave, rows, notes, recorded)
                return
            raise WaveExecutionError(
                f'wave {index} already adopted at {recorded["proposal_head"]} but the '
                f'worktree head is {head}; refusing to guess the intended state')
        dirty = _git(self.wt, 'status', '--porcelain', check=False).stdout.strip()
        if dirty:
            raise WaveExecutionError(
                f'parent worktree {self.wt} is dirty; refusing to assemble wave {index}')
        patches = []
        for chunk in sorted(wave['chunks'], key=lambda c: c['id']):
            row = rows[chunk['id']]
            if row['state'] == 'applied':
                continue  # already adopted in a previous attempt
            if row['state'] != 'done':
                raise WaveExecutionError(
                    f'wave barrier violated: chunk {chunk["id"]} is {row["state"]}')
            patches.append((chunk['id'], row))
        declares_empty = all(chunk.get('expects_no_change')
                             for chunk in wave['chunks'] if rows[chunk['id']]['state'] != 'applied')
        parent_head = recorded['parent_head'] if recorded else head
        if head != parent_head:
            if recorded and recorded['proposal_head'] and head == recorded['proposal_head']:
                # Crash after commit-to-parent, before SQLite finalization:
                # recover by adopting the already-present commit.
                self.store.save_apply(self.run_id, index, parent_head,
                                      proposal_head=head, adopted=1)
                self._post_adopt(wave, rows, notes,
                                 {'parent_head': parent_head, 'proposal_head': head})
                return
            raise WaveExecutionError(
                f'parent head moved during wave {index} assembly '
                f'({parent_head} -> {head}); refusing stale assembly')
        if recorded and not recorded['adopted'] and recorded['proposal_head'] and \
                _git(self.repo, 'cat-file', '-e',
                     f'{recorded["proposal_head"]}^{{commit}}',
                     check=False).returncode == 0:
            # Crash before the fast-forward: reuse the EXACT prepared
            # proposal commit, never a new assembly or scene removal.
            proposal = recorded['proposal_head']
            if proposal != parent_head:
                _git(self.wt, 'merge', '--ff-only', proposal)
            self.store.save_apply(self.run_id, index, parent_head,
                                  proposal_head=proposal, adopted=1)
            self._post_adopt(wave, rows, notes,
                             {'parent_head': parent_head, 'proposal_head': proposal})
            return
        proposal = self._assemble(index, parent_head, patches, declares_empty)
        self.store.save_apply(self.run_id, index, parent_head,
                              proposal_head=proposal, adopted=0)
        # Re-check staleness, then fast-forward the real worktree exactly once.
        current = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        if current != parent_head:
            raise WaveExecutionError(
                f'parent head moved before adoption ({parent_head} -> {current}); '
                'refusing to fast-forward a stale assembly')
        if proposal != parent_head:
            _git(self.wt, 'merge', '--ff-only', proposal)
        self.store.save_apply(self.run_id, index, parent_head,
                              proposal_head=proposal, adopted=1)
        self._post_adopt(wave, rows, notes,
                         {'parent_head': parent_head, 'proposal_head': proposal})

    def _assemble(self, index, parent_head, patches, declares_empty):
        """Commit the proposal on a detached assembly worktree at the known
        parent head; conflicts refuse the whole wave. Empty patches are
        skipped; a fully empty wave needs an explicit expects_no_change
        declaration (no empty commit, no empty git apply)."""
        applicable = []
        for chunk_id, row in patches:
            data = Path(row['patch_path']).read_bytes() if row['patch_path'] else b''
            if data:
                applicable.append((chunk_id, row))
        if not applicable:
            if declares_empty:
                return parent_head  # legitimate declared-empty wave boundary
            raise WaveExecutionError(
                f'wave {index} produced no patch without a structured '
                'expects_no_change declaration; refusing an empty wave')
        # A previous failed collision's assembly worktree is scene evidence:
        # never remove it; allocate a unique alternate directory instead.
        run_dir = self.runs_dir / f'run-{self.run_id}'
        assembly = run_dir / f'assemble-w{index}'
        if (assembly / '.git').exists():
            assembly = Path(tempfile.mkdtemp(
                prefix=f'assemble-w{index}-retry-', dir=str(run_dir)))
        _git(self.repo, 'worktree', 'add', '--detach', str(assembly), parent_head)
        for _, row in applicable:
            _run(['git', 'apply', '--index', str(row['patch_path'])], assembly)
        _git(assembly, 'commit', '-m', f'wave {self.run_id}/w{index}')
        return _git(assembly, 'rev-parse', 'HEAD').stdout.strip()

    def _post_adopt(self, wave, rows, notes, apply_record):
        index = wave['index']
        for chunk in wave['chunks']:
            row = rows[chunk['id']]
            if row['state'] != 'applied':
                self.store.set_subtask(row['id'], 'applied')
        if notes:
            self._mark_steering_applied(index, notes)
        self.last_apply = {'run_id': self.run_id, 'wave': index, **apply_record,
                           'chunks': [c['id'] for c in wave['chunks']]}
        # Worker worktrees are kept (#198): review/hotfix need the exact
        # scene at least until the gate is finalized.

    # -- steering: claimed once at wave entry, shared, exact-ID finalize -----

    def _wave_steering(self, wave):
        """Claimed ONCE at wave entry (one BEGIN IMMEDIATE: notes -> in_wave
        + exact selection + boundary marker), shared by every worker prompt;
        a resume re-reads the exact claimed IDs (mid-wave additions belong to
        the next Wave, including retries)."""
        if self.store.has_steering_claim(self.run_id, wave):
            note_ids = self.store.steering_ids(self.run_id, wave)
        else:
            note_ids = self.steering.claim_for_wave(self.run_id, wave)
        return self.steering.load(note_ids)

    def _mark_steering_applied(self, wave, notes):
        """Finalize ONLY the exact note IDs this Wave actually consumed."""
        self.steering.finalize(wave, notes)
        ids = [note['id'] for note in notes]
        self.store.mark_steering_applied(self.run_id, wave, ids)

    # -- gate / progress / publish -------------------------------------------
    # ``_wave_gate`` lives in WaveJournalMixin (wave_journal) to keep this
    # module within the 600-line policy; the public API is unchanged.

    def _save_session(self, session_id, cwd, entry, prompt, evidence, session_dir=None):
        self.store.save_session(session_id, cwd,
                                backend=(entry or {}).get('backend') or 'pi',
                                model=(entry or {}).get('model') or '',
                                prompt_path=str(prompt), evidence_path=str(evidence),
                                session_dir=session_dir)

    def completed_result(self):
        """Reuse the identity-matched applied run (exact job, or same issue,
        contract, task/revision and resolved scope) to resume publishing."""
        if not self.contract_fp:
            self.contract_fp = self._contract_fingerprint()
        row = self.store.applied_run_for_identity(
            self.issue, self.contract_fp, self.job_id, str(self.wt))
        if not row:
            # Same-job fallback: also require the current contract fingerprint
            # and the exact resolved worktree scope (NULL = legacy same-job row).
            row = self.store.applied_run_for_job(self.issue, self.job_id)
            if row and (row['contract_fp'] != self.contract_fp or
                        row['worktree_scope'] not in (None, str(self.wt))):
                row = None
        if not row:
            return None
        try:
            result = json.loads(row['result']) if row['result'] else {}
        except ValueError:
            result = {}
        head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        if not head:
            return None
        final = result.get('head')
        if final:
            if _git(self.repo, 'cat-file', '-e', f'{final}^{{commit}}',
                    check=False).returncode != 0:
                return None
            if _git(self.repo, 'merge-base', '--is-ancestor', final, head,
                    check=False).returncode != 0:
                return None
        return {**result, 'head': head, 'run_id': row['id']}

    def _publish(self):
        head = _git(self.wt, 'rev-parse', 'HEAD').stdout.strip()
        return {'status': 'applied', 'head': head,
                'run_id': self.run_id, 'limitations': sorted(set(self.limitations))}
