"""GitHub issue operations using the project's configured gh identity."""
import os
import re
import subprocess
import json
from pipeline.credentials import identity_env
from pipeline.read_retry import run_read,ReadOperationError


class GitHubError(Exception): pass


class GitHub:
    def __init__(self, projects, runner=subprocess.run):
        self.projects, self.runner = projects, runner

    def _run(self, project, args, *, read_operation=None):
        cfg = self.projects[project]
        env = identity_env(os.environ,cfg['gh_config_dir'])
        try:
            if read_operation:
                result=run_read(self.runner,['gh',*args],operation=read_operation,env=env,text=True,capture_output=True,timeout=30,check=True)
            else:
                result = self.runner(['gh', *args], env=env, text=True, capture_output=True, timeout=30, check=True)
        except ReadOperationError as exc:
            raise GitHubError(str(exc)) from exc
        except (OSError, subprocess.SubprocessError) as exc:
            raise GitHubError(f'GitHub command failed ({type(exc).__name__})') from exc
        return result.stdout.strip()

    def _verify(self, project, *, retry_read=False):
        actual = self._run(project,['api','user','--jq','.login'],read_operation='核验 GitHub 身份' if retry_read else None)
        if actual.casefold() != self.projects[project]['identity'].casefold():
            raise GitHubError('GitHub 已登录身份与项目配置不一致')


    def _allowed_repo(self,project,repo):
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {r.casefold() for r in allowed}:
            raise GitHubError('repository is outside configured project')

    @staticmethod
    def _normalize_issue(value):
        try:
            number=value['number']; created=value['created_at']; state=value['state']
            if type(number) is not int or number<1 or state not in ('open','closed'):
                raise ValueError('invalid issue')
            from datetime import datetime
            datetime.strptime(created,'%Y-%m-%dT%H:%M:%SZ')
            return {'number':number,'created_at':created,'updated_at':value.get('updated_at'),
                    'state':state,'title':value.get('title') or '', 'body':value.get('body') or '',
                    'author':(value.get('user') or {}).get('login') or ''}
        except (KeyError,TypeError,ValueError) as exc:
            raise GitHubError('invalid GitHub issue response') from exc

    def created_since(self,project,repo,since):
        self._allowed_repo(project,repo); self._verify(project,retry_read=True)
        found=[]; page=1
        while True:
            endpoint=f'repos/{repo}/issues?state=all&sort=created&direction=desc&per_page=100&page={page}'
            batch=json.loads(self._run(project,['api',endpoint],read_operation='查询新建 Issue'))
            if not isinstance(batch,list): raise GitHubError('invalid issue page')
            old=False
            for value in batch:
                if not isinstance(value,dict) or 'created_at' not in value: raise GitHubError('invalid issue page')
                if value['created_at'] < since: old=True; continue
                if 'pull_request' not in value: found.append(self._normalize_issue(value))
            if len(batch)<100 or old: break
            page+=1
        return found

    def issue_snapshot(self,project,issue):
        repo,number=issue.rsplit('#',1)
        self._allowed_repo(project,repo)
        if not number.isdigit() or int(number)<1: raise GitHubError('invalid issue number')
        self._verify(project,retry_read=True)
        data=json.loads(self._run(project,['api',f'repos/{repo}/issues/{number}'],read_operation='查询 Issue 内容'))
        if not isinstance(data,dict) or 'pull_request' in data: raise GitHubError('not an issue')
        result=self._normalize_issue(data)
        if result['number']!=int(number): raise GitHubError('issue identity mismatch')
        comments=[]; page=1
        while True:
            endpoint=f'repos/{repo}/issues/{number}/comments?per_page=100&page={page}'
            batch=json.loads(self._run(project,['api',endpoint],read_operation='查询 Issue 评论'))
            if not isinstance(batch,list): raise GitHubError('invalid issue comment page')
            for comment in batch:
                if not isinstance(comment,dict) or not isinstance(comment.get('id'),int):
                    raise GitHubError('invalid issue comment')
                comments.append({'id':comment['id'],'body':comment.get('body') or '',
                                 'author':(comment.get('user') or {}).get('login') or ''})
            if len(batch)<100: break
            page+=1
        result['comments']=comments
        return result

    def repository_id(self,project,repo):
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {r.casefold() for r in allowed}:
            raise GitHubError('repository is outside configured project')
        self._verify(project, retry_read=True)
        ident=self._run(project,['api',f'repos/{repo}','--jq','.id'],read_operation='查询 GitHub 仓库')
        if not ident.isdigit() or int(ident)<1: raise GitHubError('invalid repository identifier')
        return ident

    def attachment_urls(self,project,issue):
        import json
        repo,number=issue.rsplit('#',1)
        cfg=self.projects[project]; allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {r.casefold() for r in allowed} or not number.isdigit():
            raise GitHubError('issue is outside configured project')
        self._verify(project, retry_read=True)
        result=json.loads(self._run(project,['issue','view',number,'--repo',repo,'--json','body,comments'],read_operation='查询 Issue 附件'))
        bodies=[result.get('body') or '']+[item.get('body') or '' for item in result.get('comments',[])]
        pattern=r'https://github\.com/user-attachments/(?:assets|files)/[A-Za-z0-9._~/%-]+'
        return list(dict.fromkeys(url for body in bodies for url in re.findall(pattern,body)))

    def attachment_token(self,project):
        self._verify(project, retry_read=True)
        token=self._run(project,['auth','token'])
        if not token: raise GitHubError('GitHub token unavailable')
        return token

    def issue_context(self,project,repo):
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if not repo or repo.casefold() not in {r.casefold() for r in allowed}:
            raise GitHubError('repository is outside configured project')
        self._verify(project, retry_read=True)
        result=json.loads(self._run(project,['issue','list','--repo',repo,'--state','all','--limit','1000',
                                             '--json','number,title,state,url,body'],read_operation='查询 GitHub Issue'))
        if not isinstance(result,list) or any(not isinstance(item,dict) for item in result):
            raise GitHubError('invalid issue inventory')
        if len(result)>=1000:
            raise GitHubError('issue inventory exceeds available context')
        for item in result:
            body=item.get('body') or ''
            if len(body)>3000:
                item['body']=body[:3000]
                item['body_truncated']=True
        return result

    def create_issue(self, project, text, author, request_id, repository=None):
        self._verify(project, retry_read=True)
        config = self.projects[project]
        repos = config.get('repositories') or ([config['repo']] if config.get('repo') else [])
        repo = repository or config.get('default_repository') or config.get('repo') or (repos[0] if len(repos)==1 else None)
        if repo and repo.casefold() not in {r.casefold() for r in repos}:
            raise GitHubError('repository is outside configured project')
        if not repo:
            raise GitHubError('repository must be selected for this project')
        title = next((line.strip() for line in text.splitlines() if line.strip()), '需求')[:120]
        body = f'{text}\n\n---\n需求提出人（渠道用户）：{author}\n接入请求：{request_id}\n'
        url = self._run(project,['issue','create','--repo',repo,'--title',title,'--body',body])
        match = re.fullmatch(r'https://github\.com/([^/]+/[^/]+)/issues/(\d+)',url)
        if not match or match.group(1).casefold()!=repo.casefold():
            raise GitHubError('issue creation returned unexpected result; reconciliation required')
        try:
            current=json.loads(self._run(project,['issue','view',match.group(2),'--repo',repo,'--json','number,title,body'],read_operation='回读已创建的 Issue'))
            if current.get('number')!=int(match.group(2)) or current.get('title')!=title or current.get('body','').strip()!=body.strip():
                raise GitHubError('created issue differs from requested content; reconciliation required')
        except (ValueError,TypeError) as exc:
            raise GitHubError('created issue readback failed; reconciliation required') from exc
        return f'{match.group(1)}#{match.group(2)}'

    def append_note(self, issue, text, author, project):
        repo, number = issue.rsplit('#',1)
        config = self.projects[project]
        allowed = config.get('repositories') or [config.get('repo','')]
        if repo.casefold() not in {r.casefold() for r in allowed}:
            raise GitHubError('issue is outside configured project')
        self._verify(project)
        self._run(project,['issue','comment',number,'--repo',repo,'--body',f'渠道回复（{author}）：\n\n{text}'])

    def is_merged(self, project, repo, pr):
        self._verify(project)
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {item.casefold() for item in allowed}:
            raise GitHubError('PR is outside configured project')
        state=self._run(project,['pr','view',str(pr),'--repo',repo,'--json','state','--jq','.state'])
        return state == 'MERGED'

    def pr_state(self, project, repo, pr):
        """Strict PR state probe: returns 'OPEN'/'CLOSED'/'MERGED' exactly.

        Any unrecognized status raises so callers cannot mistake an unknown
        remote outcome for a confirmed unmerged PR."""
        self._verify(project)
        self._allowed_repo(project, repo)
        state=self._run(project,['pr','view',str(pr),'--repo',repo,'--json','state','--jq','.state'])
        if state not in ('OPEN','CLOSED','MERGED'):
            raise GitHubError(f'unrecognized PR state {state!r}')
        return state

    def pr_details(self, project, repo, pr):
        import json
        self._verify(project)
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {item.casefold() for item in allowed}:
            raise GitHubError('PR is outside configured project')
        return json.loads(self._run(project,['pr','view',str(pr),'--repo',repo,'--json','title,body,url']))

    def pr_refs(self, project, repo, pr):
        """Live PR refs for manual-approval verification: exact head/base OIDs.
        Any read failure raises GitHubError (never an unverifiable pass)."""
        import json
        self._verify(project)
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {item.casefold() for item in allowed}:
            raise GitHubError('PR is outside configured project')
        refs=json.loads(self._run(project,['pr','view',str(pr),'--repo',repo,
                                           '--json','headRefOid,baseRefOid,state']))
        head, base, state = refs.get('headRefOid'), refs.get('baseRefOid'), refs.get('state')
        for value in (head, base):
            if not isinstance(value, str) or len(value) != 40:
                raise GitHubError('unable to determine exact PR head/base')
        return {'head': head, 'base': base, 'state': state}

    def required_checks(self, project, repo, pr):
        """Required CI checks via `gh pr checks --required --json name,state,bucket`.

        Returns the parsed check list (possibly empty: an unambiguous no
        required checks result is treated neutrally because the provider
        answered). A command/API failure raises GitHubError so callers can
        never mistake an unverifiable state for green."""
        import json
        self._verify(project)
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {item.casefold() for item in allowed}:
            raise GitHubError('PR is outside configured project')
        raw=self._run(project,['pr','checks',str(pr),'--repo',repo,
                               '--required','--json','name,state,bucket'])
        checks=json.loads(raw)
        if not isinstance(checks, list):
            raise GitHubError('unrecognized required checks response')
        return checks

    def verify_issue(self, project, issue):
        repo, number=issue.rsplit('#',1)
        cfg=self.projects[project]
        allowed=cfg.get('repositories') or [cfg.get('repo','')]
        if repo.casefold() not in {item.casefold() for item in allowed} or not number.isdigit() or int(number)<1:
            raise GitHubError('issue is outside configured project')
        self._verify(project, retry_read=True)
        actual=self._run(project,['issue','view',number,'--repo',repo,'--json','number','--jq','.number'],read_operation='核验已有 Issue')
        if actual != number: raise GitHubError('unable to verify issue')

    # -- native sub-issue batch support (#199) ------------------------------

    def create_raw_issue(self, project, repo, title, body):
        """Create one issue with exact title/body and read it back; returns
        'owner/repo#n'. Same identity/read-after-write discipline as
        create_issue, without the intake suffix."""
        self._verify(project, retry_read=True)
        self._allowed_repo(project, repo)
        url = self._run(project,['issue','create','--repo',repo,'--title',title,'--body',body])
        match = re.fullmatch(r'https://github\.com/([^/]+/[^/]+)/issues/(\d+)',url)
        if not match or match.group(1).casefold()!=repo.casefold():
            raise GitHubError('issue creation returned unexpected result; reconciliation required')
        try:
            current=json.loads(self._run(project,['issue','view',match.group(2),'--repo',repo,'--json','number,title,body'],read_operation='回读已创建的 Issue'))
            if current.get('number')!=int(match.group(2)) or current.get('title')!=title or (current.get('body') or '').strip()!=body.strip():
                raise GitHubError('created issue differs from requested content; reconciliation required')
        except (ValueError,TypeError) as exc:
            raise GitHubError('created issue readback failed; reconciliation required') from exc
        return f'{match.group(1)}#{match.group(2)}'

    def issue_brief(self, project, issue):
        """Read-only single-call issue identity + title/state/body (no
        comments) for marker/Depends-on verification and admission."""
        repo, number = issue.rsplit('#',1)
        self._allowed_repo(project, repo)
        if not number.isdigit() or int(number)<1: raise GitHubError('invalid issue number')
        self._verify(project, retry_read=True)
        data=json.loads(self._run(project,['api',f'repos/{repo}/issues/{number}'],read_operation='回读 Issue 内容'))
        if not isinstance(data,dict) or 'pull_request' in data:
            raise GitHubError('not an issue')
        result=self._normalize_issue(data)
        if result['number']!=int(number): raise GitHubError('issue identity mismatch')
        return result

    _ISSUE_TIMELINE_QUERY = (
        'query($owner:String!,$name:String!,$number:Int!,$cursor:String){'
        ' repository(owner:$owner,name:$name){ nameWithOwner issue(number:$number){ number state'
        ' timelineItems(first:100,after:$cursor,itemTypes:[CLOSED_EVENT,REOPENED_EVENT]){'
        ' nodes{ __typename ... on ClosedEvent{ closer{ __typename'
        ' ... on PullRequest{ number merged repository{ nameWithOwner } } } } }'
        ' pageInfo{ hasNextPage endCursor } } } } }')

    def issue_closed_events(self, project, repo, number):
        """Official GraphQL issue timeline: current closure PR closers only.

        Returns {'state': 'OPEN'|'CLOSED'|..., 'closers': [PullRequest dict or
        None, ...]} where each PullRequest dict is {'number','merged',
        'repository':{'nameWithOwner'}}. REOPENED_EVENT resets earlier
        closures: only CLOSED events after the most recent reopen count.
        Repository/number identity and pageInfo shape are validated; any
        mismatch raises GitHubError so callers cannot mistake an unknown
        outcome for a fact."""
        self._allowed_repo(project, repo)
        self._verify(project, retry_read=True)
        owner, name = repo.split('/', 1)
        closers = []
        cursor = None
        seen_cursors = set()
        state = None
        while True:
            if cursor in seen_cursors:
                raise GitHubError('timeline pagination cursor repeated')
            seen_cursors.add(cursor)
            args = ['api', 'graphql', '-f', f'query={self._ISSUE_TIMELINE_QUERY}',
                    '-f', f'owner={owner}', '-f', f'name={name}',
                    '-F', f'number={int(number)}']
            if cursor:
                args += ['-f', f'cursor={cursor}']
            data = json.loads(self._run(project, args,
                                        read_operation='查询 Issue 关闭事件'))
            if not isinstance(data, dict) or not isinstance(data.get('data'), dict):
                raise GitHubError('unrecognized GraphQL timeline response')
            if data.get('errors'):
                raise GitHubError(f'GraphQL timeline query failed: '
                                  f"{data['errors'][0].get('type', 'ERROR')}")
            payload = data['data'].get('repository') or {}
            if (payload.get('nameWithOwner') or '').casefold() != repo.casefold():
                raise GitHubError('repository identity mismatch in timeline')
            issue = payload.get('issue') or {}
            if issue.get('number') != int(number):
                raise GitHubError('issue identity mismatch in timeline')
            state = issue.get('state')
            if state not in ('OPEN', 'CLOSED'):
                raise GitHubError('unrecognized issue state in timeline')
            timeline = issue.get('timelineItems') or {}
            page_info = timeline.get('pageInfo') or {}
            if not isinstance(page_info.get('hasNextPage'), bool):
                raise GitHubError('unrecognized timeline pageInfo')
            for node in timeline.get('nodes') or []:
                if not isinstance(node, dict):
                    raise GitHubError('unrecognized timeline node')
                kind = node.get('__typename')
                if kind == 'ReopenedEvent':
                    closers = []  # reopen resets earlier closures
                elif kind == 'ClosedEvent':
                    # Any closure after the most recent reopen is current.
                    closer = node.get('closer')
                    if isinstance(closer, dict) and closer.get('__typename') == 'PullRequest':
                        repository = (closer.get('repository') or {}).get('nameWithOwner')
                        if not isinstance(repository, str) or not isinstance(closer.get('number'), int) \
                                or not isinstance(closer.get('merged'), bool):
                            raise GitHubError('unrecognized ClosedEvent PullRequest closer')
                        closers.append({'number': closer['number'], 'merged': closer['merged'],
                                        'repository': {'nameWithOwner': repository}})
                    else:
                        closers.append(None)
            if not page_info['hasNextPage']:
                break
            cursor = page_info.get('endCursor')
            if not cursor:
                raise GitHubError('timeline pagination cursor missing')
        return {'state': state, 'closers': closers}
