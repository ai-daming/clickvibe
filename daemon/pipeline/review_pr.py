"""Final PR review gate (#198, PR scope): strong-model review + hotfix.
Subclasses the SAME strict Wave ``ReviewGate``; only the scope differs.
Frozen tuple per round: {PR number, exact base/head SHA, PR target branch,
expected owned branch, contract store+legacy fingerprints, task/job
identity, worktree scope}. A pure observe step reads the FULL live state
(gh facts — ``OPEN`` case-insensitive, exact number, head/base branch
names, ``isCrossRepository`` false, 40-hex OIDs — plus ls-remote base/head
objects, local clean head, the LAST ``CONTRACT_READY``/``CODING_BASE``
entries, running job at the current task revision) before/after every
model call and repair and immediately before/after the ff and push; any
mismatch = WAIT hold; base drift never approves.

Recovery: a pending ``pr_repairs`` intent is validated against the exact
contract/base/PR and finished (ff/push) or held; a recovered repair head
RE-ENTERS the strict reviewer — only an exactly matching durable APPROVE
is reused. Repair deltas are binary-safe, private-index, forward-only;
plain push, never force; Wave history untouched.

Every attempt is appended to the shared ``review_reports`` store (scope
``pr``, ``wave`` NULL, legacy full contract fingerprint as ``contract``),
plus append-only JSON/Markdown archives and one dated numbered
``stage='review'`` verdict event per actual attempt (#192).
``VERDICT=APPROVE`` is the only passing result, emitted with the tuple
frozen in the persisted report — never recomputed afterwards.
"""
import argparse
import json
import os
import subprocess
import sys
import tempfile
import uuid
from pathlib import Path

from pipeline.review_gate import (RESUME_THINKING, ReviewGate, repo_relative,
                                  safe_findings, safe_str)
from pipeline.review_pr_repair import (PrRepairJournal, applied_run,
                                       apply_delta_to_head, binary_delta,
                                       chain_end, contract_state, fetch_named,
                                       gh_facts, ls_remote, recover)
from pipeline.review_report import emit_review_event, render_markdown as _render
from pipeline.review_runtime import (EDITABLE_SOURCE_BUDGET, context_drift,
                                     create_review_worktree, db_identity,
                                     hotfix_feedback, legacy_contract_fingerprint,
                                     parse_review, render_prompt, verify_detached,
                                     save_full_diff)
from pipeline.review_store import ReviewReportStore
from pipeline.wave_agent import AgentRunError, entry_from_env, resolve_pi_session
from pipeline.wave_exec import WaveExecutor
from pipeline.wave_journal import (GATE_HOLD_EXIT, WaveExecutionError,
                                   WaveHoldError, _git)
from pipeline.wave_store import contract_fingerprint as store_contract_fp
from pipeline.process_identity import is_alive as process_is_alive

SHA_LEN = 40


class _PrReports:
    """Facade: PR rows use scope='pr' with a NULL wave (SQL ``IS ?``)."""
    def __init__(self, store):
        self.store = store

    def attempts(self, run_id, wave):
        return self.store.attempts(run_id, None, scope='pr')

    def attach_repair(self, run_id, wave, repair):
        return self.store.attach_repair(run_id, None, repair, scope='pr')

    def __getattr__(self, name):
        return getattr(self.store, name)


class PrReviewGate(ReviewGate):
    """``ReviewGate`` re-scoped to the final PR tuple; repair spans Waves."""
    def __init__(self, executor, pr, branch, base, gh_repo, facts, expected):
        super().__init__(executor)
        self.pr, self.branch, self.base = pr, branch, base
        self.gh_repo = gh_repo
        self.expected = expected  # {legacy_fp} frozen at entry
        self.frozen_base = facts['baseRefOid']
        self.reports = _PrReports(ReviewReportStore(executor.store.path))
        self.journal = PrRepairJournal(executor.store.path)
        self.review_root = executor.runs_dir / f'run-{executor.run_id}' / 'pr-review'
        self.review_root.mkdir(parents=True, exist_ok=True)

    def observe(self, expected_head=None, expected_legacy=None,
                expected_local=None):
        """One pure fresh-state read; returns (problems, observation).
        ``expected_local`` pins the named LOCAL head independently of the
        PR/remote head (pre-push the local corrected head is legitimately
        NEW while PR+remote are still OLD)."""
        ex = self.ex
        facts = gh_facts(self.pr, ex.wt, self.gh_repo) or {}
        problems = [] if facts else ['gh pr view unavailable']
        if (facts.get('state') or '').upper() != 'OPEN':
            problems.append(f'PR state is {facts.get("state")!r}, expected OPEN')
        if facts.get('number') != self.pr:
            problems.append(f'PR number mismatch: {facts.get("number")!r}')
        if facts.get('headRefName') != self.branch:
            problems.append(f"PR head branch is {facts.get('headRefName')!r}, "
                            f'expected {self.branch!r}')
        if facts.get('baseRefName') != self.base:
            problems.append(f"PR target is {facts.get('baseRefName')!r}, "
                            f'expected {self.base!r}')
        if facts.get('isCrossRepository') is not False:
            problems.append('PR is not a same-repository owned branch')
        base_oid, head_oid = facts.get('baseRefOid'), facts.get('headRefOid')
        for name, value in (('baseRefOid', base_oid), ('headRefOid', head_oid)):
            if not (isinstance(value, str) and len(value) == SHA_LEN):
                problems.append(f'PR {name} unreadable: {value!r}')
        remote_base_oid = ls_remote(ex.repo, f'refs/heads/{self.base}')
        remote_head_oid = ls_remote(ex.repo, f'refs/heads/{self.branch}')
        if remote_base_oid is None or remote_head_oid is None:
            problems.append('remote target/owned branch unreadable')
        if base_oid and base_oid != remote_base_oid:
            problems.append(f'PR base {base_oid} != remote target {remote_base_oid}')
        if head_oid and head_oid != remote_head_oid:
            problems.append(f'PR head {head_oid} != remote branch {remote_head_oid}')
        if expected_head and head_oid != expected_head:
            problems.append(f'PR head {head_oid} != expected {expected_head}')
        if expected_legacy is None:
            expected_legacy = self.expected['legacy_fp']
        if legacy_contract_fingerprint(ex.work) != expected_legacy:
            problems.append('contract/decision package changed since freeze')
        identity = None
        if ex.job_id:
            identity = db_identity(ex.store.path, ex.job_id, required=True)
            if identity.get('job_state') != 'running':
                problems.append(f'job state is {identity.get("job_state")!r}, '
                                'expected running')
            if identity.get('job_revision') != identity.get('task_revision'):
                problems.append(f'task was superseded (job '
                                f'{identity.get("job_revision")} vs task '
                                f'{identity.get("task_revision")})')
        local = _git(ex.wt, 'rev-parse', 'HEAD', check=False).stdout.strip()
        dirty = _git(ex.wt, 'status', '--porcelain', check=False).stdout.strip()
        if dirty:
            problems.append(f'PR worktree dirty: {dirty[:200]}')
        expected_local_oid = expected_local or head_oid
        if expected_local_oid and local and expected_local_oid != local:
            problems.append(f'local head {local} != expected '
                            f'{expected_local_oid}')
        return problems, {'facts': facts, 'remote_base': remote_base_oid,
                          'remote_head': remote_head_oid, 'local_head': local,
                          'identity': identity}

    def _fresh_problems(self, diff_base, expected_head, legacy_fp,
                        expected_local=None):
        problems, observation = self.observe(expected_head, legacy_fp,
                                             expected_local)
        facts = observation['facts']
        if facts.get('baseRefOid') and facts['baseRefOid'] != diff_base:
            problems.append(f"PR base moved to {facts['baseRefOid']} (frozen "
                            f'{diff_base}) — real base drift; holding')
        self.last_observation = observation
        return problems

    def _coding_base_stale(self, diff_base):
        """The pinned target base must still match the recorded CODING_BASE
        at review start; any divergence is an explicit stale hold."""
        from pipeline.review_pr_repair import last_state_value
        recorded = last_state_value(Path(self.ex.work) / 'state.env',
                                    'CODING_BASE')
        return ([] if not recorded or recorded == diff_base else
                [f'recorded CODING_BASE {recorded} != frozen PR base '
                 f'{diff_base}; stale review state'])

    def _freeze(self, wave_index, head):
        ex = self.ex
        return {'wave': 'pr', 'head': head, 'diff_base': self.frozen_base,
                'run_base': ex.store.run(ex.run_id)['base_head'],
                'contract_fingerprint': ex.contract_fp,
                'legacy_contract_fingerprint': self.expected['legacy_fp'],
                'coding_base': None,
                'remote_base': ls_remote(ex.repo, f'refs/heads/{self.base}'),
                'job_identity': db_identity(ex.store.path, ex.job_id),
                'worktree_scope': str(ex.wt), 'round': None}

    def _post_drift(self, before, worktree, head):
        drift = []
        try:
            verify_detached(worktree, head)
        except WaveHoldError as exc:
            drift.append(str(exc))
        try:
            drift.extend(self._fresh_problems(before['diff_base'],
                                              before['head'],
                                              before['legacy_contract_fingerprint']))
            current = self._local_head()
            if current != head:
                drift.append(f'local head moved {head} -> {current}')
            drift.extend(self._coding_base_stale(before['diff_base']))
            drift.extend(context_drift(before, self._freeze('pr', current)))
        except WaveHoldError as exc:
            # A failed fresh freeze (racing revision, unreadable remote) is
            # itself drift evidence — the actual attempt report is retained.
            drift.append(f'fresh freeze unavailable: {exc}')
        return drift

    def _local_head(self):
        return _git(self.ex.wt, 'rev-parse', 'HEAD').stdout.strip()

    def _review_call(self, wave_index, head, frozen, round_no):
        ex = self.ex
        problems = self._fresh_problems(
            frozen['diff_base'], head, frozen['legacy_contract_fingerprint'])
        problems += self._coding_base_stale(frozen['diff_base'])
        if problems:
            raise WaveHoldError(f'pr review preflight failed: {"; ".join(problems)}')
        worktree = create_review_worktree(ex.repo, self.review_root, head,
                                          f'pr-round{round_no}')
        verify_detached(worktree, head)
        diff_path = self.review_root / f'pr-round{round_no}-diff.patch'
        _, diff_stat = save_full_diff(ex.repo, frozen['diff_base'], head,
                                      str(diff_path))
        prompt = self.review_root / f'pr-round{round_no}-review-prompt.md'
        prompt.write_text(render_prompt(
            f'PR #{self.pr}（base {self.base}）', frozen,
            (ex.work / 'contract.md').read_text(encoding='utf-8'),
            self._agents_md(), diff_path, diff_stat, EDITABLE_SOURCE_BUDGET),
            encoding='utf-8')
        evidence = self.review_root / f'pr-round{round_no}-review-evidence.ndjson'
        session = f'pr-review-r{ex.run_id}-round{round_no}-{uuid.uuid4().hex[:8]}'
        entry = {**(entry_from_env('PIPELINE_REVIEW') or {}), 'readonly': True}
        agent = ex.agent_factory(prompt, worktree, session, entry, evidence)
        result = agent.run()
        if result.get('limitation'):
            ex.limitations.append(f'pr review: {result["limitation"]}')
        return {'parsed': parse_review(result['text']), 'worktree': worktree,
                'diff_path': diff_path, 'session': session}

    def _agents_md(self):
        path = Path(self.ex.repo) / 'AGENTS.md'
        return path.read_text(encoding='utf-8') if path.is_file() \
            else '（目标仓库无 AGENTS.md）'

    def _route(self, actionable, wave_index=None):
        owners = {}
        for record in self.ex.store.applies(self.ex.run_id):
            for row in self.ex.store.subtasks(self.ex.run_id, record['wave']):
                for name in json.loads(row['files']):
                    owners.setdefault(name, set()).add(row['id'])
        routing, unroutable = {}, []
        for finding in actionable:
            targets = set()
            for path in finding.get('files') or []:
                if not repo_relative(path):
                    unroutable.append({'finding': finding.get('summary'),
                                       'file': path,
                                       'reason': 'not an exact '
                                                 'repository-relative path'})
                    continue
                matched = owners.get(path, set())
                if not matched:
                    unroutable.append({'finding': finding.get('summary'),
                                       'file': path,
                                       'reason': 'no Wave chunk owns this file'})
                elif len(matched) > 1:
                    unroutable.append({'finding': finding.get('summary'),
                                       'file': path,
                                       'reason': f'ambiguous owners across '
                                                 f'Waves: {sorted(matched)}'})
                else:
                    targets |= matched
            for row_id in targets:
                routing.setdefault(row_id, []).append(finding)
        return routing, unroutable

    def _rows(self):
        rows = {}
        for record in self.ex.store.applies(self.ex.run_id):
            for row in self.ex.store.subtasks(self.ex.run_id, record['wave']):
                rows[row['id']] = (record['wave'], row)
        return rows

    def _hotfix(self, wave_index, round_no, routing, adopted_tip, frozen,
                json_path):
        ex = self.ex
        existing = self.journal.prepared(ex.run_id)
        if existing:
            raise WaveHoldError(f'pr review holds a prepared hotfix intent '
                                f'(expected_old_head='
                                f'{existing["expected_old_head"]}); reconcile first')
        drift = self._fresh_problems(
            frozen['diff_base'], adopted_tip, frozen['legacy_contract_fingerprint'])
        drift += self._coding_base_stale(frozen['diff_base'])
        if drift:
            raise WaveHoldError(f'pr context drifted before hotfix: {drift}')
        rows = {row_id: pair[1] for row_id, pair in self._rows().items()}
        plans = []
        for row_id, findings in sorted(routing.items()):
            row = rows[row_id]
            session = ex.store.session(row['session_id'])
            if not session or (session.get('backend') or 'pi') != 'pi':
                raise WaveHoldError(f'chunk {row["chunk_id"]}: hotfix requires '
                                    'the proven original pi session')
            resolve_pi_session(row['session_id'], session.get('session_dir'),
                               session.get('cwd'))
            if row['state'] == 'running' and row['pid'] and \
                    process_is_alive(row['pid'], row['process_marker']):
                raise WaveHoldError(f'chunk {row["chunk_id"]} worker pid '
                                    f'{row["pid"]} is known-live; reconcile first')
            source = row['patch_path']
            if not source or not Path(source).is_file():
                raise WaveHoldError(f'chunk {row["chunk_id"]} has no validated '
                                    'patch to archive')
            archived = self.review_root / f'pr-round{round_no}-{row["chunk_id"]}-old.patch'
            archived.write_bytes(Path(source).read_bytes())  # BEFORE resume
            plans.append((row, archived,
                          hotfix_feedback(json.loads(row['files']), findings)))
        contract = f'{self.expected["legacy_fp"]}:{self.frozen_base}'
        repair_id = self.journal.prepare(
            ex.run_id, round_no, adopted_tip,
            [row['chunk_id'] for row, _, _ in plans], contract, self.pr)
        self.reports.attach_repair(ex.run_id, None,
                                   {'intent': 'pr-hotfix', 'round': round_no,
                                    'expected_old_head': adopted_tip})
        self._update_attempt_file(json_path, {'hotfix_intent':
                                              {'round': round_no,
                                               'expected_old_head': adopted_tip}})
        resumed = []
        try:
            for row, _, feedback in plans:
                result = ex.resume_subtask(row['session_id'], feedback,
                                           RESUME_THINKING)
                resumed.append({'chunk': row['chunk_id'],
                                'session_id': row['session_id'],
                                'resumed': result.get('resumed', False)})
        except (WaveHoldError, WaveExecutionError, AgentRunError) as exc:
            self.journal.update(repair_id, state='failed', detail=str(exc))
            self.reports.attach_repair(ex.run_id, None,
                                       {'intent': 'pr-hotfix-failed',
                                        'round': round_no, 'error': str(exc)})
            self._update_attempt_file(json_path, {'hotfix_failed': str(exc)})
            raise WaveHoldError(f'pr hotfix resume failed (round {round_no}): '
                                f'{exc}; no new session started') from exc
        fresh = {row_id: pair[1] for row_id, pair in self._rows().items()}
        deltas = []
        with tempfile.TemporaryDirectory(prefix='pr-repair-',
                                         dir=str(self.review_root)) as workdir:
            for row, archived, _ in plans:
                new_row = fresh[row['id']]
                new_patch = new_row['patch_path']
                if not new_patch or not Path(new_patch).is_file():
                    self.journal.update(repair_id, state='failed',
                                        detail=f'{row["chunk_id"]}: resume '
                                               'produced no patch')
                    raise WaveHoldError(f'chunk {row["chunk_id"]}: the resumed '
                                        'session produced no refreshed patch')
                chunk_tree = _git(ex.repo, 'rev-parse',
                                  f'{new_row["base_head"]}^{{tree}}').stdout.strip()
                delta = binary_delta(ex.repo, workdir, chunk_tree,
                                     archived.read_bytes(),
                                     Path(new_patch).read_bytes(),
                                     row['chunk_id'])
                if delta:
                    deltas.append((row['chunk_id'], delta))
            head_tree = _git(ex.repo, 'rev-parse',
                             f'{adopted_tip}^{{tree}}').stdout.strip()
            new_tree = apply_delta_to_head(ex.repo, head_tree, deltas, workdir) \
                if deltas else head_tree
        if new_tree == head_tree:
            self.journal.update(repair_id, state='noop',
                                detail='no overall change with actionable '
                                       'findings')
            self.reports.attach_repair(ex.run_id, None,
                                       {'intent': 'pr-hotfix-noop',
                                        'round': round_no})
            self._update_attempt_file(json_path, {'hotfix': [], 'hotfix_noop':
                                                  'no change with actionable '
                                                  'findings'})
            raise WaveHoldError('pr repair produced no change with actionable '
                                'findings; holding with the preserved scene')
        commit = _git(ex.repo, 'commit-tree', new_tree, '-p', adopted_tip,
                      '-m', f'pr review repair run-{ex.run_id} '
                      f'r{round_no}').stdout.strip()
        self.journal.update(repair_id, proposed_head=commit)
        self._advance(repair_id, adopted_tip, commit)
        actions = [{**action, 'round': round_no, 'head': commit}
                   for action in resumed]
        self.reports.attach_repair(ex.run_id, None,
                                   {'intent': 'pr-hotfix-applied',
                                    'round': round_no, 'head': commit,
                                    'actions': actions})
        self._update_attempt_file(json_path, {'hotfix': actions})
        return actions

    def _advance(self, repair_id, old, new):
        """ff/push transitions, each validated against the full frozen context
        immediately before/after (plain push, never force)."""
        ex = self.ex
        frozen = self._freeze('pr', old)
        problems = self._fresh_problems(
            frozen['diff_base'], old, frozen['legacy_contract_fingerprint'])
        problems += self._coding_base_stale(frozen['diff_base'])
        if problems or self.last_observation['remote_head'] != old:
            self.journal.update(repair_id, state='blocked', detail=str(problems))
            raise WaveHoldError(f'pr repair pre-ff state unsafe: {problems}')
        _git(ex.wt, 'merge', '--ff-only', new)
        self.journal.update(repair_id, state='ff-local')
        # Pre-push: PR + remote are legitimately still OLD while the local
        # head is the corrected NEW — pin each side independently.
        problems = self._fresh_problems(frozen['diff_base'], old,
                                        frozen['legacy_contract_fingerprint'],
                                        expected_local=new)
        if problems or self.last_observation['local_head'] != new or \
                self.last_observation['remote_head'] != old:
            self.journal.update(repair_id, state='blocked',
                                detail='post-ff state unexpected')
            raise WaveHoldError('pr repair post-ff state unsafe: '
                                f'{problems or "unexpected refs"}')
        result = subprocess.run(['git', '-C', str(ex.wt), 'push', 'origin',
                                 self.branch], capture_output=True, text=True)
        if result.returncode != 0:
            self.journal.update(repair_id, state='ff-local',
                                detail=f'push failed: {result.stderr[:300]}')
            raise WaveHoldError('plain push of the pr repair failed: '
                                f'{result.stderr.strip()[:400]}')
        problems = self._fresh_problems(
            frozen['diff_base'], new, frozen['legacy_contract_fingerprint'])
        if problems or self.last_observation['remote_head'] != new or \
                self.last_observation['local_head'] != new:
            self.journal.update(repair_id, state='ff-local',
                                detail='post-push state unexpected')
            raise WaveHoldError(f'pr repair post-push state unsafe: {problems}')
        self.journal.update(repair_id, state='applied')

    def _persist_round(self, wave_index, round_no, frozen, parsed, checks,
                       runtime, drift, evidence, verdict, diff_path,
                       hold_reason=None, blocked=False, unroutable=None):
        ex = self.ex
        report = parsed['report'] or {}
        identity = frozen['job_identity'] or {}
        data = {
            'approved': verdict == 'APPROVE', 'verdict': verdict,
            'pr': self.pr, 'round': round_no,
            'base': frozen['diff_base'], 'head': frozen['head'],
            'scope_label': f'PR #{self.pr}（base {self.base}）',
            'branch': self.branch, 'base_branch': self.base,
            'scope': frozen, 'verdict_text': parsed['verdict'],
            'parse_error': parsed['error'],
            'findings': safe_findings(report),
            'tests': runtime['results'],
            'runtime_selected': runtime['selected'],
            'missing_required': runtime.get('missing_required') or [],
            'no_tests_reason': runtime.get('no_tests_reason'),
            'contract_acceptance': safe_str(report, 'contract_acceptance'),
            'scope_audit': safe_str(report, 'scope_audit'),
            'breaker': safe_str(report, 'breaker'),
            'checks': checks,
            'post_review_drift': drift, 'checked': not drift,
            'blocked': blocked, 'hold_reason': hold_reason,
            'unroutable': unroutable or [], 'hotfix': [],
            'contract_legacy': frozen['legacy_contract_fingerprint'],
            'contract_store': frozen['contract_fingerprint'],
            'worktree_scope': frozen['worktree_scope'],
        }
        private = {**data, 'claimed_tests': runtime['claimed'],
                   'gate_evidence': evidence, 'diff_path': str(diff_path)}
        json_path = self.review_root / f'pr-round{round_no}-review.json'
        json_path.write_text(json.dumps(private, ensure_ascii=False, indent=2),
                             encoding='utf-8')
        self.review_root.joinpath(f'pr-round{round_no}-review.md').write_text(
            _render(private), encoding='utf-8')
        emit_review_event(os.environ.get('PIPELINE_EVENT_FILE'), self.pr,
                          round_no, frozen['head'], frozen['diff_base'],
                          'APPROVE' if data['approved'] and not drift
                          else (verdict if verdict in ('CHANGES_REQUIRED',
                                                       'WAIT') else 'WAIT'))
        report_id = self.reports.record(
            'pr', round_no, frozen['diff_base'], frozen['head'],
            frozen['legacy_contract_fingerprint'],
            task_id=identity.get('task_id'), job_id=identity.get('job_id'),
            run_id=ex.run_id, wave=None, pr=self.pr,
            task_revision=(int(identity['task_revision'])
                           if identity.get('task_revision') is not None else None),
            verdict=verdict, data=data, markdown=_render(private))
        return report_id, json_path

    def _summary(self, report_id, round_no, frozen, head, parsed, checks,
                 runtime, hotfix_log):
        return {'approved': True, 'verdict': 'APPROVE', 'report_id': report_id,
                'pr': self.pr, 'branch': self.branch, 'base_branch': self.base,
                'wave': 'pr', 'round': round_no,
                'diff_base': frozen['diff_base'], 'head': head,
                'contract_fingerprint': frozen['contract_fingerprint'],
                'legacy_contract_fingerprint': frozen['legacy_contract_fingerprint'],
                'job_identity': frozen['job_identity'],
                'worktree_scope': frozen['worktree_scope'],
                'findings': [], 'checks': checks,
                'tests': runtime['results'],
                'runtime_selected': runtime['selected'],
                'no_tests_reason': runtime.get('no_tests_reason'),
                'post_review_drift': [], 'hold_reason': None,
                'contract_acceptance': safe_str(parsed['report'],
                                                'contract_acceptance'),
                'scope_audit': safe_str(parsed['report'], 'scope_audit'),
                'breaker': safe_str(parsed['report'], 'breaker'),
                'hotfix': hotfix_log}

    def _finish(self, wave_index, state, reason):
        # The Wave run is already applied; a PR hold never rewrites it.
        print(f'PR_REVIEW_{state.upper()}: {reason}', file=sys.stderr)


def main(argv=None):
    parser = argparse.ArgumentParser(prog='review_pr')
    parser.add_argument('--work', required=True)
    parser.add_argument('--wt', required=True)
    parser.add_argument('--git-repo', required=True)
    parser.add_argument('--gh-repo', required=True)
    parser.add_argument('--branch', required=True)
    parser.add_argument('--base', required=True)
    parser.add_argument('--issue', required=True)
    parser.add_argument('--pr', required=True, type=int)
    parser.add_argument('--round', required=True, type=int)
    parser.add_argument('--output', required=True)
    parser.add_argument('--output-md')
    parser.add_argument('--recover', action='store_true')
    args = parser.parse_args(argv)

    db_path = os.environ.get('PIPELINE_GUARD_DB')
    initial = {'legacy_fp': None, 'base': None, 'head': None}

    def finish(verdict, summary=None, code=0):
        """Emit the EXACT tuple frozen in the persisted report/summary."""
        tuple_ = {'VERDICT': verdict, 'REVIEW_PR': str(args.pr),
                  'REVIEW_ROUND': args.round, 'REVIEW_CONTRACT': initial['legacy_fp'],
                  'REVIEW_BASE': initial['base'], 'REVIEW_HEAD': initial['head'],
                  'CODING_HEAD': initial['head']}
        if summary:
            tuple_.update({'REVIEW_CONTRACT': summary['legacy_contract_fingerprint'],
                           'REVIEW_BASE': summary['diff_base'],
                           'REVIEW_HEAD': summary['head'], 'CODING_HEAD': summary['head']})
        Path(args.output).write_text(
            json.dumps({k: v for k, v in tuple_.items() if v is not None},
                       ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
        if args.output_md:
            Path(args.output_md).write_text(
                (_render(summary) if summary else '') +
                f'\nPIPELINE_VERDICT: {verdict}\n', encoding='utf-8')
        return code

    try:
        if not db_path:
            raise WaveHoldError('PIPELINE_GUARD_DB missing; the PR review '
                                'requires the daemon run context')
        contract_path = Path(args.work) / 'contract.md'
        if not contract_path.is_file():
            raise WaveHoldError(f'missing {contract_path}')
        executor = WaveExecutor(repo=args.git_repo, wt=args.wt, work=args.work,
                                issue=args.issue, base=args.base,
                                db_path=db_path,
                                job_id=int(os.environ.get('PIPELINE_GUARD_JOB')
                                           or 0) or None,
                                event_file=os.environ.get('PIPELINE_EVENT_FILE'))
        executor.contract_fp = store_contract_fp(
            contract_path.read_text(encoding='utf-8'))
        executor.run_id = applied_run(executor)['id']
        end = chain_end(executor.store, args.git_repo, executor.run_id)
        legacy = contract_state(args.work)
        initial['legacy_fp'] = legacy
        gate_reports = _PrReports(ReviewReportStore(db_path))
        facts = gh_facts(args.pr, args.wt, args.gh_repo)
        if facts is None or (facts.get('state') or '').upper() != 'OPEN':
            raise WaveHoldError(f'PR #{args.pr} is not open; refusing review')
        initial['base'] = facts.get('baseRefOid')
        initial['head'] = facts.get('headRefOid')
        fetch_named(args.git_repo, args.base)
        remote = ls_remote(args.git_repo, f'refs/heads/{args.branch}')
        local = _git(args.wt, 'rev-parse', 'HEAD').stdout.strip()
        # PR head must equal the observed remote; the LOCAL head is then
        # validated from the durable journal, never from this comparison.
        if remote is None or facts.get('headRefOid') != remote:
            raise WaveHoldError('PR head != observed remote branch; refusing')
        expected = {'legacy_fp': legacy}
        outcome = recover(executor, args, end, local, remote, legacy,
                          gate_reports, facts.get('baseRefOid'))
        if outcome['action'] == 'hold':
            raise WaveHoldError(outcome['reason'])
        if outcome['action'] == 'approve':
            return finish('APPROVE', outcome['summary'], 0)
        local = outcome['local']  # recovered repair head or the chain end
        gate = PrReviewGate(executor, args.pr, args.branch, args.base,
                            args.gh_repo, facts, expected)
        evidence = {'pr': args.pr, 'branch': args.branch, 'run_id': executor.run_id,
                    'base_branch': args.base, 'recover': args.recover}
        gate_result = gate.gate('pr', local, evidence)
        summary = gate_result['review'] if isinstance(gate_result, dict) \
            else gate_result
        return finish('APPROVE', summary, 0)
    except WaveHoldError as exc:
        print(f'PR_REVIEW_HOLD: {exc}', file=sys.stderr)
        return finish('WAIT', None, GATE_HOLD_EXIT)
    except Exception as exc:
        print(f'PR_REVIEW_ERROR: {exc}', file=sys.stderr)
        return finish('WAIT', None, 3)

if __name__ == '__main__':
    sys.exit(main())
