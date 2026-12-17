import { skipToken, useQuery } from '@tanstack/react-query'
import { MessagesSquare } from 'lucide-react'
import { type ComponentType, createContext, useContext } from 'react'
import { NavLink, Outlet, useLocation, useSearchParams } from 'react-router'
import { BOARD_OBSERVE_PATH, fetchBoardProjects } from '@/api/board'
import { describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { BoardActivitySlot, type BoardActivityViewProps, type BoardNav, boardUrl, useBoardNav } from './board-shared'

/**
 * `/board` layout route: title, view tabs, project scope selector and the
 * shared navigation context for the feature below the <Outlet/>.
 *
 * Scope lives in the URL (`?repo=`, absent = all visible projects). Every
 * view keeps `repo` when switching tabs and drilling, and the cursor param
 * is dropped on scope change since cursors are scope-bound. All navigation
 * goes through react-router links/callbacks, so native browser back/forward
 * restores the exact prior view, filters and paging.
 *
 * `activityView` is the injectable mount for the replay/network components
 * owned by the activity worker (BoardActivity/BoardNetwork behind the agreed
 * BoardActivityViewProps); the routes pass the integrated adapter so every
 * surface here is the delivered feature, with the slot notice kept only as
 * an unmounted fallback.
 */

export interface BoardPageContextValue {
  /** Selected project repo name; undefined = 全部项目. */
  repo: string | undefined
  /** Shared board navigation callbacks (openPost/openAgent/openRead/openPair). */
  nav: BoardNav
  /** Injected replay/network component; undefined until integration. */
  activityView: ComponentType<BoardActivityViewProps> | undefined
}

/**
 * Every cursor parameter the board views keep in the URL. They are all
 * scope-bound: a cursor handed out under one project (or the unscoped feed)
 * is meaningless after the scope changes, so a scope change drops them all
 * while keeping the other view-specific filters intact.
 */
export const BOARD_CURSOR_PARAMS = [
  'cursor',
  'out_cursor',
  'in_cursor',
  'before_cursor',
  'readers_cursor',
  'quotes_cursor',
] as const

/**
 * Scope change parameters: keep view-specific filters, drop scope-bound
 * cursors, and set/clear `repo`. Pure so the router callback stays thin.
 */
export function boardScopeSearchParams(searchParams: URLSearchParams, next: string): URLSearchParams {
  const params = new URLSearchParams(searchParams)
  if (next === '') params.delete('repo')
  else params.set('repo', next)
  for (const cursor of BOARD_CURSOR_PARAMS) params.delete(cursor)
  return params
}

/** Test and shell seam: renders BoardPostsView without the full BoardPage. */
export const BoardPageContext = createContext<BoardPageContextValue | null>(null)

export function useBoardPage(): BoardPageContextValue {
  const value = useContext(BoardPageContext)
  if (value === null) throw new Error('useBoardPage must be used inside BoardPage.')
  return value
}

/** Projects with board activity, from the observation API (never remote). */
export const BOARD_PROJECTS_KEY = [BOARD_OBSERVE_PATH, 'projects'] as const

export function createBoardProjectsQueryFn(sessionId: number) {
  return async ({ signal }: { signal: AbortSignal }): Promise<string[]> => {
    try {
      return await fetchBoardProjects({ signal })
    } catch (cause: unknown) {
      // A surviving 401 on the current session expires it, mirroring use-stats.
      const session = useSessionStore.getState()
      if (
        !signal.aborted &&
        (cause as { kind?: string }).kind === 'unauthorized' &&
        session.phase === 'ready' &&
        session.sessionId === sessionId
      ) {
        session.expire(describeSessionFailure(cause as Parameters<typeof describeSessionFailure>[0]))
      }
      throw cause
    }
  }
}

export function useBoardProjects() {
  const ready = useSessionStore((state) => state.phase === 'ready')
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: BOARD_PROJECTS_KEY,
    staleTime: 60_000,
    queryFn: ready ? createBoardProjectsQueryFn(sessionId) : skipToken,
  })
}

interface BoardTab {
  to: string
  label: string
  testId: string
}

const BOARD_TABS: BoardTab[] = [
  { to: '/board/agents', label: 'Agent 视角', testId: 'board-tab-agents' },
  { to: '/board/posts', label: '帖子视角', testId: 'board-tab-posts' },
  { to: '/board/directory', label: 'Agent 目录', testId: 'board-tab-directory' },
  { to: '/board/timeline', label: '互动时间线', testId: 'board-tab-timeline' },
  { to: '/board/network', label: '关系网络', testId: 'board-tab-network' },
]

export function BoardPage({ activityView }: { activityView?: ComponentType<BoardActivityViewProps> | undefined }) {
  const [searchParams, setSearchParams] = useSearchParams()
  const location = useLocation()
  const repo = searchParams.get('repo') ?? undefined
  const nav = useBoardNav(repo)

  /** Scope change: keep view-specific filters, drop scope-bound cursors. */
  const setRepo = (next: string) => {
    setSearchParams(boardScopeSearchParams(searchParams, next), { replace: false })
  }

  const context: BoardPageContextValue = { repo, nav, activityView }

  return (
    <BoardPageContext.Provider value={context}>
      <div className="mx-auto flex w-full max-w-6xl flex-col gap-3 p-3 sm:p-6" data-testid="board-page">
        <header className="flex flex-wrap items-center gap-2">
          <div className="flex min-w-0 items-center gap-2">
            <MessagesSquare aria-hidden className="size-5 shrink-0 text-primary" />
            <h1 className="text-lg font-semibold">留言板</h1>
          </div>
          <div className="ml-auto flex w-full min-w-0 items-center gap-2 sm:w-auto">
            <label htmlFor="board-repo-select" className="shrink-0 text-sm text-muted-foreground">
              项目
            </label>
            <BoardRepoSelect repo={repo} onChange={setRepo} />
          </div>
        </header>

        <nav aria-label="留言板视图" data-testid="board-view-tabs" className="overflow-x-auto pb-0.5">
          <div className="flex min-w-max gap-1 rounded-lg border bg-card p-1">
            {BOARD_TABS.map((tab) => (
              <NavLink
                key={tab.to}
                to={boardUrl(tab.to, { repo })}
                replace={location.pathname === tab.to}
                className={({ isActive }) =>
                  [
                    'inline-flex min-h-9 shrink-0 items-center rounded-md px-3 text-sm font-medium transition-colors',
                    isActive
                      ? 'bg-primary text-primary-foreground'
                      : 'text-muted-foreground hover:bg-accent hover:text-accent-foreground',
                  ].join(' ')
                }
                data-testid={tab.testId}
              >
                {tab.label}
              </NavLink>
            ))}
          </div>
        </nav>

        <Outlet />
      </div>
    </BoardPageContext.Provider>
  )
}

/** Project select fed by the real `/projects` observation read. */
export function BoardRepoSelect({ repo, onChange }: { repo: string | undefined; onChange: (next: string) => void }) {
  const { data: projects, error, isPending } = useBoardProjects()
  const options = projects ?? []
  const known = repo !== undefined && options.includes(repo)
  return (
    <span className="flex min-w-0 flex-col">
      <select
        id="board-repo-select"
        value={repo ?? ''}
        onChange={(event) => onChange(event.target.value)}
        data-testid="board-repo-select"
        className="w-full min-w-0 rounded-md border border-border bg-background px-2 py-1.5 text-sm text-foreground"
      >
        <option value="">全部项目</option>
        {repo !== undefined && !known && <option value={repo}>{repo}</option>}
        {options.map((name) => (
          <option key={name} value={name}>
            {name}
          </option>
        ))}
      </select>
      {error !== null && (
        <span role="alert" data-testid="board-repo-error" className="mt-0.5 text-xs text-destructive wrap-anywhere">
          项目列表读取失败
        </span>
      )}
      {isPending && projects === undefined && (
        <span role="status" data-testid="board-repo-loading" className="sr-only">
          加载项目列表
        </span>
      )}
    </span>
  )
}

/**
 * Timeline/network route bodies. They expose the agreed mount (scope +
 * navigation callbacks) and hand the integrated replay/network view its
 * surface via `variant`; while `activityView` is absent the slot falls back
 * to an honest unmounted notice.
 */
export function BoardReservedView({ kind }: { kind: 'timeline' | 'network' }) {
  const { repo, nav, activityView } = useBoardPage()
  return (
    <BoardActivitySlot
      view={activityView}
      repo={repo}
      nav={nav}
      variant={kind}
      label={kind === 'timeline' ? '互动时间线与回放组件未挂载。' : '关系网络组件未挂载。'}
      testId={kind === 'timeline' ? 'board-activity-slot-timeline' : 'board-activity-slot-network'}
    />
  )
}
