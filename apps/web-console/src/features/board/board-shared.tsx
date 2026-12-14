import { useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query'
import { type ComponentType, useCallback, useMemo, useState } from 'react'
import { useNavigate, useSearchParams } from 'react-router'
import { RotateCw, SearchX, TriangleAlert } from 'lucide-react'
import type { BoardList } from '@/api/board'
import { Button } from '@/components/ui/button'
import { type ApiFailure, asApiFailure, isRetryable, toSingleLine } from '@/lib/api-error'
import { cn } from '@/lib/utils'

/**
 * Presentation and state helpers shared by the board feature.
 *
 * Everything here is data-driven from the wire contract (api/board.ts) and
 * themed through existing design tokens only. The activity/network Worker
 * integrates through `BoardActivityViewProps` and `BoardActivitySlot`: the
 * component stays injectable so the shell, agent and pair views compile and
 * unit-test without importing any parallel worker's modules.
 */

/** A board "owner" identity as rendered by shared pieces. */
export interface BoardIdentity {
  id: string
  name: string
  role: string
  repo: string
  issue: number | null
  label: string
}

/** Navigation callbacks the activity/network worker components receive. */
export interface BoardNav {
  openPost(id: number): void
  openAgent(id: string): void
  openRead(id: number): void
  openPair(from: string, to: string): void
}

/**
 * Public props of the replay/network components owned by the activity
 * worker (agreed via Lead): scope plus the shared navigation callbacks.
 * `repo` absent means all visible projects; `agent`/`peer` are opaque IDs.
 * `variant` picks which surface the slot mounts: `timeline` (the global,
 * personal and pair timeline/replay, also the default) or `network` (the
 * global contact network).
 */
export interface BoardActivityViewProps extends BoardNav {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  variant?: 'timeline' | 'network' | undefined
}

/** Build /board URLs with URLSearchParams, skipping absent values. */
export function boardUrl(path: string, params: Record<string, string | undefined | null>): string {
  const search = new URLSearchParams()
  for (const [key, value] of Object.entries(params)) {
    if (value) search.set(key, value)
  }
  const qs = search.toString()
  return qs === '' ? path : `${path}?${qs}`
}

/** Shared board navigation over native browser history. */
export function useBoardNav(repo: string | undefined): BoardNav {
  const navigate = useNavigate()
  return useMemo<BoardNav>(
    () => ({
      openPost: (id) => navigate(boardUrl(`/board/posts/${id}`, { repo })),
      openAgent: (id) => navigate(boardUrl('/board/agents', { agent: id, repo })),
      openRead: (id) => navigate(boardUrl(`/board/reads/${id}`, { repo })),
      openPair: (from, to) => navigate(boardUrl('/board/pair', { agent: from, peer: to, repo })),
    }),
    [navigate, repo],
  )
}

/**
 * Reserved mount point for the activity/network views. `view` stays
 * injectable so this module never imports a parallel worker's files; until
 * integration it renders an honest reserved notice (this is a seam, not a
 * delivered feature).
 */
export const BOARD_ACTIVITY_SLOT_TESTID = 'board-activity-slot'

export function BoardActivitySlot({
  view,
  label,
  testId = BOARD_ACTIVITY_SLOT_TESTID,
  nav,
  repo,
  agent,
  peer,
  variant,
}: {
  view?: ComponentType<BoardActivityViewProps> | undefined
  nav: BoardNav
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  label: string
  testId?: string
  variant?: 'timeline' | 'network' | undefined
}) {
  if (view) {
    const ActivityView = view
    return (
      <ActivityView
        repo={repo}
        agent={agent}
        peer={peer}
        variant={variant}
        openPost={nav.openPost}
        openAgent={nav.openAgent}
        openRead={nav.openRead}
        openPair={nav.openPair}
      />
    )
  }
  return (
    <div
      data-testid={testId}
      className="rounded-lg border border-dashed border-border bg-card p-4 text-sm text-muted-foreground"
    >
      {label}
    </div>
  )
}

/** Stable per-identity hue; deterministic across renders, sessions and themes. */
function identityHue(id: string): number {
  let hash = 0
  for (const ch of id) hash = (hash * 31 + (ch.codePointAt(0) ?? 0)) >>> 0
  return hash % 360
}

function firstInitial(name: string, id: string): string {
  const source = name !== '' ? name : id
  const first = [...source][0]
  return (first ?? 'A').toUpperCase()
}

const AVATAR_SIZE = {
  sm: 'size-7 text-[11px]',
  md: 'size-9 text-sm',
  lg: 'size-14 text-xl',
} as const

/**
 * Stable avatar for a trusted agent identity: a deterministic hue derived
 * from the opaque ID (never the display name or label), the first character
 * of the verified profile name (or the ID when unnamed) as fallback.
 */
export function AgentAvatar({
  agent,
  size = 'md',
  className,
  testId,
}: {
  agent: Pick<BoardIdentity, 'id' | 'name'>
  size?: keyof typeof AVATAR_SIZE
  className?: string
  testId?: string
}) {
  return (
    <span
      aria-hidden
      data-testid={testId}
      className={cn(
        'inline-flex shrink-0 select-none items-center justify-center rounded-full font-semibold text-white',
        AVATAR_SIZE[size],
        className,
      )}
      style={{ backgroundColor: `oklch(0.58 0.12 ${identityHue(agent.id)})` }}
    >
      {firstInitial(agent.name, agent.id)}
    </span>
  )
}

/** Display name per contract: verified profile name, else the stable ID. */
export function boardDisplayName(agent: Pick<BoardIdentity, 'name' | 'id'>): string {
  return agent.name !== '' ? agent.name : agent.id
}

/**
 * Renders post bodies as untrusted text with the original whitespace and
 * newlines preserved (React escapes; CSS keeps the layout).
 */
export function SafeBody({ text, className, testId }: { text: string; className?: string; testId?: string }) {
  return (
    <div data-testid={testId} className={cn('wrap-anywhere whitespace-pre-wrap break-words', className)}>
      {text}
    </div>
  )
}

/**
 * Display-only formatting of an RFC3339 timestamp. Never used to sort,
 * rebuild cursors, or derive boundaries — order always comes from the server.
 */
export function formatBoardTime(at: string): string {
  const date = new Date(at)
  if (Number.isNaN(date.getTime())) return at
  const pad = (value: number) => String(value).padStart(2, '0')
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`
}

/**
 * Bounded, single-line, phase-named failure description for board reads.
 * Causes arrive already redacted/bounded from lib/api-error.
 */
export function describeBoardFailure(failure: ApiFailure): string {
  switch (failure.kind) {
    case 'unauthorized':
      return '读取失败（登录状态已过期）：请重新登录后再查看留言板。'
    case 'server':
      return `读取失败（服务器 ${failure.status}）${failure.message === '' ? '' : `：${toSingleLine(failure.message)}`}`
    case 'malformed':
      return `读取失败（响应格式异常）${failure.message === '' ? '' : `：${toSingleLine(failure.message)}`}`
    case 'network':
      return `读取失败（网络原因）${failure.cause === '' ? '' : `：${toSingleLine(failure.cause)}`}`
  }
}

/** Loading state, visually distinct from empty and failure. */
export function BoardLoadingPanel({
  label = '加载中…',
  testId = 'board-loading',
}: {
  label?: string
  testId?: string
}) {
  return (
    <div role="status" data-testid={testId} className="rounded-lg border bg-card p-4 text-sm text-muted-foreground">
      {label}
    </div>
  )
}

/**
 * True-empty vs no-search-results state. The two cases render differently so
 * a failed or filtered read can never be mistaken for "no interactions".
 */
export function BoardEmptyPanel({
  title,
  hint,
  testId = 'board-empty',
  results = false,
}: {
  title: string
  hint?: string
  testId?: string
  /** True when the scope has records but the current query matched none. */
  results?: boolean
}) {
  return (
    <div
      data-testid={results ? 'board-no-results' : testId}
      className="flex flex-col items-center gap-2 rounded-lg border border-dashed border-border bg-card p-6 text-center"
    >
      {results ? (
        <SearchX aria-hidden className="size-6 text-muted-foreground" />
      ) : (
        <span aria-hidden className="text-2xl" data-testid={`${results ? 'board-no-results' : testId}-icon`}>
          ·
        </span>
      )}
      <p className="text-sm font-medium text-foreground" data-testid="board-empty-title">
        {title}
      </p>
      {hint !== undefined && hint !== '' && <p className="text-xs text-muted-foreground">{hint}</p>}
    </div>
  )
}

/** Failure state with phase, bounded single-line cause and a valid retry action. */
export function BoardFailurePanel({
  failure,
  onRetry,
  retrying = false,
  testId = 'board-failure',
}: {
  failure: unknown
  onRetry: () => void
  retrying?: boolean
  testId?: string
}) {
  const apiFailure = asApiFailure(failure)
  const retryable = isRetryable(apiFailure)
  return (
    <div
      role="alert"
      data-testid={testId}
      className="flex flex-col items-start gap-2 rounded-lg border border-destructive/40 bg-destructive/5 p-4"
    >
      <div className="flex items-start gap-2 text-sm text-destructive">
        <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        <p className="min-w-0 wrap-anywhere" data-testid="board-failure-message">
          {describeBoardFailure(apiFailure)}
        </p>
      </div>
      {retryable && (
        <button
          type="button"
          onClick={onRetry}
          disabled={retrying}
          data-testid="board-failure-retry"
          className="inline-flex min-h-9 items-center gap-1.5 rounded-md border px-3 text-sm font-medium text-foreground transition-colors hover:bg-accent disabled:opacity-50"
        >
          <RotateCw aria-hidden className={cn('size-4', retrying && 'animate-spin')} />
          重试
        </button>
      )}
    </div>
  )
}

/**
 * Chained list paging shared by every board list surface.
 *
 * The URL carries only the cursor of the last loaded page (`targetCursor`).
 * Restoring that cursor re-walks pages from the first one, so native back
 * returns to the exact prior items even after drilling into a detail and
 * coming back. Each page is individually cached under its own key, so a
 * re-walk reuses already-fetched pages. Walking is explicitly bounded; if
 * the bound is hit before the target cursor, the result is marked instead
 * of silently truncated.
 */
export interface BoardChainData<T> {
  items: T[]
  /** Cursor of the next unloaded page; undefined at the list end. */
  nextCursor: string | undefined
  total: number | undefined
  /** True when the explicit walk bound stopped before the target cursor. */
  reachedBound?: boolean
}

const BOARD_CHAIN_PAGE_BOUND = 50

export interface BoardChainResult<T> extends BoardChainData<T> {
  isPending: boolean
  /** True while intermediate pages load to restore a deeper cursor. */
  isSeeking: boolean
  error: unknown
  /** True while the next page is being appended by loadMore. */
  isLoadingMore: boolean
  /** Failure of the last loadMore attempt (rendered inline, list stays). */
  loadError: unknown
  hasMore: boolean
  loadMore(): void
  /** Bounded retry of the whole chain walk (cached pages are reused). */
  refetch(): void
}

export function useBoardChain<T>({
  scopeKey,
  targetCursor,
  fetchPage,
  enabled = true,
}: {
  scopeKey: QueryKey
  targetCursor: string | undefined
  fetchPage: (cursor: string, signal: AbortSignal) => Promise<BoardList<T>>
  enabled?: boolean
}): BoardChainResult<T> {
  const queryClient = useQueryClient()
  const [isLoadingMore, setLoadingMore] = useState(false)
  const [loadError, setLoadError] = useState<unknown>(null)

  const aggregateKey = useMemo<QueryKey>(() => [...scopeKey, 'chain', targetCursor ?? 'end'], [scopeKey, targetCursor])

  const query = useQuery({
    queryKey: aggregateKey,
    enabled,
    staleTime: Number.POSITIVE_INFINITY,
    queryFn: async ({ signal }): Promise<BoardChainData<T>> => {
      let cursor = ''
      const items: T[] = []
      let total: number | undefined
      for (let walked = 0; walked < BOARD_CHAIN_PAGE_BOUND; walked += 1) {
        const pageCursor = cursor
        if (signal.aborted) throw signal.reason
        const list = await queryClient.fetchQuery<BoardList<T>>({
          queryKey: [...scopeKey, 'page', pageCursor],
          queryFn: () => fetchPage(pageCursor, signal),
        })
        items.push(...list.items)
        if (list.total !== undefined) total = list.total
        if (list.nextCursor === undefined || list.nextCursor === targetCursor || list.nextCursor === pageCursor) {
          return {
            items,
            nextCursor: list.nextCursor === pageCursor ? undefined : list.nextCursor,
            total,
            ...(list.nextCursor === pageCursor && list.nextCursor !== undefined ? { reachedBound: true } : {}),
          }
        }
        cursor = list.nextCursor
      }
      // Explicit client-side bound: keep the pages and say so.
      return { items, nextCursor: undefined, total, reachedBound: true }
    },
  })

  const loadMore = useCallback(() => {
    const current = queryClient.getQueryData<BoardChainData<T>>(aggregateKey)
    if (!current || current.nextCursor === undefined || isLoadingMore) return
    const next = current.nextCursor
    setLoadingMore(true)
    setLoadError(null)
    queryClient
      .fetchQuery<BoardList<T>>({
        queryKey: [...scopeKey, 'page', next],
        queryFn: ({ signal }) => fetchPage(next, signal),
      })
      .then((page) => {
        queryClient.setQueryData<BoardChainData<T>>(aggregateKey, (prev) =>
          prev
            ? {
                items: [...prev.items, ...page.items],
                nextCursor: page.nextCursor,
                total: page.total ?? prev.total,
              }
            : prev,
        )
      })
      .catch((cause: unknown) => {
        setLoadError(cause)
      })
      .finally(() => {
        setLoadingMore(false)
      })
  }, [aggregateKey, fetchPage, isLoadingMore, queryClient, scopeKey])

  const data = query.data
  return {
    items: data?.items ?? [],
    nextCursor: data?.nextCursor,
    total: data?.total,
    reachedBound: data?.reachedBound === true,
    isPending: query.isPending,
    isSeeking: query.isFetching && !query.isPending,
    error: query.error,
    isLoadingMore,
    loadError,
    hasMore: data?.nextCursor !== undefined,
    loadMore,
    refetch: () => {
      void query.refetch()
    },
  }
}

/**
 * Load-more button shared by every chained list: appends the next page and
 * records the new boundary cursor in the URL (replace) so native back
 * restores the exact prior list state.
 */
export function LoadMoreButton({
  cursorParam,
  nextCursor,
  loading,
  onLoadMore,
  testId,
}: {
  cursorParam: string
  nextCursor: string | undefined
  loading: boolean
  onLoadMore: () => void
  testId: string
}) {
  const [, setSearchParams] = useSearchParams()
  if (nextCursor === undefined) return null
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      disabled={loading}
      data-testid={testId}
      onClick={() => {
        onLoadMore()
        setSearchParams(
          (prev) => {
            const next = new URLSearchParams(prev)
            next.set(cursorParam, nextCursor)
            return next
          },
          { replace: true },
        )
      }}
    >
      {loading ? '加载中…' : '加载更多'}
    </Button>
  )
}
