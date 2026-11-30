"""Shared #199 dependency semantics: canonical Depends-on parsing, durable
gates, reopen-aware merge evidence and the limited dependency watcher.

Cohesive sibling of ``pipeline.sub_issues`` (durable batches) and
``pipeline.parent_link``: no second GitHub client — all remote reads go
through the project's real ``GitHub`` object. This module must NOT import
``pipeline.api.*`` at module scope (that package eagerly imports the HTTP
service) and must NOT import ``pipeline.sub_issues`` (which builds on these
primitives).
"""
import json
import re
import time
from datetime import datetime, timezone

MARKER_PREFIX = 'sub-issue-batch'
_MARKER_LINE = re.compile(r'^<!--\s*sub-issue-batch:\s*(\S+)\s*-->$')
_DEP_TOKEN = re.compile(r'#(\d+)')
_FENCE = re.compile(r'^(```|~~~)')


class SubIssueError(Exception):
    """Contract-level failure; translated to an API error at the route."""

    def __init__(self, status, code, message):
        super().__init__(message)
        self.status, self.code, self.message = status, code, message


def utc_now():
    return datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')


def issue_ref(repo, number):
    """Neutral 'owner/repo#n' identity projection (no api.serialize import)."""
    owner, _, name = repo.partition('/')
    return {'owner': owner, 'repo': name, 'number': int(number),
            'url': f'https://github.com/{repo}/issues/{int(number)}'}


def is_not_found(exc):
    """Confirmed remote absence (verified 404 / GraphQL NOT_FOUND) vs unknown."""
    text = str(exc)
    return ('不存在' in text or 'NOT_FOUND' in text or '404' in text
            or 'not found' in text.lower())


def resolve_project(github, owner, repo):
    """Exact configured repo/project resolution; ambiguous overlap is rejected
    instead of trusting an arbitrary first match."""
    repo_full = f'{owner}/{repo}'
    matches = []
    for project, cfg in (getattr(github, 'projects', {}) or {}).items():
        allowed = cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        if any(item.casefold() == repo_full.casefold() for item in allowed):
            matches.append(project)
    if not matches:
        raise SubIssueError(404, 'not_found', 'unknown repo')
    if len(matches) > 1:
        raise SubIssueError(409, 'conflict',
                            'repository maps to multiple configured projects')
    return matches[0]


# -- Depends-on canonical parsing --------------------------------------------

def parse_depends_on(body):
    """Parse whole-line canonical ``Depends-on:`` declarations from a body.

    Returns ``(numbers, errors)``: the sorted unique dependency numbers and
    the raw malformed declaration lines (fenced example lines excluded).
    """
    numbers, errors = [], []
    fenced = False
    for raw in (body or '').splitlines():
        line = raw.strip()
        if _FENCE.match(line):
            fenced = not fenced
            continue
        if fenced or not line.lower().startswith('depends-on'):
            continue
        rest = line[len('depends-on'):]
        if not rest.startswith(':'):
            continue  # e.g. 'depends-ons: ...' is not a declaration
        rest = rest[1:].strip()
        tokens = [token.strip() for token in rest.split(',')] if rest else ['']
        if not rest or any(not _DEP_TOKEN.fullmatch(token) for token in tokens):
            errors.append(line)
            continue
        numbers.extend(int(token[1:]) for token in tokens)
    return sorted(set(numbers)), errors


def marker_line(marker):
    return f'<!-- {MARKER_PREFIX}: {marker} -->'


def extract_marker(body):
    """Exact whole-line batch marker (HTML comment) in a body, or None."""
    for raw in (body or '').splitlines():
        match = _MARKER_LINE.match(raw.strip())
        if match:
            return match.group(1)
    return None


def depends_line(numbers):
    return 'Depends-on: ' + ', '.join(f'#{n}' for n in sorted(numbers))


def topo_refs(items):
    """Topological order of batch refs over decoded depends_on_refs edges.

    Returns ``(ordered_refs, error)``; error is a human string on self/cycle.
    """
    refs = [item['ref'] for item in items]
    edges = {item['ref']: [dep for dep in item.get('depends_on_refs') or []
                           if isinstance(dep, str) and dep in refs]
             for item in items}
    ordered, done, visiting = [], set(), set()

    def visit(ref):
        if ref in done:
            return True
        if ref in visiting:
            return False
        visiting.add(ref)
        for dep in edges.get(ref, []):
            if not visit(dep):
                return False
        visiting.discard(ref)
        done.add(ref)
        ordered.append(ref)
        return True

    for ref in refs:
        if not visit(ref):
            return [], f'dependency cycle among batch refs (via {ref})'
    return ordered, None


def dependency_problem(github, project, repo, root_number, deps):
    """Structural check of a declared numeric dependency closure (#199).

    Walks the Depends-on graph starting from ``deps`` using issue_brief +
    canonical parsing. Returns None when the closure is acyclic (relative to
    the root and itself) and every visited dependency reads back; otherwise a
    short human diagnostic. A confirmed remote 404 is 'missing'; any other
    read failure is 'unknown' and never silently treated as satisfied. A
    normal provider closure proof is NOT a workaround for a structural
    cycle. One brief read per number per traversal (memoized)."""

    def visit(number, stack, memo):
        if number == root_number or number in stack:
            return f'dependency cycle at #{number}'
        if number in memo:
            return memo[number]
        try:
            brief = github.issue_brief(project, f'{repo}#{number}')
        except Exception as exc:
            memo[number] = ('missing dependency #' + str(number) if is_not_found(exc)
                            else 'unknown dependency #' + str(number))
            return memo[number]
        numbers, errors = parse_depends_on(brief.get('body') or '')
        if errors:
            memo[number] = (f'malformed dependency declaration on #{number}: '
                            + errors[0])
            return memo[number]
        problem = None
        for dep in numbers:
            problem = visit(dep, stack | {number}, memo)
            if problem:
                break
        memo[number] = problem
        return problem

    memo = {}
    for number in sorted(set(deps)):
        problem = visit(number, set(), memo)
        if problem:
            return problem
    return None


# -- merge evidence (GraphQL, reopen-aware) ------------------------------------

def merged_evidence(github, project, repo, number):
    """'merged' | 'closed_no_merge' | 'open' | 'unknown'.

    Positive proof is ONLY an actual same-repo PullRequest closer with
    merged=true on a closure that is still current (a reopen resets earlier
    closures). A closer with an unknown/missing repository is never positive.
    Transport failures propagate as 'unknown' — never a negative.
    """
    try:
        timeline = github.issue_closed_events(project, repo, number)
    except Exception:
        return 'unknown'
    state = (timeline.get('state') or '').upper() if isinstance(timeline, dict) else None
    if state == 'OPEN':
        return 'open'
    if state != 'CLOSED':
        return 'unknown'
    closers = timeline.get('closers')
    if not isinstance(closers, list):
        return 'unknown'
    for closer in closers:
        if not isinstance(closer, dict):
            continue  # closed without an observable PR closer
        merged = closer.get('merged')
        pull_number = closer.get('number')
        repository = (closer.get('repository') or {}).get('nameWithOwner')
        if not isinstance(pull_number, int) or pull_number < 1:
            continue
        if not isinstance(repository, str) or repository.casefold() != repo.casefold():
            continue  # cross-repo or unknown closer: never a positive proof
        if merged is True:
            return 'merged'  # GraphQL merged identity is authoritative
        return 'closed_no_merge'
    return 'closed_no_merge'


# -- durable dependency gates -----------------------------------------------------

def gate_values(body):
    """(dep numbers, first error) for admission gating; no deps → (None, None)."""
    numbers, errors = parse_depends_on(body)
    if not numbers and not errors:
        return None, None
    return numbers, (errors[0] if errors else None)


def refresh_gate(db, task_id, body):
    """Persist the gate for the CURRENT dependency declaration (caller's
    transaction, e.g. together with the IssueWatch snapshot/revision write).

    - no declaration: any existing gate is cleared (deps removed);
    - identical declaration: the gate is left untouched — a satisfied
      (woken) gate is not faked into completion, nor reset without cause;
    - changed declaration (deps or error): compare-and-set re-arms the gate
      (woken=0), so stale completion can never survive a body/revision edit.
    """
    numbers, error = gate_values(body)
    existing = db.execute('SELECT deps,error,woken FROM dependency_gates WHERE task_id=?',
                          (task_id,)).fetchone()
    if not numbers and not error:
        if existing is not None:
            db.execute('DELETE FROM dependency_gates WHERE task_id=?', (task_id,))
        return
    encoded = json.dumps(numbers or [])
    same = (existing is not None and existing['deps'] == encoded
            and (existing['error'] or None) == (error or None))
    if existing is None:
        db.execute('INSERT INTO dependency_gates(task_id,deps,error,updated_at) '
                   'VALUES(?,?,?,?)', (task_id, encoded, error, time.time()))
    elif not same:
        db.execute('UPDATE dependency_gates SET deps=?,error=?,woken=0,updated_at=? '
                   'WHERE task_id=?', (encoded, error, time.time(), task_id))


class DependencyWatcher:
    """Limited dependency scan: only re-reads facts for gated tasks, always
    under the task's OWN exact project/repo (an overlapping repo declared by
    another project is never used). Wake is the durable conditional gate
    update — it compares the read gate generation (deps + updated_at)
    atomically, so a stale read can never wake a re-armed gate. A verified
    own local mapped merged task also satisfies a dependency, independently
    of the external timeline (merge truth is never inferred from an issue
    close)."""

    def __init__(self, store, github, projects=None):
        self.store = store
        self.github = github
        self.projects = projects if projects is not None \
            else getattr(github, 'projects', {}) or {}

    def pending(self):
        with self.store.connection() as db:
            return [dict(row) for row in db.execute(
                'SELECT * FROM dependency_gates WHERE woken=0 ORDER BY task_id')]

    @staticmethod
    def _allowed(projects, project, repo):
        cfg = (projects or {}).get(project)
        if not cfg:
            return False
        allowed = cfg.get('repositories') or ([cfg['repo']] if cfg.get('repo') else [])
        return any(item.casefold() == (repo or '').casefold() for item in allowed)

    def _dependency_merged(self, project, repo, number):
        """A verified own local mapped merged task wins without any remote
        read; otherwise merge truth comes from the official timeline only."""
        with self.store.connection() as db:
            row = db.execute("SELECT state FROM tasks WHERE lower(issue)=lower(?) "
                             'AND project=? ORDER BY id LIMIT 1',
                             (f'{repo}#{number}', project)).fetchone()
        if row is not None and row['state'] == 'merged':
            return True
        return merged_evidence(self.github, project, repo, number) == 'merged'

    def tick(self):
        woken = 0
        for gate in self.pending():
            task = self.store.task(gate['task_id'])
            if task is None or task['state'] in ('closed', 'merged'):
                self.store.settle_dependency(gate['task_id'])
                continue
            repo = (task['repository'] or (task['issue'] or '').rsplit('#', 1)[0]).strip()
            if not self._allowed(self.projects, task['project'], repo):
                continue  # unknown scope: never wake
            deps = json.loads(gate['deps'] or '[]')
            if gate['error'] or not deps:
                continue  # malformed or empty declaration: parked for humans
            ready = True
            problem = dependency_problem(self.github, task['project'], repo,
                                         int((task['issue'] or '').rsplit('#', 1)[1]),
                                         deps)
            if problem:
                continue  # structural cycle/missing dep: parked for humans
            for number in deps:
                if not self._dependency_merged(task['project'], repo, number):
                    ready = False
                    break  # open / closed_no_merge / unknown all keep waiting
            if ready and self.store.wake_dependency(gate['task_id'], gate['deps'],
                                                    gate['updated_at']):
                woken += 1
        return woken
