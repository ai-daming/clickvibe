"""Deterministic git measurement of detached Wave worker worktrees (#197).

Every read and the final patch are computed against ONE isolated index
(``GIT_INDEX_FILE``), staged from the worker's detached worktree with
``git add -A``. That means the paths, the numstat line budget, the binary
detection and the patch bytes all come from the exact same staged content —
uncommitted edits, deletions and worker-made commits alike — and the worker's
real index is never touched.

Real ``git diff --numstat --no-renames -z`` emits each record as
``added<TAB>deleted<TAB>path<NUL>``; records are parsed from raw bytes split
on NUL, and paths are decoded with ``os.fsdecode`` and never stripped or
backslash-mangled — a file literally named ``a\b`` must round-trip exactly.
"""
import os
import subprocess
from pathlib import Path


class GitWorktreeError(Exception):
    """Deterministic git measurement failure; never a guess."""


def _run_git(repo, args, env=None):
    result = subprocess.run(['git', '-C', str(repo), *args],
                            capture_output=True, env=env)
    if result.returncode != 0:
        raise GitWorktreeError(
            f'git {" ".join(args)} failed in {repo}: '
            f'{result.stderr.decode("utf-8", "replace").strip()}')
    return result.stdout


def stage(worktree, index_path):
    """Stage all worker changes (worktree + commits since base) into the
    isolated index at ``index_path`` and return the env carrying it."""
    env = dict(os.environ, GIT_INDEX_FILE=str(index_path))
    # Seed the empty private index from the worker HEAD first: a tracked file
    # whose 'kept' content matches a newly changed .gitignore would otherwise
    # be falsely staged as a deletion by the bare 'git add -A' (measured:
    # prior (0,1,'kept') bug, read-tree fixes to the expected (2,0,'kept')).
    _run_git(worktree, ['read-tree', 'HEAD'], env)
    _run_git(worktree, ['add', '-A'], env)
    return env


def staged_paths(worktree, base, env):
    """Exact changed paths (added/edited/deleted, staged or committed) vs
    ``base`` from the staged index. Names are returned verbatim."""
    raw = _run_git(worktree, ['diff', '--cached', '--name-only', '--no-renames',
                              '-z', base], env)
    return {os.fsdecode(name) for name in raw.split(b'\0') if name}


def staged_numstat(worktree, base, env):
    """Parsed numstat records vs ``base``: (added, deleted, path) with '-'
    kept for binary entries; malformed records are refused, never guessed."""
    raw = _run_git(worktree, ['diff', '--cached', '--numstat', '--no-renames',
                              '-z', base], env)
    records = []
    for record in raw.split(b'\0'):
        if not record:
            continue
        parts = record.split(b'\t', 2)
        if len(parts) != 3 or not parts[2]:
            raise GitWorktreeError(
                f'unexpected numstat record {record!r} from git; refusing')
        records.append((parts[0], parts[1], os.fsdecode(parts[2])))
    return records


def staged_line_count(worktree, base, env):
    """Actual changed lines vs ``base`` from the staged index; a binary entry
    makes the budget ambiguous and is refused."""
    total = 0
    for added, deleted, path in staged_numstat(worktree, base, env):
        if added == b'-' or deleted == b'-':
            raise GitWorktreeError(
                f'binary change in {path} makes the line budget ambiguous; refusing')
        total += int(added) + int(deleted)
    return total


def staged_patch(worktree, base, env, patch_path):
    """Binary-capable patch of the exact staged bytes vs ``base``; returns
    the raw bytes (empty is a valid result the caller must decide about)."""
    data = _run_git(worktree, ['diff', '--cached', '--binary', base], env)
    Path(patch_path).write_bytes(data)
    return data
