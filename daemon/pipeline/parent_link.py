"""Single native GitHub parent association with readback/reconciliation (#190).

Shared entry point for #199 batch paths. Reuses the project's real ``GitHub``
object (same subprocess runner, authenticated identity verification and
repository allowlist) — no second GitHub client.

- ``verify`` is the dedicated read-only route for unknown-outcome retries:
  it only reads the parent's paginated sub_issues and reports whether the
  child is linked. Safe to call any number of times.
- ``ensure`` performs the readback first (``already`` wins over any write),
  then issues exactly one native association write using the child's numeric
  global ``.id`` (never ``replace_parent``), then re-reads to verify.

Both parents must be ``owner/repo#n`` refs and the parent owner must equal
the child owner (GitHub native sub-issue requirement). Any failed read or
write raises :class:`ParentLinkError`; callers keep their durable attempt
state and reconcile with the read-only ``verify`` — no second write is issued
while the outcome is unknown.
"""
import json

from pipeline.read_retry import ReadOperationError


class ParentLinkError(Exception):
    """Read or association failed; remote outcome may be unknown."""


class ParentLink:
    def __init__(self, github):
        self.github = github

    def _run(self, project, args, read_operation):
        github = self.github
        if not hasattr(github, '_run') or not hasattr(github, '_verify') \
                or not hasattr(github, '_allowed_repo'):
            raise ParentLinkError('GitHub client is not available')
        try:
            github._verify(project, retry_read=bool(read_operation))
            github._allowed_repo(project, args_repo(args))
            return github._run(project, args, read_operation=read_operation)
        except ReadOperationError as exc:
            raise ParentLinkError(str(exc)) from exc
        except Exception as exc:
            # GitHub raises GitHubError for remote failures; keep a uniform
            # ParentLinkError boundary for callers.
            if isinstance(exc, ParentLinkError):
                raise
            raise ParentLinkError(f'GitHub read/write failed ({type(exc).__name__})') from exc

    def _allowed(self, project, repo):
        """Authenticated repo allowlist check via the existing GitHub client.
        Wrapped as ParentLinkError so readback failures surface uniformly."""
        github = self.github
        if not hasattr(github, '_allowed_repo'):
            raise ParentLinkError('GitHub client is not available')
        try:
            github._allowed_repo(project, repo)
        except Exception as exc:
            if isinstance(exc, ParentLinkError):
                raise
            raise ParentLinkError(f'repository is outside configured project '
                                  f'({type(exc).__name__})') from exc

    def sub_issues(self, project, parent_repo, parent_number):
        """Whole paginated sub_issues list as [{'repo','number'},...], shape-checked.
        Raw JSON pages are fetched with gh api --paginate --slurp (no --jq) and
        flattened in Python so a jq/version mismatch can never hide a page."""
        self._allowed(project, parent_repo)
        raw = self._run(project, ['api', '--paginate', '--slurp',
                                  f'repos/{parent_repo}/issues/{parent_number}/sub_issues'],
                        read_operation='读回父 Issue 的 Sub-Issue')
        try:
            parsed = json.loads(raw)
            pages = parsed if isinstance(parsed, list) else [parsed]
            items = []
            for page in pages:
                if isinstance(page, list):
                    items.extend(page)
                elif page is not None:
                    items.append(page)
            result = []
            for item in items:
                url = item['repository_url']
                number = item['number']
                if not isinstance(url, str) or '/repos/' not in url or type(number) is not int:
                    raise ValueError('invalid sub-issue entry')
                repo = url.rsplit('/repos/', 1)[1]
                if repo.count('/') != 1:
                    raise ValueError('invalid repository identity')
                result.append({'repo': repo, 'number': number})
            return result
        except (ValueError, KeyError, TypeError) as exc:
            raise ParentLinkError('sub-issue readback returned unexpected data') from exc

    @staticmethod
    def is_linked(children, child_repo, child_number):
        return any(item['repo'].casefold() == child_repo.casefold()
                   and item['number'] == int(child_number) for item in children)

    def verify(self, project, child, parent):
        """Read-only reconciliation: is ``child`` already a native sub-issue of ``parent``?

        ``child`` and ``parent`` are 'owner/repo#n' refs; owners must match
        (same owner across repos is valid); both repos are allowlist-checked.
        """
        parent_repo, parent_number = parent.rsplit('#', 1)
        child_repo, child_number = child.rsplit('#', 1)
        if parent_repo.rsplit('/', 1)[0].casefold() != child_repo.rsplit('/', 1)[0].casefold():
            raise ParentLinkError('parent and child owner differ; native sub-issue rejected')
        self._allowed(project, child_repo)
        children = self.sub_issues(project, parent_repo, int(parent_number))
        return self.is_linked(children, child_repo, child_number)

    def ensure(self, project, child, parent):
        """Idempotent single association; readback wins over any write."""
        parent_repo, parent_number = parent.rsplit('#', 1)
        child_repo, child_number = child.rsplit('#', 1)
        if parent_repo.rsplit('/', 1)[0].casefold() != child_repo.rsplit('/', 1)[0].casefold():
            raise ParentLinkError('parent and child owner differ; native sub-issue rejected')
        self._allowed(project, child_repo)
        if self.verify(project, child, parent):
            return 'already'
        child_id = self._run(project, ['api', f'repos/{child_repo}/issues/{child_number}',
                                       '--jq', '.id'], read_operation='查询子 Issue 标识')
        if not child_id.isdigit():
            raise ParentLinkError('child issue identifier readback failed')
        self._run(project, ['api', f'repos/{parent_repo}/issues/{parent_number}/sub_issues',
                            '-X', 'POST', '-F', f'sub_issue_id={child_id}'], read_operation=None)
        if not self.verify(project, child, parent):
            raise ParentLinkError('association readback failed after write')
        return 'linked'


def args_repo(args):
    """Best-effort owner/repo extraction from the gh api args for the allowlist."""
    for arg in args:
        if arg.startswith('repos/') and arg.count('/') >= 3:
            return '/'.join(arg.split('/')[1:3])
    for index, arg in enumerate(args):
        if arg == '--repo' and index + 1 < len(args):
            return args[index + 1]
    return ''
