"""Real Wave review gate (#198): strong-model line-level diff review.

Mandatory on the normal daemon Wave workflow; bare #197 fixtures and the
``PIPELINE_WAVE_GATE_CMD`` diagnostic hook are unchanged (on the daemon the
diagnostic runs only AFTER the mandatory gate, with the exported exact
head).

Every review call: fresh unique session (never a worker session,
``usage_status='review'``), a detached exact-head checkout (clean + exact
HEAD verified before/after), the FULL diff saved to a file the model reads,
frozen context {head, diff_base = wave parent, run base, contract store+legacy
fingerprints, coding base, fresh remote base, DB task/job identity, scope}
re-checked after the model and after each hotfix (drift ⇒ checked/drift
persisted as false, hold — even on a model APPROVE). ``AgentRunError``
becomes a diagnostic report + hold.

Model claims are never evidence: bounded recognized-runner test commands
(tracked at the exact head, explicit targets, no shell) run inside the
detached checkout; ``git diff --check`` and the per-file ≤600 head-blob
budget are deterministic. APPROVE requires: matching text/structured
verdict, zero actionable findings, breaker explicitly NORMAL/RELEASED,
scope audit not INCOMPLETE, all required runtime tests passed (or a
justified no_tests_reason), and all deterministic checks green.

Actionable findings route — validated for ALL owners first (exact
repository-relative path equality, case-sensitive; ambiguous/unknown
paths refuse) — then a durable hotfix intent (repair journal row) is
persisted BEFORE any worker resume; each owner needs a proven pi session
(``resolve_pi_session``) and no known-live worker. At most MAX_ROUNDS
review calls per wave (first included ⇒ max-1 hotfixes), counted from the
persisted review_reports rows; exhaustion ⇒ run ``blocked``. Reports are
appended per round to the common ``review_reports`` store plus JSON/Markdown
files (raw NDJSON kept privately). The gate returns the exact reviewed
final head; the executor journals it. ``gate_replay_current`` /
``verify_publish_gates`` enforce that no stale evidence ever approves a
later publish.
"""
import json
import os
import subprocess
import uuid
from pathlib import Path

from pipeline.review_report import render_markdown
from pipeline.review_runtime import (ACTIONABLE, APPROVAL_BREAKERS,
                                     EDITABLE_SOURCE_BUDGET, context_drift,
                                     create_review_worktree, db_identity,
                                     hotfix_feedback, legacy_contract_fingerprint,
                                     parse_review, remote_base, render_prompt,
                                     repair_tree, repo_relative,
                                     run_runtime_tests, safe_findings,
                                     safe_list, safe_str, save_full_diff,
                                     select_runtime_tests, source_budget,
                                     verify_detached)
from pipeline.review_store import ReviewReportStore
from pipeline.wave_agent import AgentRunError, entry_from_env, resolve_pi_session
from pipeline.wave_journal import WaveExecutionError, WaveHoldError, _git
from pipeline.process_identity import is_alive as process_is_alive

RESUME_THINKING = 'low'
MAX_ROUNDS_DEFAULT = 3


def _max_rounds():
    return int(os.environ.get('PIPELINE_REVIEW_MAX_ROUNDS')
               or MAX_ROUNDS_DEFAULT)


class ReviewGate:
    """The real Wave gate; attach with ``attach_review_gate(executor)``."""

    def __init__(self, executor):
        self.ex = executor
        self.reports = ReviewReportStore(executor.store.path)

    # -- entry ----------------------------------------------------------------

    def gate(self, wave_index, head, evidence):
        self._require_clean(head)
        max_rounds = _max_rounds()
        hotfix_log = []
        while True:
            attempts = self.reports.attempts(self.ex.run_id, wave_index)
            round_no = attempts + 1
            if round_no > max_rounds:
                self._finish(wave_index, 'blocked',
                             f'wave {wave_index} review exhausted '
                             f'{max_rounds} review rounds')
                raise WaveHoldError(
                    f'wave {wave_index} review blocked after {max_rounds} '
                    f'review rounds (max-1 hotfixes); full history retained')
            before = self._freeze(wave_index, head)
            try:
                call = self._review_call(wave_index, head, before, round_no)
            except AgentRunError as exc:
                parsed = {'verdict': None, 'report': None,
                          'error': f'reviewer invocation failed: {exc}'}
                self._persist_round(wave_index, round_no, before, parsed, [],
                                    {'selected': [], 'results': [],
                                     'claimed': [], 'no_tests_reason': None},
                                    [str(exc)], evidence, 'ERROR', [])
                self._finish(wave_index, 'failed',
                             f'wave {wave_index} reviewer invocation failed')
                raise WaveHoldError(
                    f'wave {wave_index} review held (round {round_no}): '
                    f'reviewer invocation failed: {exc}') from exc
            parsed = call['parsed']
            checks = self._checks(before['diff_base'], head)
            runtime = self._runtime(head, parsed, call['worktree'])
            # Frozen context + detached git re-verified AFTER the actual
            # selected tests ran (model ran against the same scene).
            drift = self._post_drift(before, call['worktree'], head)
            actionable = self._actionable(parsed)
            ok, reason = self._approvable(parsed, runtime, checks, drift,
                                          actionable)
            routing, unroutable = self._route(actionable, wave_index)
            can_hotfix = round_no < max_rounds and not drift and \
                not parsed['error'] and \
                parsed['verdict'] not in (None, 'WAIT') and routing and \
                not unroutable
            exhausted = not ok and not can_hotfix and round_no >= max_rounds
            hold_detail = self._hold_detail(reason, unroutable, drift)
            verdict_row = 'APPROVE' if ok else ('WAIT' if drift else
                                                ('BLOCKED' if exhausted else
                                                 (parsed['verdict'] or 'INVALID')))
            report_id, json_path = self._persist_round(
                wave_index, round_no, before, parsed, checks, runtime, drift,
                evidence, verdict_row, call['diff_path'],
                hold_reason=None if ok else hold_detail, blocked=exhausted,
                unroutable=unroutable)
            if ok:
                return {'head': head,
                        'review': self._summary(report_id, round_no, before,
                                                head, parsed, checks, runtime,
                                                hotfix_log)}
            if not can_hotfix:
                if exhausted:
                    self._finish(wave_index, 'blocked',
                                 f'wave {wave_index} review exhausted '
                                 f'{max_rounds} review rounds')
                    raise WaveHoldError(
                        f'wave {wave_index} review blocked after {round_no} '
                        f'review rounds: {hold_detail}; '
                        'full history retained')
                self._finish(wave_index, 'failed',
                             f'wave {wave_index} review held at round {round_no}')
                raise WaveHoldError(
                    f'wave {wave_index} review held (round {round_no}): '
                    f'{hold_detail}')
            hotfix_log.extend(self._hotfix(wave_index, round_no, routing,
                                           head, before, json_path))
            head = _git(self.ex.wt, 'rev-parse', 'HEAD').stdout.strip()

    # -- frozen context ---------------------------------------------------------

    def _freeze(self, wave_index, head):
        ex = self.ex
        apply = ex.store.get_apply(ex.run_id, wave_index) or {}
        identity = db_identity(ex.store.path, ex.job_id, required=bool(ex.job_id))
        remote = remote_base(ex.repo, ex.base)
        if ex.job_id and not remote:
            # A real Daemon review must observe the fresh remote target base;
            # direct mocks (no job) may proceed without it.
            raise WaveHoldError(
                f'remote target base {ex.base!r} is unobservable (fresh '
                'ls-remote returned nothing); refusing review on the real '
                'daemon path')
        return {'wave': wave_index, 'head': head,
                'diff_base': apply.get('parent_head') or self._run_base(),
                'run_base': ex.store.run(ex.run_id)['base_head'],
                'contract_fingerprint': ex.contract_fp,
                'legacy_contract_fingerprint': legacy_contract_fingerprint(ex.work),
                'coding_base': os.environ.get('PIPELINE_WAVE_CODING_BASE') or None,
                'remote_base': remote,
                'job_identity': identity,
                'worktree_scope': str(ex.wt),
                'round': None}

    def _run_base(self):
        return self.ex.store.run(self.ex.run_id)['base_head']

    def _post_drift(self, before, worktree, head):
        """Re-verified AFTER the actual selected tests ran: detached git
        still exact/clean and the whole frozen context unchanged. A failed
        fresh freeze (missing/racing revision, unreadable remote) is captured
        as drift evidence instead of dropping the attempt report."""
        ex = self.ex
        drift = []
        current = _git(ex.wt, 'rev-parse', 'HEAD').stdout.strip()
        try:
            verify_detached(worktree, head)
        except WaveHoldError as exc:
            drift.append(str(exc))
        try:
            drift.extend(context_drift(before, self._freeze(
                before['wave'], current)))
        except WaveHoldError as exc:
            drift.append(f'fresh freeze unavailable: {exc}')
        return drift

    def _context_stable(self, frozen, head):
        """Drift list when the frozen context no longer matches live state
        (used before any hotfix action and immediately pre-fast-forward)."""
        return context_drift(frozen, self._freeze(frozen['wave'], head))

    def _require_clean(self, head):
        ex = self.ex
        if _git(ex.repo, 'cat-file', '-e', f'{head}^{{commit}}',
                check=False).returncode != 0:
            raise WaveHoldError(f'reviewed head {head} does not exist; holding')
        dirty = _git(ex.wt, 'status', '--porcelain', check=False).stdout.strip()
        if dirty:
            raise WaveHoldError(
                f'parent worktree {ex.wt} is dirty; refusing review on an '
                f'unexpected git state: {dirty[:300]}')

    # -- one review call ----------------------------------------------------------

    def _review_call(self, wave_index, head, frozen, round_no):
        ex = self.ex
        directory = self._review_dir()
        worktree = create_review_worktree(ex.repo, directory, head,
                                          f'w{wave_index}-round{round_no}')
        verify_detached(worktree, head)
        diff_path = directory / f'w{wave_index}-round{round_no}-diff.patch'
        _, diff_stat = save_full_diff(ex.repo, frozen['diff_base'], head,
                                      str(diff_path))
        prompt = directory / f'w{wave_index}-round{round_no}-review-prompt.md'
        prompt.write_text(render_prompt(
            f'Wave {wave_index}', frozen,
            (ex.work / 'contract.md').read_text(encoding='utf-8'),
            self._agents_md(), diff_path, diff_stat,
            EDITABLE_SOURCE_BUDGET), encoding='utf-8')
        evidence = directory / f'w{wave_index}-round{round_no}-review-evidence.ndjson'
        session = (f'wave-review-r{ex.run_id}-w{wave_index}-round{round_no}-'
                   f'{uuid.uuid4().hex[:8]}')
        entry = entry_from_env('PIPELINE_REVIEW') or {}
        entry = {**entry, 'readonly': True}
        agent = ex.agent_factory(prompt, worktree, session, entry, evidence)
        result = agent.run()
        if result.get('limitation'):
            ex.limitations.append(f'review: {result["limitation"]}')
        return {'parsed': parse_review(result['text']), 'worktree': worktree,
                'diff_path': diff_path, 'session': session}

    def _agents_md(self):
        from pathlib import Path
        path = Path(self.ex.repo) / 'AGENTS.md'
        if not path.is_file():
            return '（目标仓库无 AGENTS.md）'
        return path.read_text(encoding='utf-8')

    def _runtime(self, head, parsed, worktree):
        contract = (self.ex.work / 'contract.md').read_text(encoding='utf-8')
        model_tests = safe_list(parsed['report'], 'tests')
        commands, missing = select_runtime_tests(self.ex.repo, head, contract,
                                                 model_tests)
        return {'selected': [' '.join(argv) for argv in commands],
                'results': run_runtime_tests(worktree, commands),
                'missing_required': missing,
                'claimed': [{'command': t.get('command'),
                             'claimed_status': t.get('status')}
                            for t in model_tests if isinstance(t, dict)],
                'no_tests_reason': safe_str(parsed['report'],
                                            'no_tests_reason')}

    def _checks(self, diff_base, head):
        ex = self.ex
        proc = subprocess.run(['git', '-C', str(ex.repo), 'diff', '--check',
                               diff_base, head], capture_output=True, text=True)
        budget_ok, files = source_budget(ex.repo, diff_base, head,
                                         EDITABLE_SOURCE_BUDGET)
        return [{'name': 'git diff --check', 'command':
                 f'git diff --check {diff_base} {head}',
                 'exit': proc.returncode,
                 'status': 'passed' if proc.returncode == 0 else 'failed',
                 'output': (proc.stdout + proc.stderr)[:2000]},
                {'name': 'source line budget (per changed file at head)',
                 'command': 'git diff --name-only + HEAD blob line count',
                 'status': 'passed' if budget_ok else 'failed',
                 'budget': EDITABLE_SOURCE_BUDGET, 'files': files}]

    # -- verdict policy -----------------------------------------------------------

    @staticmethod
    def _approvable(parsed, runtime, checks, drift, actionable):
        if drift:
            return False, 'review context drift: ' + '; '.join(drift)
        if parsed['error']:
            return False, f'invalid review evidence: {parsed["error"]}'
        data = parsed['report']
        if parsed['verdict'] != 'APPROVE' or data.get('verdict') != 'APPROVE':
            return False, f'verdict {parsed["verdict"]} is not APPROVE'
        if data.get('breaker') not in APPROVAL_BREAKERS:
            return False, f'circuit breaker {data.get("breaker")!r} blocks approval'
        if data.get('scope_audit') == 'INCOMPLETE':
            return False, 'scope audit INCOMPLETE blocks approval'
        if actionable:
            return False, 'actionable findings present despite APPROVE'
        if runtime.get('missing_required'):
            return False, ('required contract test missing/unavailable: ' +
                           '; '.join(runtime['missing_required']))
        results = runtime['results']
        if results:
            passed = [r for r in results if r['status'] == 'passed']
            if len(passed) != len(results):
                failed = [r['command'] for r in results
                          if r['status'] != 'passed']
                return False, f'required real tests not green: {failed}'
        elif not (runtime.get('no_tests_reason') or '').strip():
            return False, ('no real executed test evidence and no justified '
                           'no_tests_reason (a model self-reported PASS is '
                           'not evidence)')
        for check in checks:
            if check.get('status') != 'passed':
                return False, f'deterministic check failed: {check.get("name")}'
        return True, ''

    # -- routing / hotfix -----------------------------------------------------------

    def _route(self, actionable, wave_index):
        """ALL owners validated before any session: exact repository-relative
        path equality (case-sensitive, no suffix/leading-slash games); each
        path maps to a SET of owner row ids — ambiguous or unknown refuses
        the whole action."""
        ex = self.ex
        owners = {}
        for row in ex.store.subtasks(ex.run_id, wave_index):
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
                                       'reason': 'no chunk owns this file'})
                elif len(matched) > 1:
                    unroutable.append({'finding': finding.get('summary'),
                                       'file': path,
                                       'reason': f'ambiguous owners: '
                                                 f'{sorted(matched)}'})
                else:
                    targets |= matched
            for row_id in targets:
                routing.setdefault(row_id, []).append(finding)
        return routing, unroutable

    def _hotfix(self, wave_index, round_no, routing, adopted_tip, frozen,
                json_path):
        ex = self.ex
        # An interrupted intent (prepared, no proposed head) must be held
        # and reconciled, never silently superseded by unrelated new work.
        existing = ex.store.pending_repair(ex.run_id)
        if existing and existing['wave'] == wave_index:
            self._finish(wave_index, 'failed',
                         f'wave {wave_index} has a prepared hotfix intent '
                         'without a proposed head; reconcile first')
            raise WaveHoldError(
                f'wave {wave_index} holds a prepared hotfix intent '
                f'(expected_old_head={existing["expected_old_head"]}); '
                'reconcile before starting a new hotfix')
        # Frozen context re-verified immediately BEFORE any worker action.
        drift = self._context_stable(frozen, adopted_tip)
        if drift:
            self._finish(wave_index, 'failed',
                         f'wave {wave_index} context drifted before hotfix')
            raise WaveHoldError(
                f'wave {wave_index} context drifted before hotfix: {drift}')
        rows = {row['id']: row for row in ex.store.subtasks(ex.run_id, wave_index)}
        # Durable intent BEFORE any worker call.
        repair_id = ex.store.save_repair(ex.run_id, wave_index, round_no,
                                         expected_old_head=adopted_tip)
        self.reports.attach_repair(ex.run_id, wave_index,
                                   {'intent': 'hotfix', 'round': round_no,
                                    'expected_old_head': adopted_tip})
        self._update_attempt_file(json_path, {'hotfix_intent':
                                              {'round': round_no,
                                               'expected_old_head': adopted_tip}})
        try:
            resumed = self._resume_owners(routing, rows)
        except (WaveHoldError, WaveExecutionError, AgentRunError) as exc:
            ex.store.set_repair(repair_id, state='failed')
            self.reports.attach_repair(ex.run_id, wave_index,
                                       {'intent': 'hotfix-failed',
                                        'round': round_no, 'error': str(exc)})
            self._update_attempt_file(json_path, {'hotfix_failed': str(exc)})
            self._finish(wave_index, 'failed',
                         f'wave {wave_index} hotfix resume failed')
            raise WaveHoldError(
                f'wave {wave_index} hotfix resume failed (round {round_no}): '
                f'{exc}; no new session started') from exc
        head = self._repair_commit(wave_index, round_no, repair_id,
                                   adopted_tip, rows, frozen)
        actions = [{'chunk': a['chunk'], 'session_id': a['session_id'],
                    'resumed': a['resumed'], 'round': round_no, 'head': head}
                   for a in resumed]
        self.reports.attach_repair(ex.run_id, wave_index,
                                   {'intent': 'hotfix-applied',
                                    'round': round_no, 'head': head,
                                    'actions': actions})
        self._update_attempt_file(json_path, {'hotfix': actions})
        return actions

    def _resume_owners(self, routing, rows):
        """Preflight EVERY owner (proven exact pi session, no known-live
        worker) before resuming any; a resume failure holds with the
        diagnostic persisted — never an unknown new session."""
        plans = []
        for row_id, findings in sorted(routing.items()):
            row = rows[row_id]
            session = self.ex.store.session(row['session_id'])
            if not session or (session.get('backend') or 'pi') != 'pi':
                raise WaveHoldError(
                    f'chunk {row["chunk_id"]}: hotfix requires a known pi '
                    'session; refusing an unknown backend')
            resolve_pi_session(row['session_id'], session.get('session_dir'),
                               session.get('cwd'))
            if row['state'] == 'running' and row['pid'] and \
                    process_is_alive(row['pid'], row['process_marker']):
                raise WaveHoldError(
                    f'chunk {row["chunk_id"]} worker pid {row["pid"]} is '
                    'known-live; reconcile before hotfix resume')
            plans.append((row, hotfix_feedback(json.loads(row['files']),
                                               findings)))
        resumed = []
        for row, feedback in plans:
            result = self.ex.resume_subtask(row['session_id'], feedback,
                                            RESUME_THINKING)
            resumed.append({'chunk': row['chunk_id'],
                            'session_id': row['session_id'],
                            'resumed': result.get('resumed', False)})
        return resumed

    def _repair_commit(self, wave_index, round_no, repair_id, adopted_tip,
                       rows, frozen):
        """Full repaired tree from ALL current-wave validated patches vs the
        original wave parent; ONE forward-only correction commit parented on
        the exact adopted tip; frozen context re-verified immediately
        pre-fast-forward, and the durable journal row carries the proposed
        head BEFORE the ff."""
        ex = self.ex
        apply = ex.store.get_apply(ex.run_id, wave_index) or {}
        parent = apply.get('parent_head') or adopted_tip
        patches = [(cid, row) for cid, row in sorted(rows.items())
                   if row['patch_path'] and os.path.isfile(row['patch_path'])
                   and Path(row['patch_path']).read_bytes().strip()]
        if patches:
            tree = repair_tree(ex.runs_dir, ex.repo, wave_index, round_no,
                               parent, patches)
        else:
            tree = _git(ex.repo, 'rev-parse',
                        f'{parent}^{{tree}}').stdout.strip()
        tip_tree = _git(ex.repo, 'rev-parse',
                        f'{adopted_tip}^{{tree}}').stdout.strip()
        if tree == tip_tree:
            ex.store.set_repair(repair_id, state='noop')
            return adopted_tip
        commit = _git(ex.repo, 'commit-tree', tree, '-p', adopted_tip, '-m',
                      f'wave {ex.run_id}/w{wave_index} review repair '
                      f'r{round_no}').stdout.strip()
        ex.store.set_repair(repair_id, proposed_head=commit)
        drift = self._context_stable(frozen, adopted_tip)
        current = _git(ex.wt, 'rev-parse', 'HEAD').stdout.strip()
        if drift or current != adopted_tip:
            ex.store.set_repair(repair_id, state='failed')
            raise WaveHoldError(
                f'wave {wave_index} context/head moved pre-fast-forward '
                f'(drift={drift}, head {adopted_tip} -> {current}); repair '
                'held without adoption')
        _git(ex.wt, 'merge', '--ff-only', commit)
        ex.store.save_apply(ex.run_id, wave_index, parent,
                            proposal_head=commit, adopted=1)
        ex.store.mark_repair_applied(repair_id)
        return commit

    # -- durable reports -------------------------------------------------------

    def _persist_round(self, wave_index, round_no, frozen, parsed, checks,
                       runtime, drift, evidence, verdict, diff_path,
                       hold_reason=None, blocked=False, unroutable=None):
        ex = self.ex
        report = parsed['report'] or {}
        identity = frozen['job_identity'] or {}
        data = {
            'approved': verdict == 'APPROVE', 'verdict': verdict,
            'wave': wave_index, 'round': round_no,
            'base': frozen['diff_base'], 'head': frozen['head'],
            'wave_label': f'Wave {wave_index}',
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
            'unroutable': unroutable or [],
            'hotfix': [],
            'contract_legacy': frozen['legacy_contract_fingerprint'],
            'contract_store': frozen['contract_fingerprint'],
            'worktree_scope': frozen['worktree_scope'],
        }
        private = {**data, 'claimed_tests': runtime['claimed'],
                   'gate_evidence': evidence, 'diff_path': str(diff_path)}
        json_path = (self._review_dir() /
                     f'w{wave_index}-round{round_no}-review.json')
        json_path.write_text(json.dumps(private, ensure_ascii=False, indent=2),
                             encoding='utf-8')
        (self._review_dir() /
         f'w{wave_index}-round{round_no}-review.md').write_text(
            render_markdown(private), encoding='utf-8')
        contract = frozen['legacy_contract_fingerprint']  # exact legacy full fp
        report_id = self.reports.record(
            'wave', round_no, frozen['diff_base'], frozen['head'], contract,
            task_id=identity.get('task_id'), job_id=identity.get('job_id'),
            run_id=ex.run_id, wave=wave_index,
            task_revision=(int(identity['task_revision'])
                           if identity.get('task_revision') is not None
                           else None),
            verdict=verdict, data=data,
            markdown=render_markdown(private))
        return report_id, json_path

    @staticmethod
    def _update_attempt_file(json_path, patch):
        """Archive a repair result on the SAME attempt report file."""
        path = Path(json_path)
        if not path.is_file():
            return
        try:
            data = json.loads(path.read_text(encoding='utf-8'))
        except ValueError:
            return
        data.update(patch)
        path.write_text(json.dumps(data, ensure_ascii=False, indent=2),
                        encoding='utf-8')

    def _summary(self, report_id, round_no, frozen, head, parsed, checks,
                 runtime, hotfix_log):
        identity = frozen['job_identity'] or {}
        return {'approved': True, 'verdict': 'APPROVE', 'report_id': report_id,
                'wave': frozen['wave'], 'round': round_no,
                'diff_base': frozen['diff_base'], 'run_base': frozen['run_base'],
                'head': head,
                'contract_fingerprint': frozen['contract_fingerprint'],
                'legacy_contract_fingerprint':
                    frozen['legacy_contract_fingerprint'],
                'coding_base': frozen['coding_base'],
                'remote_base': frozen['remote_base'],
                'job_identity': identity, 'worktree_scope': frozen['worktree_scope'],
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

    def _review_dir(self):
        directory = self.ex.runs_dir / f'run-{self.ex.run_id}' / 'review'
        directory.mkdir(parents=True, exist_ok=True)
        return directory

    @staticmethod
    def _actionable(parsed):
        report = parsed['report'] or {}
        findings = report.get('findings')
        if not isinstance(findings, list):
            return []
        return [f for f in findings
                if isinstance(f, dict) and f.get('severity') in ACTIONABLE]

    @staticmethod
    def _hold_detail(reason, unroutable, drift):
        if reason:
            return reason
        if unroutable:
            return f'unroutable finding: {unroutable[0]["reason"]}'
        return 'review context drift' if drift else 'no routable finding'

    def _finish(self, wave_index, state, reason):
        self.ex.store.finish_run(self.ex.run_id, state, {'reason': reason})
