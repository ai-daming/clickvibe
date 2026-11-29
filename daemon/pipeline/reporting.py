"""Render factual merge feedback from a verified PR and its description."""


def merge_report(project, repo, pr, details=None):
    url=f'https://github.com/{repo}/pull/{pr}'
    summary=''
    if details:
        try:
            data=details(project,repo,pr)
            url=data.get('url') or url
            summary='\n'+(data.get('title','')+'\n'+data.get('body','')).strip()[:2500]
        except Exception:
            summary='\n未能读取 PR 说明，请打开链接查看修改和验证。'
    return f'PR #{pr} 已合并：{url}{summary}\n业务验收按项目要求进行。'
