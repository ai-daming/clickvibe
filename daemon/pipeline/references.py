"""Parse GitHub issue references independently of the chat channel."""
import re
ISSUE_URL = re.compile(r'https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([1-9][0-9]*)(?![0-9])', re.I)
BARE_ISSUE = re.compile(r'(?<![\w./-])#([1-9][0-9]*)(?![0-9])')
ISSUE_REF = re.compile(r'(?<![\w./-])([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#([1-9][0-9]*)(?![0-9])')


def issue_reference(project, text):
    matches = [(m.group(1),int(m.group(2))) for pattern in (ISSUE_URL,ISSUE_REF) for m in pattern.finditer(text)]
    bare=[int(m.group(1)) for m in BARE_ISSUE.finditer(text)]
    if bare:
        repos=project.get('repositories') or ([project['repo']] if project.get('repo') else [])
        default=project.get('default_repository') or project.get('repo') or (repos[0] if len(repos)==1 else None)
        if not default: raise ValueError('issue repository requires clarification')
        matches.extend((default,n) for n in bare)
    unique = list(dict.fromkeys((r.lower(),n) for r,n in matches))
    if not unique: return None
    if len(unique)!=1: raise ValueError('multiple issue references require clarification')
    repos = project.get('repositories') or ([project['repo']] if project.get('repo') else [])
    if unique[0][0] not in {r.lower() for r in repos}:
        raise ValueError('issue is not in this project')
    return unique[0]
