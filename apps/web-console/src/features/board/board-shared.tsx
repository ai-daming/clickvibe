import { type QueryKey, skipToken, useQuery, useQueryClient } from '@tanstack/react-query'
import { RotateCw, SearchX, TriangleAlert } from 'lucide-react'
import { type ComponentType, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useNavigate, useSearchParams } from 'react-router'
import {
  BOARD_PAGE_LIMIT,
  type BoardEdge,
  type BoardEdgesQuery,
  type BoardList,
  fetchBoardEdges,
  fetchBoardPost,
} from '@/api/board'
import { DEFAULT_QUERY_RETRIES } from '@/api/query-client'
import { Button } from '@/components/ui/button'
import { type ApiFailure, asApiFailure, isRetryable, toSingleLine } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'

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
 * Replay prefix cutoff shared by the activity seam and the replay summaries.
 * Tri-state on purpose: `undefined` is the live view (no cutoff in effect),
 * `null` is the explicit before-first replay position (zero events, zero
 * counts, and no request), and a string is the current event_key, which the
 * edges read treats as an inclusive `through` cutoff.
 */
export type BoardReplayCutoff = string | null | undefined

/**
 * Public props of the replay/network components owned by the activity
 * worker (agreed via Lead): scope plus the shared navigation callbacks.
 * `repo` absent means all visible projects; `agent`/`peer` are opaque IDs.
 * `variant` picks which surface the slot mounts: `timeline` (the global,
 * personal and pair timeline/replay, also the default) or `network` (the
 * global contact network). `onCutoffChange` receives the mounted timeline's
 * replay cutoff so a host can replace live-only counters with prefix views;
 * it stays undefined while browsing live, `null` before the first event,
 * otherwise the inclusive event key.
 */
export interface BoardActivityViewProps extends BoardNav {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  variant?: 'timeline' | 'network' | undefined
  onCutoffChange?: ((cutoff: BoardReplayCutoff) => void) | undefined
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
  onCutoffChange,
}: {
  view?: ComponentType<BoardActivityViewProps> | undefined
  nav: BoardNav
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  label: string
  testId?: string
  variant?: 'timeline' | 'network' | undefined
  onCutoffChange?: ((cutoff: BoardReplayCutoff) => void) | undefined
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
        onCutoffChange={onCutoffChange}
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
 * Author text for the posts list (#534): the trusted display name when the
 * agent has one, otherwise the record's task label, otherwise a generic
 * unnamed placeholder. Filter matches and jumps keep using the agent id,
 * so agents rendered with the same text stay independent.
 */
export function boardPostAuthorName(agent: Pick<BoardIdentity, 'id' | 'name' | 'label'>): string {
  const trusted = boardTrustedName(agent)
  if (trusted !== '') return trusted
  const label = agent.label.trim()
  return label !== '' ? label : '未命名 Agent'
}

export function boardTrustedName(agent: Pick<BoardIdentity, 'id' | 'name'>): string {
  const name = agent.name.trim()
  return name !== '' && name !== agent.id ? name : ''
}

export function boardShortId(id: string): string {
  const trimmed = id.trim()
  if (trimmed === '') return ''
  const cut = trimmed.lastIndexOf(':')
  const local = (cut === -1 ? trimmed : trimmed.slice(cut + 1)).trim()
  const base = local !== '' ? local : trimmed
  return base.length > 12 ? `…${base.slice(-12)}` : base
}

export function boardAgentTitle(
  agent: Pick<BoardIdentity, 'id' | 'name' | 'label'>,
  options?: { numbered?: boolean | undefined },
): string {
  const trusted = boardTrustedName(agent)
  const label = agent.label.trim()
  const base = trusted !== '' ? trusted : label !== '' ? label : '未命名'
  if (options?.numbered === false || trusted !== '') return base
  const tail = boardShortId(agent.id)
  return base.endsWith(` · ${tail}`) ? base : `${base} · ${tail}`
}

export function boardDuplicateTitles(agents: ReadonlyArray<Pick<BoardIdentity, 'id' | 'name' | 'label'>>): Set<string> {
  const counts = new Map<string, number>()
  for (const agent of agents) {
    const title = boardAgentTitle(agent)
    counts.set(title, (counts.get(title) ?? 0) + 1)
  }
  return new Set([...counts].filter(([, count]) => count > 1).map(([title]) => title))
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

/** Shared by expand, detail and poster generation. Never load every list item's body. */
export function usePostDetail(id: number, repo: string | undefined, enabled = true) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  return useQuery({
    queryKey: ['board', 'post', id, repo ?? 'all'],
    queryFn: ready ? ({ signal }) => fetchBoardPost(id, repo, { signal }) : skipToken,
    enabled: ready && enabled,
    staleTime: 60_000,
    retry: boardReadRetry,
  })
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

/**
 * Bounded retry predicate for pure board reads: the app-wide policy from
 * api/query-client (network and 5xx-shaped failures retry a bounded number
 * of times; 4xx answers — including 401 and 4xx malformed bodies — are
 * final and surface immediately).
 */
export function boardReadRetry(failureCount: number, error: unknown): boolean {
  return isRetryable(asApiFailure(error)) && failureCount < DEFAULT_QUERY_RETRIES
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
 * The URL carries only the cursor boundary of the loaded range. A fresh
 * list (no cursor) loads exactly one page and keeps the traversable cursor
 * for load-more, so long lists never fetch eagerly. Restoring a cursor
 * re-walks pages from the first one, so native back returns to the exact
 * prior items even after drilling into a detail and coming back. Each page
 * is individually cached under its own key, so a re-walk reuses
 * already-fetched pages. Walking is explicitly bounded; if the bound is hit
 * before the target cursor, the next cursor is kept — the list pauses with
 * a marker instead of silently truncating or losing the rest.
 */
export interface BoardChainData<T> {
  items: T[]
  /** Cursor of the next unloaded page; undefined at the list end. */
  nextCursor: string | undefined
  total: number | undefined
  /** True when the explicit walk bound stopped before the target cursor. */
  reachedBound?: boolean
}

/** Explicit client-side page bound for one chain walk. */
export const BOARD_CHAIN_PAGE_BOUND = 50

/**
 * Pure chain walk over injectable page loads, so fresh-browse paging,
 * exact-boundary restores and the bound behaviour stay unit-testable
 * without React. A fresh list (no target cursor) fetches exactly the first
 * page; a restore walks up to the boundary the URL names; the bound keeps
 * the next cursor instead of discarding it.
 */
export async function walkBoardChainPages<T>(options: {
  targetCursor: string | undefined
  signal: AbortSignal
  /** Page loader; the hook passes the per-page query cache. */
  loadPage: (cursor: string) => Promise<BoardList<T>>
  pageBound?: number | undefined
}): Promise<BoardChainData<T>> {
  const bound = options.pageBound ?? BOARD_CHAIN_PAGE_BOUND
  if (options.targetCursor === undefined) {
    const list = await options.loadPage('')
    return { items: [...list.items], nextCursor: list.nextCursor, total: list.total }
  }
  let cursor = ''
  const items: T[] = []
  let total: number | undefined
  for (let walked = 0; walked < bound; walked += 1) {
    if (options.signal.aborted) throw options.signal.reason
    const list = await options.loadPage(cursor)
    items.push(...list.items)
    if (list.total !== undefined) total = list.total
    if (list.nextCursor === undefined || list.nextCursor === options.targetCursor) {
      return { items, nextCursor: list.nextCursor, total }
    }
    if (list.nextCursor === cursor) {
      // A cursor that hands back itself can only loop; treat it as the end
      // rather than spin. This is a loop bound, not silent truncation.
      return { items, nextCursor: undefined, total, reachedBound: true }
    }
    cursor = list.nextCursor
  }
  // Explicit client-side bound: keep the pages AND the next cursor so the
  // list stays traversable past the bound, and say so.
  return { items, nextCursor: cursor, total, reachedBound: true }
}

/**
 * Pure append of one fetched page to a chain aggregate. A page whose
 * next_cursor hands back the fetched cursor can only loop and ends the
 * list; continuing past a walk bound clears the marker.
 */
export function appendChainPage<T>(
  current: BoardChainData<T>,
  page: BoardList<T>,
  fetchedCursor: string,
): BoardChainData<T> {
  const loops = page.nextCursor !== undefined && page.nextCursor === fetchedCursor
  // Omitting reachedBound (exactOptionalPropertyTypes) clears the marker:
  // continuing past a bound is no longer a bound stop.
  const next: BoardChainData<T> = {
    items: [...current.items, ...page.items],
    nextCursor: loops ? undefined : page.nextCursor,
    total: page.total ?? current.total,
  }
  return next
}

/** Pure URL-param mutation for a settled load-more boundary (end removes it). */
export function applyChainBoundary(params: URLSearchParams, cursorParam: string, boundary: string | undefined): void {
  if (boundary === undefined) params.delete(cursorParam)
  else params.set(cursorParam, boundary)
}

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
  /** Appends the next page; resolves with the new boundary (undefined = end). */
  loadMore(): Promise<string | undefined>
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

  const target = targetCursor === '' ? undefined : targetCursor
  const aggregateKey = useMemo<QueryKey>(() => [...scopeKey, 'chain', target ?? 'end'], [scopeKey, target])

  const query = useQuery({
    queryKey: aggregateKey,
    enabled,
    staleTime: Number.POSITIVE_INFINITY,
    queryFn: async ({ signal }): Promise<BoardChainData<T>> =>
      walkBoardChainPages<T>({
        targetCursor: target,
        signal,
        loadPage: (cursor) =>
          queryClient.fetchQuery<BoardList<T>>({
            queryKey: [...scopeKey, 'page', cursor],
            queryFn: () => fetchPage(cursor, signal),
          }),
      }),
  })

  const loadMore = useCallback((): Promise<string | undefined> => {
    const current = queryClient.getQueryData<BoardChainData<T>>(aggregateKey)
    if (!current || current.nextCursor === undefined || isLoadingMore) {
      return Promise.resolve(current?.nextCursor)
    }
    const next = current.nextCursor
    setLoadingMore(true)
    setLoadError(null)
    return queryClient
      .fetchQuery<BoardList<T>>({
        queryKey: [...scopeKey, 'page', next],
        queryFn: ({ signal }) => fetchPage(next, signal),
      })
      .then((page) => {
        const appended = appendChainPage(current, page, next)
        queryClient.setQueryData<BoardChainData<T>>(aggregateKey, appended)
        // Pre-seed the boundary the URL is about to carry so the remount
        // renders the appended items from cache — no drop, no pending flash.
        const boundary = appended.nextCursor ?? 'end'
        if (boundary !== (target ?? 'end')) {
          queryClient.setQueryData<BoardChainData<T>>([...scopeKey, 'chain', boundary], appended)
        }
        return appended.nextCursor
      })
      .catch((cause: unknown) => {
        setLoadError(cause)
        // Reject so the URL keeps pointing at the loaded range; the inline
        // failure panel offers the retry.
        throw cause
      })
      .finally(() => {
        setLoadingMore(false)
      })
  }, [aggregateKey, fetchPage, isLoadingMore, queryClient, scopeKey, target])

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
 * records the new boundary cursor in the URL (replace) once the page is
 * appended, so the aggregate the URL points at always already holds the
 * visible items and native back restores the exact prior list state. When
 * the append ends the list, the cursor param is removed.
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
  /** Starts the append; resolves with the boundary to record (undefined = end). */
  onLoadMore: () => Promise<string | undefined>
  testId: string
}) {
  const [, setSearchParams] = useSearchParams()
  const mounted = useRef(true)
  useEffect(() => {
    mounted.current = true
    return () => {
      mounted.current = false
    }
  }, [])
  if (nextCursor === undefined) return null
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      disabled={loading}
      data-testid={testId}
      onClick={() => {
        void onLoadMore()
          .then((boundary) => {
            // A late resolution after navigating away must not rewrite the
            // URL of whatever view the reader has moved to.
            if (!mounted.current) return
            setSearchParams(
              (prev) => {
                const next = new URLSearchParams(prev)
                applyChainBoundary(next, cursorParam, boundary)
                return next
              },
              { replace: true },
            )
          })
          .catch(() => {
            // Load failure keeps the URL at the loaded range; the inline
            // failure panel offers the retry.
          })
      }}
    >
      {loading ? '加载中…' : '加载更多'}
    </Button>
  )
}

/**
 * Pure edges-read arguments for the replay prefix summary. `through` is the
 * cutoff event_key passed through untouched (the server treats it as
 * inclusive), the selected agent and peer are preserved, and peer only
 * rides along with agent per the wire contract — so the summary can never
 * widen its scope beyond the replayed prefix.
 */
export function replaySummaryEdgesQuery(options: {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  cutoff: BoardReplayCutoff
}): BoardEdgesQuery {
  const agent = options.agent !== undefined && options.agent !== '' ? options.agent : undefined
  const peer = agent !== undefined && options.peer !== undefined && options.peer !== '' ? options.peer : undefined
  return {
    repo: options.repo,
    agent,
    peer,
    through: options.cutoff ?? undefined,
    limit: BOARD_PAGE_LIMIT,
  }
}

/** Cache key for one replay prefix summary: scope plus the exact cutoff. */
export function replaySummaryKey(options: {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  cutoff: BoardReplayCutoff
}): QueryKey {
  return [
    'board',
    'edges',
    'replay',
    options.repo ?? 'all',
    options.agent ?? '',
    options.peer ?? '',
    options.cutoff === undefined ? 'live' : String(options.cutoff),
  ]
}

/** Sums one summary line from the loaded prefix edges. */
export function replaySummaryCounts(edges: Pick<BoardEdge, 'reads' | 'quotes'>[]): {
  reads: number
  quotes: number
} {
  let reads = 0
  let quotes = 0
  for (const edge of edges) {
    reads += edge.reads
    quotes += edge.quotes
  }
  return { reads, quotes }
}

const REPLAY_SUMMARY_HEADING = '回放关系（截至当前回放位置）'

/**
 * Compact prefix relation summary for replay: edges of the selected scope
 * through the replay cutoff, with reads and quotes kept distinct and the
 * selected agent/peer named. `undefined` renders the live view, `null`
 * (before the first event) renders zero without any request, and a string
 * queries `/edges?through=` inclusive. Every cutoff is its own cache entry,
 * so a changed or loading cutoff never keeps earlier — possibly future —
 * counters on screen.
 */
export function ReplayEdgeSummary({
  repo,
  agent,
  peer,
  cutoff,
  testId = 'board-replay-summary',
}: {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  cutoff: BoardReplayCutoff
  testId?: string
}) {
  const chain = useBoardChain<BoardEdge>({
    scopeKey: replaySummaryKey({ repo, agent, peer, cutoff }),
    targetCursor: undefined,
    enabled: cutoff !== null,
    fetchPage: (cursor, signal) => {
      if (cutoff === null) {
        return Promise.reject(new Error('replay prefix summary has no query before the first event'))
      }
      return fetchBoardEdges({ ...replaySummaryEdgesQuery({ repo, agent, peer, cutoff }), cursor }, { signal })
    },
  })

  if (cutoff === null) {
    return (
      <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3" data-testid={testId}>
        <h2 className="text-sm font-medium text-foreground">{REPLAY_SUMMARY_HEADING}</h2>
        <p className="text-xs text-muted-foreground" data-testid={`${testId}-zero`}>
          回放尚未开始 —— 0 条关系（读取 0 · 引用 0）。
        </p>
      </section>
    )
  }

  if (chain.isPending) {
    return (
      <section className="flex min-w-0 flex-col gap-2" data-testid={testId}>
        <h2 className="text-sm font-medium text-foreground">{REPLAY_SUMMARY_HEADING}</h2>
        <BoardLoadingPanel label="正在按回放位置统计关系…" testId={`${testId}-loading`} />
      </section>
    )
  }
  if (chain.error !== null) {
    return (
      <section className="flex min-w-0 flex-col gap-2" data-testid={testId}>
        <h2 className="text-sm font-medium text-foreground">{REPLAY_SUMMARY_HEADING}</h2>
        <BoardFailurePanel failure={chain.error} onRetry={chain.refetch} testId={`${testId}-error`} />
      </section>
    )
  }

  const items = chain.items
  const { reads, quotes } = replaySummaryCounts(items)
  const totalKnown = typeof chain.total === 'number'
  const links = totalKnown ? (chain.total as number) : items.length
  const partial = chain.hasMore && totalKnown && links > items.length
  const nameOf = (id: string) => {
    for (const edge of items) {
      if (edge.from.id === id) return boardDisplayName(edge.from)
      if (edge.to.id === id) return boardDisplayName(edge.to)
    }
    return id
  }
  const scopeLabel =
    agent !== undefined && agent !== '' && peer !== undefined && peer !== ''
      ? `${nameOf(agent)} ↔ ${nameOf(peer)}`
      : nameOf(agent ?? '')
  return (
    <section className="flex min-w-0 flex-col gap-2 rounded-lg border bg-card p-3" data-testid={testId}>
      <h2 className="text-sm font-medium text-foreground">{REPLAY_SUMMARY_HEADING}</h2>
      <p className="text-xs text-muted-foreground" data-testid={`${testId}-counts`}>
        到当前回放位置为止，{scopeLabel} 共 {links} 条关系（读取 {reads} · 引用 {quotes}）
        {partial ? `，已加载前 ${items.length} 条` : ''}。
      </p>
      {chain.hasMore && (
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={chain.isLoadingMore}
          data-testid={`${testId}-more`}
          onClick={() => {
            void chain.loadMore()
          }}
        >
          {chain.isLoadingMore ? '加载中…' : '加载更多关系'}
        </Button>
      )}
      {chain.reachedBound && (
        <p className="text-xs text-warning" data-testid={`${testId}-bound`}>
          已到单次统计上限，其余关系未计入。
        </p>
      )}
      {chain.loadError !== null && (
        <BoardFailurePanel
          failure={chain.loadError}
          onRetry={chain.loadMore}
          retrying={chain.isLoadingMore}
          testId={`${testId}-load-error`}
        />
      )}
    </section>
  )
}
