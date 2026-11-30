"""Final-PR repair journal + binary delta mechanics (#198, PR scope).

Owns the durable state machine of ONE final PR correction so an interrupted
repair is recognized and finished (or held) on restart — never re-run
blindly and never duplicated:

- intent rows are persisted BEFORE any worker resume or commit;
- the correction commit is forward-only, parented on the exact old head;
- the ff/push transitions are explicit states validated against the live
  local/remote refs at each step:
    ``prepared``  local+remote == old      → allowed: fast-forward local
    ``ff-local``  local == new, remote old → allowed: plain push
    ``applied``   local+remote == new     → done
- Wave history (``wave_applies`` / ``wave_gates`` / ``wave_repairs``) is
  NEVER rewritten: a PR correction is a separate scope with its own record.

Deltas are binary-safe old→new worker patches: the old validated patch is
archived BEFORE the resume, and old/new worker trees are reconstructed
against the exact chunk base with PRIVATE git indexes (TemporaryDirectory;
the repo index is never touched). ``git diff --binary oldtree newtree`` is
recursive by default and carries binary payloads.
"""
import json
import os
import subprocess
from contextlib import closing
from pathlib import Path

from pipeline.review_store import utc_now
from pipeline.wave_journal import WaveHoldError

PR_REPAIRS_SCHEMA = '''
CREATE TABLE IF NOT EXISTS pr_repairs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id INTEGER NOT NULL, round INTEGER NOT NULL,
    expected_old_head TEXT NOT NULL, proposed_head TEXT,
    chunks TEXT, contract TEXT NOT NULL, pr INTEGER,
    state TEXT NOT NULL, detail TEXT,
    created_at TEXT NOT NULL, updated_at TEXT NOT NULL);
'''


def _run(repo, args, env=None, check=True, data=None):
    proc = subprocess.run(['git', '-C', str(repo), *args], capture_output=True,
                          env=env, input=data)
    if check and proc.returncode != 0:
        raise WaveHoldError(
            f'git {" ".join(args)} failed: '
            f'{proc.stderr.decode("utf-8", "replace")[:400]}')
    return proc


class PrRepairJournal:
    """``pr_repairs`` rows in the same daemon SQLite store (separate scope;
    never the Wave ``wave_repairs`` selection)."""

    def __init__(self, db_path):
        self.path = str(db_path)
        with closing(self._connect()) as db:
            db.executescript(PR_REPAIRS_SCHEMA)

    def _connect(self):
        import sqlite3
        db = sqlite3.connect(self.path, timeout=5, isolation_level=None)
        db.row_factory = sqlite3.Row
        return db

    def prepare(self, run_id, round, old_head, chunks, contract, pr):
        """Durable intent BEFORE any resume/commit."""
        with closing(self._connect()) as db:
            cur = db.execute('''INSERT INTO pr_repairs
                (run_id,round,expected_old_head,chunks,contract,pr,state,
                 created_at,updated_at)
                VALUES(?,?,?,?,?,?, 'prepared', ?, ?)''',
                            (run_id, round, old_head, json.dumps(chunks),
                             contract, pr, utc_now(), utc_now()))
            return cur.lastrowid

    def update(self, repair_id, proposed_head=None, state=None, detail=None):
        with closing(self._connect()) as db:
            sets, params = ['updated_at=?'], [utc_now()]
            if proposed_head is not None:
                sets.append('proposed_head=?')
                params.append(proposed_head)
            if state is not None:
                sets.append('state=?')
                params.append(state)
            if detail is not None:
                sets.append('detail=?')
                params.append(detail[:800])
            params.append(repair_id)
            db.execute(f'UPDATE pr_repairs SET {", ".join(sets)} WHERE id=?',
                       params)

    def prepared(self, run_id):
        with closing(self._connect()) as db:
            row = db.execute("SELECT * FROM pr_repairs WHERE run_id=? AND "
                             "state IN ('prepared','ff-local') "
                             'ORDER BY id DESC LIMIT 1', (run_id,)).fetchone()
        return dict(row) if row else None

    def approved_row(self, run_id, contract):
        with closing(self._connect()) as db:
            row = db.execute('SELECT * FROM pr_repairs WHERE run_id=? AND '
                             "state='applied' AND contract=? AND proposed_head "
                             'IS NOT NULL ORDER BY id DESC LIMIT 1',
                             (run_id, contract)).fetchone()
        return dict(row) if row else None


def worker_tree_from_patch(repo, workdir, chunk_base_tree, patch_bytes, label):
    """Reconstruct a worker tree vs its exact chunk base with a PRIVATE git
    index inside ``workdir`` (a fresh TemporaryDirectory per call; the index
    file is created by read-tree, never a leaked empty mkstemp fd)."""
    index = Path(workdir) / f'{label}.index'
    env = dict(os.environ, GIT_INDEX_FILE=str(index))
    _run(repo, ['read-tree', chunk_base_tree], env)
    if patch_bytes.strip():
        patch_file = Path(workdir) / f'{label}.patch'
        patch_file.write_bytes(patch_bytes)
        _run(repo, ['apply', '--cached', str(patch_file)], env)
    result = _run(repo, ['write-tree'], env)
    return result.stdout.decode().strip()


def binary_delta(repo, workdir, chunk_base_tree, old_patch, new_patch, label):
    """Recursive ``git diff --binary oldtree newtree`` for one chunk; None
    when the repair changed nothing in that chunk."""
    old_tree = worker_tree_from_patch(repo, workdir, chunk_base_tree,
                                      old_patch, f'{label}-old')
    new_tree = worker_tree_from_patch(repo, workdir, chunk_base_tree,
                                      new_patch, f'{label}-new')
    if old_tree == new_tree:
        return None
    result = _run(repo, ['diff', '--binary', old_tree, new_tree])
    return result.stdout


def apply_delta_to_head(repo, head_tree, deltas, workdir):
    """Apply the cumulative chunk deltas to the current published head tree
    in a private index; returns the corrected tree. Conflict/apply failure
    raises a hold — the scene stays untouched."""
    index = Path(workdir) / 'pr-repair.index'
    env = dict(os.environ, GIT_INDEX_FILE=str(index))
    _run(repo, ['read-tree', head_tree], env)
    for label, delta in deltas:
        proc = _run(repo, ['apply', '--cached'], env, check=False, data=delta)
        if proc.returncode != 0:
            raise WaveHoldError(
                f'repair delta {label} conflicts with the current published '
                f"tree: {proc.stderr.decode('utf-8', 'replace')[:400]}")
    result = _run(repo, ['write-tree'], env)
    return result.stdout.decode().strip()


# -- recovery / lookup orchestration -------------------------------------------

def chain_end(store, repo, run_id):
    """Validated adopted-chain end of the applied run (ancestry verified)."""
    previous = store.run(run_id)['base_head']
    for record in store.applies(run_id):
        if not record['adopted']:
            continue
        if record['parent_head'] != previous:
            raise WaveHoldError(
                f'adopted wave {record["wave"]} parent does not continue the '
                f'chain at {previous}')
        if _run(repo, ['cat-file', '-e',
                       f'{record["proposal_head"]}^{{commit}}'],
                check=False).returncode != 0:
            raise WaveHoldError(
                f'adopted wave {record["wave"]} proposal commit is missing')
        previous = record['proposal_head']
    return previous


def applied_run(executor):
    """The validated applied Wave run for this exact identity/scope."""
    store = executor.store
    row = store.applied_run_for_identity(executor.issue, executor.contract_fp,
                                         executor.job_id, str(executor.wt))
    if not row:
        row = store.applied_run_for_job(executor.issue, executor.job_id)
        if row and (row['contract_fp'] != executor.contract_fp or
                    row['worktree_scope'] not in (None, str(executor.wt))):
            row = None
    if not row:
        raise WaveHoldError('no validated applied Wave run for this issue, '
                            'contract and scope; refusing to review')
    return row


def last_state_value(state_path, key):
    """The LAST recorded entry of a state key (state.env appends)."""
    path = Path(state_path)
    if not path.is_file():
        return None
    value = None
    for line in path.read_text(encoding='utf-8').splitlines():
        if line.startswith(key + '='):
            value = line.split('=', 1)[1]
    return value


def contract_state(work):
    """Legacy full accepted contract fingerprint vs the LAST CONTRACT_READY
    entry; a mismatch holds."""
    from pipeline.review_runtime import legacy_contract_fingerprint
    legacy = legacy_contract_fingerprint(work)
    recorded = last_state_value(Path(work) / 'state.env', 'CONTRACT_READY')
    if recorded is not None and recorded != legacy:
        raise WaveHoldError('state.env CONTRACT_READY does not match the '
                            'current contract/decision package')
    return legacy


def fetch_named(repo, ref):
    """Fetch one named remote branch once (base or owned head) so the exact
    objects exist locally for deterministic diffs; failure holds."""
    result = subprocess.run(
        ['git', '-C', str(repo), 'fetch', '--no-tags', 'origin',
         f'+refs/heads/{ref}:refs/remotes/origin/{ref}'],
        capture_output=True, text=True)
    if result.returncode != 0:
        raise WaveHoldError(f'git fetch {ref} failed: '
                            f'{result.stderr.strip()[:300]}')


def ls_remote(repo, ref):
    """Fresh remote object of a named ref (base or owned head), or None."""
    result = subprocess.run(['git', '-C', str(repo), 'ls-remote', 'origin', ref],
                            capture_output=True, text=True, timeout=60)
    if result.returncode != 0 or not result.stdout.strip():
        return None
    return result.stdout.split()[0]


def gh_facts(pr, wt, gh_repo):
    """Exact PR metadata envelope, or None when gh fails/unreadable."""
    result = subprocess.run(
        ['gh', 'pr', 'view', str(pr), '--repo', gh_repo, '--json',
         'number,state,baseRefName,baseRefOid,headRefName,headRefOid,'
         'isCrossRepository'],
        cwd=str(wt), capture_output=True, text=True)
    if result.returncode != 0:
        return None
    try:
        return json.loads(result.stdout)
    except ValueError:
        return None


def recover(executor, args, end, local, remote, legacy, reports, base_oid):
    """Validate and finish the durable pr-repair transitions; NEVER approve.

    Returns one of:
      ``{'action': 'hold', 'reason': str}``            — unknown/foreign state;
      ``{'action': 'approve', 'summary': {...}}``     — ONLY an exactly matching
        durable APPROVE report (same head/base/contract/revision, approved
        true, checked true);
      ``{'action': 'review', 'local': head}``         — strict review must run
        at the returned immutable head (a finished interrupted repair re-enters
        the reviewer; it is never auto-approved).

    The journal contract key is the SAME shape ``_hotfix`` records
    (``<legacy_fp>:<base OID>``); a pending row must carry the exact PR
    number and an existing proposal commit parented on the frozen old head,
    otherwise it holds. Base freshness is verified before and after any
    recovering push; task/job identity must be current throughout."""
    from pipeline.review_runtime import db_identity
    journal = PrRepairJournal(executor.store.path)
    contract_key = f'{legacy}:{base_oid}'

    def hold(reason):
        return {'action': 'hold', 'reason': reason}

    def exact_approve():
        latest = reports.latest(executor.run_id, None, scope='pr')
        if not latest or latest['verdict'] != 'APPROVE':
            return None
        try:
            data = json.loads(latest['data'] or '{}')
        except ValueError:
            data = {}
        scope = data.get('scope') or {}
        if not (data.get('approved') is True and data.get('checked') is True
                and scope.get('head') == local
                and scope.get('diff_base') == base_oid
                and scope.get('legacy_contract_fingerprint') == legacy):
            return None
        identity = db_identity(executor.store.path, executor.job_id,
                               required=bool(executor.job_id))
        recorded = (data.get('scope') or {}).get('job_identity') or {}
        if executor.job_id and recorded and \
                recorded.get('task_revision') != identity.get('task_revision'):
            return None
        return {'pr': args.pr, 'round': latest['round'],
                'diff_base': scope.get('diff_base'), 'head': local,
                'legacy_contract_fingerprint': legacy,
                'contract_fingerprint': scope.get('contract_fingerprint'),
                'report_id': latest['id'], 'recovered': True}

    identity = db_identity(executor.store.path, executor.job_id,
                           required=bool(executor.job_id))
    if identity and (identity.get('job_state') != 'running' or
                     identity.get('job_revision') != identity.get('task_revision')):
        return hold(f'task/job identity not current: {identity}')
    row = journal.prepared(executor.run_id)
    if row:
        if row['contract'] != contract_key:
            return hold('prepared pr repair belongs to a different '
                        'contract/base; holding')
        if row['pr'] is not None and int(row['pr']) != int(args.pr):
            return hold('prepared pr repair belongs to a different PR; holding')
        proposed = row['proposed_head']
        if not proposed or _run(args.git_repo,
                                ['cat-file', '-e', f'{proposed}^{{commit}}'],
                                check=False).returncode != 0:
            return hold('pending pr repair has no usable proposal commit; '
                        'holding with evidence')
        parent = _run(args.git_repo, ['rev-parse', f'{proposed}^']) \
            .stdout.decode().strip()
        if parent != row['expected_old_head']:
            return hold('prepared pr repair parent is not the frozen old '
                        'head; holding')
        old = row['expected_old_head']
        if local not in (old, proposed):
            return hold('prepared pr repair refs are not in a known '
                        'transition; holding with evidence')
        if local == old:
            if remote != old:
                return hold('pre-ff recovery state unsafe (remote != old)')
            if _ls_remote_base(args.git_repo, args.base, base_oid) is False:
                return hold('target base moved during recovery; holding')
            _run(args.wt, ['merge', '--ff-only', proposed])
            journal.update(row['id'], state='ff-local')
            local = proposed
        if remote == old:
            if _ls_remote_base(args.git_repo, args.base, base_oid) is False:
                return hold('target base moved during recovery; holding')
            result = subprocess.run(['git', '-C', str(args.wt), 'push',
                                     'origin', args.branch],
                                    capture_output=True, text=True)
            if result.returncode != 0:
                journal.update(row['id'], state='ff-local',
                               detail=f'recovery push failed: '
                                      f'{result.stderr.strip()[:200]}')
                return hold('recovery push failed: '
                            f'{result.stderr.strip()[:300]}')
            if _ls_remote_base(args.git_repo, args.base, base_oid) is False:
                return hold('target base moved during recovering push; holding')
            remote = proposed  # plain push succeeded; the branch now carries it
        if remote == proposed:
            journal.update(row['id'], state='applied')
        # A finished interrupted repair is NEVER an approve: strict review
        # runs at the exact corrected head (unless the durable APPROVE below
        # exactly matches it).
        approve = exact_approve()
        if approve:
            return {'action': 'approve', 'summary': approve}
        return {'action': 'review', 'local': local}
    if local != end:
        return hold(f'local head {local} is neither the adopted-chain end '
                    f'{end} nor a known pr repair transition; holding')
    approve = exact_approve()
    if approve:
        return {'action': 'approve', 'summary': approve}
    return {'action': 'review', 'local': local}


def _ls_remote_base(repo, branch, base_oid):
    """True when the fresh remote target base STILL equals the frozen OID;
    anything else (unavailable or moved) is False — drift never pushes."""
    result = subprocess.run(['git', '-C', str(repo), 'ls-remote', 'origin',
                             f'refs/heads/{branch}'],
                            capture_output=True, text=True, timeout=60)
    if result.returncode != 0 or not result.stdout.strip():
        return False
    return result.stdout.split()[0] == base_oid
