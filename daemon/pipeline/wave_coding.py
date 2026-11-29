"""Wave coding stage entry point, invoked by run.sh cmd_coding (#197).

Runs inside the existing pipeline process tree, so the legacy protections
still apply: the merge-guard lock, the issue worktree (``--wt``), the branch
and PR ownership, approval/CI merge authority stay in run.sh. This module
replaces the single-agent coding step with the orchestrated Wave engine and
then performs the same publish contract the coding stage expects:

- preflight integrates BOTH the fetched coding base and the already observed
  remote PR head (when an open PR for the branch exists) before publishing;
  unresolved drift refuses instead of guessing.
- an existing open PR scoped to this exact branch is reused — never a
  second, arbitrary PR. Creation attempts are journaled first, so an
  uncertain outcome is read back (``gh pr list``) instead of blindly
  re-created. PR bodies reference ``关联 #N``, never ``Closes``.
- push is a plain fast-forward of the exact branch (no force).
- before ANY outbound write the task/revision currency is re-checked against
  the daemon store so a superseded task never publishes.

Usage (from run.sh, cwd = MAIN_REPO):
    python3 -m pipeline.wave_coding --work WORK --wt WT --git-repo MAIN_REPO \
        --gh-repo OWNER/REPO --branch BRANCH --base BASE --issue ISSUE_REF \
        --output OUT_FILE [--resume-plan PLAN_JSON_FILE]

Exit codes: 0 applied & PR line written; 3 execution failure (scene
preserved); 9 wave gate (#198 seam) held.
"""
import argparse
import json
import os
import sqlite3
import subprocess
import sys
from pathlib import Path

from pipeline.review_publish import attach_review_gate, verify_publish_gates
from pipeline.wave_exec import (GATE_HOLD_EXIT, WaveExecutor, WaveExecutionError,
                                WaveHoldError)


def _gh(args, wt, gh_repo, check=True):
    result = subprocess.run(['gh', *args, '--repo', gh_repo], cwd=str(wt),
                            capture_output=True, text=True)
    if check and result.returncode != 0:
        raise WaveExecutionError(f'gh {" ".join(args)} failed: {result.stderr.strip()}')
    return result


def _open_pr(wt, gh_repo, branch, base=None):
    """The existing open PR scoped to exactly this branch (and base), or
    None. Accepts the real gh envelope (JSON array, dict or null) and
    verifies head/target instead of trusting any single number."""
    result = _gh(['pr', 'list', '--head', branch, '--state', 'open',
                  '--json', 'number,headRefName,baseRefName'], wt, gh_repo, check=False)
    if result.returncode != 0:
        raise WaveExecutionError(f'gh pr list failed: {result.stderr.strip()}')
    value = result.stdout.strip()
    if not value or value == 'null':
        return None
    try:
        parsed = json.loads(value)
    except ValueError:
        raise WaveExecutionError(f'unreadable gh pr list output: {value!r}')
    if isinstance(parsed, dict):
        parsed = [parsed]
    if not isinstance(parsed, list):
        raise WaveExecutionError(f'gh pr list returned a non-list envelope: {value!r}')
    for entry in parsed:
        if not isinstance(entry, dict):
            continue
        number = entry.get('number')
        if not isinstance(number, int) or number <= 0:
            continue
        if entry.get('headRefName') not in (None, branch):
            continue
        if base and entry.get('baseRefName') not in (None, base):
            continue
        return number
    return None


def _verify_current(db_path, job_id):
    """Refuse publishing a superseded task: the job must still be running at
    the task's current revision (a scope change bumps the revision)."""
    if not db_path or not job_id:
        return
    with sqlite3.connect(db_path) as db:
        db.row_factory = sqlite3.Row
        row = db.execute('''SELECT j.revision AS job_rev, j.state AS job_state,
                            t.revision AS task_rev FROM jobs j
                            JOIN tasks t ON t.id=j.task_id WHERE j.id=?''',
                         (int(job_id),)).fetchone()
    if row is None:
        return  # non-daemon context (tests): shell guards still apply
    if row['job_rev'] != row['task_rev'] or row['job_state'] not in ('running',):
        raise WaveExecutionError(
            f'task was superseded (job revision {row["job_rev"]} vs task '
            f'{row["task_rev"]}, state {row["job_state"]}); refusing to publish stale work')


def _integrate(wt, sha, message):
    ancestor = subprocess.run(['git', '-C', str(wt), 'merge-base', '--is-ancestor',
                               sha, 'HEAD'], capture_output=True, text=True)
    if ancestor.returncode == 0:
        return
    merged = subprocess.run(['git', '-C', str(wt), 'merge', sha, '-m', message],
                            capture_output=True, text=True)
    if merged.returncode != 0:
        raise WaveExecutionError(
            f'{message}: {sha} does not merge cleanly into the PR branch; '
            'resolve drift before rerunning (no guessing)')


def _fetch(git_repo, refspec):
    """Fetch errors fail safely: a false remote observation must never
    publish."""
    result = subprocess.run(['git', '-C', str(git_repo), 'fetch', '--no-tags', 'origin',
                             refspec], capture_output=True, text=True)
    if result.returncode != 0:
        raise WaveExecutionError(
            f'git fetch {refspec} failed: {result.stderr.strip()}; refusing to '
            'publish against an unverified remote')


def _preflight(wt, git_repo, base, branch, gh_repo, existing_pr, coding_base):
    """Fetch and integrate the coding base and the observed remote PR head
    before any publish."""
    _fetch(git_repo, f'+refs/heads/{base}:refs/remotes/origin/{base}')
    base_sha = subprocess.run(['git', '-C', str(git_repo), 'rev-parse',
                               f'refs/remotes/origin/{base}'],
                              capture_output=True, text=True, check=True).stdout.strip()
    if coding_base:
        _integrate(wt, coding_base, 'wave engine: sync coding base')
    _integrate(wt, base_sha, 'wave engine: sync origin base')
    if existing_pr:
        _fetch(git_repo, f'+refs/heads/{branch}:refs/remotes/origin/{branch}')
        remote_head = subprocess.run(['git', '-C', str(git_repo), 'rev-parse',
                                      '--verify', f'refs/remotes/origin/{branch}'],
                                     capture_output=True, text=True, check=False)
        if remote_head.returncode != 0:
            return  # nothing observed remotely yet; push below is the first publish
        _integrate(wt, remote_head.stdout.strip(),
                   'wave engine: integrate observed remote PR head')


def _push(wt, branch):
    """Plain fast-forward push of the exact branch; never forced."""
    result = subprocess.run(['git', '-C', str(wt), 'push', 'origin', branch],
                            capture_output=True, text=True)
    if result.returncode != 0:
        raise WaveExecutionError(f'git push (fast-forward) failed: {result.stderr.strip()}')


def _create_pr(wt, gh_repo, base, branch, issue, work):
    """Create the PR once, with the attempt journaled first; an uncertain
    outcome is read back via the existing-PR query, never re-created blind.
    Body references 关联 #N (no Closes — merge authority stays with review)."""
    journal = Path(work) / 'waves' / 'pr-create-journal.md'
    journal.parent.mkdir(parents=True, exist_ok=True)
    with journal.open('a', encoding='utf-8') as f:
        f.write(f'attempt: create PR head={branch} base={base} issue={issue}\n')
    body_path = journal.parent / 'pr-body.md'
    body_path.write_text(f'由 Wave 并发引擎 (#197) 汇编，目标 `{base}`。\n\n关联 {issue}\n',
                         encoding='utf-8')
    result = _gh(['pr', 'create', '--base', base, '--head', branch,
                  '--title', f'wave delivery: {issue}', '--body-file', str(body_path)],
                 wt, gh_repo, check=False)
    with journal.open('a', encoding='utf-8') as f:
        f.write(f'result: rc={result.returncode} err={result.stderr.strip()[:200]}\n')
    number = _open_pr(wt, gh_repo, branch, base)
    if number is None:
        raise WaveExecutionError(
            'PR creation did not yield a readable open PR; read back the journal '
            f'({journal}) and existing PRs before any retry — refusing to create again')
    return number


def main(argv=None):
    parser = argparse.ArgumentParser(prog='wave_coding')
    parser.add_argument('--work', required=True)
    parser.add_argument('--wt', required=True)
    parser.add_argument('--git-repo', required=True)
    parser.add_argument('--gh-repo', required=True)
    parser.add_argument('--branch', required=True)
    parser.add_argument('--base', required=True)
    parser.add_argument('--issue', required=True)
    parser.add_argument('--output', required=True)
    parser.add_argument('--resume-plan')
    args = parser.parse_args(argv)

    db_path = os.environ.get('PIPELINE_GUARD_DB')
    job_id = os.environ.get('PIPELINE_GUARD_JOB')
    if not db_path:
        print('ERROR: PIPELINE_GUARD_DB missing; wave engine requires the daemon run context',
              file=sys.stderr)
        return 3
    executor = WaveExecutor(repo=args.git_repo, wt=args.wt, work=args.work,
                            issue=args.issue, base=args.base, db_path=db_path,
                            job_id=int(job_id or 0) or None,
                            event_file=os.environ.get('PIPELINE_EVENT_FILE'))
    # #198: the mandatory real review gate runs ONLY on the real daemon
    # path (an actual job; a diagnostic gate command may then run AFTER it
    # with the exported exact final head). Bare #197 fixtures (no job id)
    # keep the previous behavior unchanged.
    if job_id:
        attach_review_gate(executor, daemon=True)
    try:
        _sync_base(args.wt, os.environ.get('PIPELINE_WAVE_CODING_BASE'))
        plan_text = None
        if args.resume_plan:
            plan_text = Path(args.resume_plan).read_text(encoding='utf-8')
        completed = executor.completed_result()
        if completed:
            # Waves were adopted (finish_run 'applied') but publishing was
            # still in flight: resume the publish path only — never restart
            # the workflow. The PR journal + read-back prevents double PRs.
            print(f'WAVE_RESUME: run {completed["run_id"]} already applied; '
                  'publishing only', file=sys.stderr)
            summary = {'limitations': completed.get('limitations') or []}
            executor.run_id = completed['run_id']  # gate evidence reuse
        else:
            summary = executor.run(plan_text=plan_text)
        existing_pr = _open_pr(args.wt, args.gh_repo, args.branch, args.base)
        _preflight(args.wt, args.git_repo, args.base, args.branch, args.gh_repo,
                   existing_pr, os.environ.get('PIPELINE_WAVE_CODING_BASE'))
        _verify_current(db_path, job_id)  # after waves, before any outbound write
        # #198: publish only behind the mandatory accepted review gates at
        # the exact reviewed head — a preflight that moved the Git state
        # holds instead of publishing stale evidence. Bare #197 fixtures
        # (no daemon job) keep their legacy behavior.
        if job_id:
            verify_publish_gates(executor, subprocess.run(
                ['git', '-C', args.wt, 'rev-parse', 'HEAD'],
                capture_output=True, text=True, check=True).stdout.strip())
        _push(args.wt, args.branch)
        _verify_current(db_path, job_id)  # re-checked immediately before PR write
        pr = existing_pr or _create_pr(args.wt, args.gh_repo, args.base, args.branch,
                                       args.issue, args.work)
        for limitation in summary.get('limitations', []):
            print(f'WAVE_LIMITATION: {limitation}', file=sys.stderr)
        Path(args.output).write_text(f'PIPELINE_RESULT: PR={pr}\n', encoding='utf-8')
        return 0
    except WaveHoldError as exc:
        print(f'WAVE_GATE_HOLD: {exc}', file=sys.stderr)
        return GATE_HOLD_EXIT
    except WaveExecutionError as exc:
        print(f'WAVE_FAILED: {exc}', file=sys.stderr)
        return 3


def _sync_base(wt, coding_base):
    """First-order base sync before waves run (the preflight before publish
    re-verifies). Unresolved drift is refused, never guessed."""
    if not coding_base:
        return
    _integrate(wt, coding_base, 'wave engine: sync coding base')


if __name__ == '__main__':
    sys.exit(main())
