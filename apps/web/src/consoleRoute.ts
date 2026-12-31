import { OPS_SUBVIEWS, type OpsSubview } from './components/ops/contracts'

const projectPages = ['chats', 'todo', 'queue', 'config', 'logs', 'usage', 'storage'] as const

export type IssueListView = 'list' | 'graph'

export type ProjectRoute = { kind: 'project'; project: string } & (
  | { page: 'home' | 'workbench' | (typeof projectPages)[number] }
  | { page: 'chat'; chatId: string }
  | { page: 'issues'; view: IssueListView }
  | { page: 'issue'; issueId: string }
)

export type SystemRoute = { kind: 'system'; page: OpsSubview; project?: string }

export type ConsoleDestination =
  | { kind: 'root' }
  | { kind: 'system-root'; project?: string }
  | ProjectRoute
  | SystemRoute

export type ConsoleRoute = ConsoleDestination | { kind: 'invalid'; pathname: string }

function validSegment(value: string): boolean {
  // Match the SPA fallback: encoded slashes may belong to an ID, but no
  // slash-delimited part of the decoded segment may be a dot segment.
  return value !== '' && !value.includes('\0') &&
    !value.split('/').some((part) => part === '.' || part === '..')
}

/** Parse location.pathname and location.search without normalizing the current URL. */
export function parseConsoleRoute(pathname: string, search = ''): ConsoleRoute {
  const invalid = { kind: 'invalid', pathname } as const
  if (pathname === '/') return { kind: 'root' }
  if (!pathname.startsWith('/') || /[?#]/.test(pathname)) return invalid

  let segments: string[]
  try {
    segments = pathname.slice(1).split('/').map((segment) => decodeURIComponent(segment))
  } catch {
    return invalid
  }
  if (!segments.every(validSegment)) return invalid

  const [area, projectOrPage, section, id] = segments
  const query = new URLSearchParams(search)
  if (area === 'system') {
    const project = query.get('project')
    const scope = project ? { project } : {}
    if (segments.length === 1) return { kind: 'system-root', ...scope }
    const page = OPS_SUBVIEWS.find(({ id }) => id === projectOrPage)?.id
    if (segments.length === 2 && page) return { kind: 'system', page, ...scope }
  }

  if (area !== 'projects' || !projectOrPage) return invalid
  const project = projectOrPage
  const base = { kind: 'project', project } as const
  if (segments.length === 2) return { ...base, page: 'home' }
  if (segments.length === 3) {
    if (section === 'workbench') return { ...base, page: 'workbench' }
    if (section === 'issues') {
      return { ...base, page: 'issues', view: query.get('view') === 'graph' ? 'graph' : 'list' }
    }
    const page = projectPages.find((page) => page === section)
    if (page) return { ...base, page }
  }
  if (segments.length === 4) {
    if (section === 'chats') return { ...base, page: 'chat', chatId: id }
    if (section === 'issues') return { ...base, page: 'issue', issueId: id }
  }
  return invalid
}

function encodeSegment(value: string): string {
  if (!validSegment(value)) throw new TypeError('Invalid console route segment')
  return encodeURIComponent(value)
}

/**
 * Route identity for system scopes (issue #1135): two live addresses name
 * the same system position when they resolve to the same page and project,
 * however the project query is percent-encoded (`a%20b` vs the built
 * `a+b`) or extended with unrelated parameters. Comparing raw href strings
 * would reject a legitimate history entry and force a history rewrite.
 */
export function sameSystemRoute(live: ConsoleRoute, page?: OpsSubview, project?: string): boolean {
  if (live.kind !== 'system' && live.kind !== 'system-root') return false
  const livePage = live.kind === 'system' ? live.page : undefined
  return livePage === page && (live.project ?? '') === (project ?? '')
}

/** Build a console address from decoded route values. Landing decisions belong to the caller. */
export function buildConsoleRoute(route: ConsoleDestination): string {
  if (route.kind === 'root') return '/'
  if (route.kind === 'system' || route.kind === 'system-root') {
    const path = route.kind === 'system' ? '/system/' + route.page : '/system'
    return route.project ? path + '?' + new URLSearchParams({ project: route.project }) : path
  }

  const path = '/projects/' + encodeSegment(route.project)
  switch (route.page) {
    case 'home': return path
    case 'workbench': return path + '/workbench'
    case 'chat': return path + '/chats/' + encodeSegment(route.chatId)
    case 'issue': return path + '/issues/' + encodeSegment(route.issueId)
    case 'issues': return path + '/issues' + (route.view === 'graph' ? '?view=graph' : '')
    default: return path + '/' + route.page
  }
}
