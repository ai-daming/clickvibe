"""Native sub-issue tree projection (#199): GET /api/v1/issues/.../tree.

Statuses reuse the shared TaskView projection (#194 model; gate-aware), one
view instance for the whole walk — no per-child store connections. Title is
returned where the frontend reads it: inside each ``issue`` object. An
externally proven merged child surfaces ``merged`` even when its local task
is stale or cancelled (task stays null without one). Diagnostics distinguish
confirmed not-found from remote unknown — an unavailable deeper subtree never
hides available siblings. Native pagination stays with ParentLink. No
unrelated state is written.
"""
from pipeline.api.serialize import TaskView, global_id, local_id
from pipeline.issue_dependencies import (SubIssueError, dependency_problem,
                                         is_not_found, issue_ref,
                                         merged_evidence, parse_depends_on,
                                         resolve_project)
from pipeline.parent_link import ParentLinkError

TREE_MAX_DEPTH = 2  # eager fan-out limit; the client follows deeper layers


def issue_tree(store, node_id, github, parent_link, owner, repo, number,
               depth=0, seen=None):
    if number < 1:
        raise SubIssueError(400, 'bad_request', 'issue number must be positive')
    project = resolve_project(github, owner, repo)
    parent = f'{owner}/{repo}#{number}'
    seen = set() if seen is None else seen
    if parent.casefold() in seen or depth > TREE_MAX_DEPTH:
        return None
    seen.add(parent.casefold())
    try:
        parent_brief = github.issue_brief(project, parent)
    except Exception as exc:
        if is_not_found(exc):
            raise SubIssueError(404, 'not_found', 'unknown issue')
        raise SubIssueError(503, 'unavailable', 'issue could not be read')
    try:
        children = parent_link.sub_issues(project, f'{owner}/{repo}', int(number))
    except ParentLinkError as exc:
        raise SubIssueError(503, 'unavailable', f'sub-issue read failed: {exc}')
    view = TaskView(store, node_id, 1)
    entries, dedup = [], set()
    summary = {'children': 0, 'merged': 0, 'waiting': 0, 'running': 0,
               'unavailable': 0}
    for child in children:
        child_repo, child_number = child['repo'], int(child['number'])
        child_ref = f'{child_repo}#{child_number}'
        key = child_ref.casefold()
        if key in dedup or key == parent.casefold():
            continue
        dedup.add(key)
        summary['children'] += 1
        entry = {'issue': issue_ref(child_repo, child_number),
                 'depends_on': [], 'task': None, 'status': None}
        try:
            brief = github.issue_brief(project, child_ref)
        except Exception as exc:
            entry['issue']['title'] = ''
            entry['unavailable_reason'] = 'not_found' if is_not_found(exc) else 'unknown'
            summary['unavailable'] += 1
            entries.append(entry)
            continue
        entry['issue']['title'] = brief.get('title') or ''
        numbers, errors = parse_depends_on(brief.get('body') or '')
        entry['depends_on'] = numbers
        if errors:
            entry['dependency_error'] = errors[0]
        elif numbers:
            # structural closure check: a cycle or missing branch is a
            # diagnostic even when the immediate facts look healthy
            problem = dependency_problem(github, project, child_repo,
                                         child_number, numbers)
            if problem:
                entry['dependency_error'] = problem
        status = None
        task_row = None
        with store.connection() as db:
            task_row = db.execute('SELECT * FROM tasks WHERE lower(issue)=lower(?) '
                                  'ORDER BY id LIMIT 1', (child_ref,)).fetchone()
        if task_row is not None:
            # real TaskView projection, one view object reused for the whole walk
            projected = view.detail(task_row['id'], full=False)
            entry['task'] = {'node_id': node_id, 'local_id': local_id(task_row['id']),
                             'global_task_id': global_id(node_id, task_row['id'])}
            if projected is not None:
                entry['status'] = projected.get('status')
                if projected.get('dependency_error'):
                    entry['dependency_error'] = projected['dependency_error']
        evidence = merged_evidence(github, project, child_repo, child_number)
        if evidence == 'merged':
            # External proven merge beats any stale local projection.
            entry['status'] = 'merged'
        if entry['status'] == 'merged':
            summary['merged'] += 1
        elif entry['status'] == 'waiting_dependency':
            summary['waiting'] += 1
        elif entry['status'] in ('running', 'review'):
            summary['running'] += 1
        if depth < TREE_MAX_DEPTH:
            owner_part, _, name_part = child_repo.partition('/')
            if name_part:
                try:
                    nested = issue_tree(store, node_id, github, parent_link,
                                        owner_part, name_part, child_number,
                                        depth=depth + 1, seen=seen)
                except SubIssueError:
                    nested = None  # deeper layer unavailable: keep this child
                if nested is not None:
                    entry['children'] = nested['children']
        entries.append(entry)
    tree = {'issue': {**issue_ref(f'{owner}/{repo}', int(number)),
                      'title': parent_brief.get('title') or ''},
            'children': entries}
    if depth == 0:
        tree['summary'] = summary
    return tree
