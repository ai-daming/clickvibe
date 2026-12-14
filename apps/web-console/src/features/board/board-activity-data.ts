/**
 * Wire contract for the read-only board observation API (`/api/v1/board/observe/...`).
 *
 * These types describe the shared Lead-coordinated contract; the actual HTTP
 * adapter is injected as `dataSource` so this feature never imports another
 * module's fetcher and compiles standalone. Timestamps stay RFC3339 strings:
 * ordering is always the server's stable event order, never a JS Date.
 */

/** Trusted agent identity; `id` is opaque and already carries its namespace. */
export interface BoardAgentRef {
  id: string
  name: string
  role: string
  repo: string
  issue: string
  task_id: string
  label: string
}

export interface BoardPostRef {
  id: number
  author: BoardAgentRef
  published_at: string
}

export type BoardEventKind = 'post' | 'read' | 'quote'

export interface BoardEvent {
  /** Stable, opaque server-order key; also the replay `through` cutoff. */
  event_key: string
  kind: BoardEventKind
  /** RFC3339 with full precision; display-only, never re-sorted locally. */
  at: string
  actor: BoardAgentRef
  /** The new post for `post` and `quote` events. */
  post?: BoardPostRef | undefined
  /** Present for `read` events; one read event per actual read. */
  read_id?: number | undefined
  /** Visible links actually returned, in original position order. */
  returned_posts: BoardPostRef[]
  /** The quoted source post for `quote` events. */
  target?: BoardPostRef | undefined
}

export interface BoardEventPage {
  items: BoardEvent[]
  next_cursor?: string | undefined
  /** Server total for the current scope; required for replay. */
  total: number
}

export type BoardEventSort = 'asc' | 'desc'
export type BoardEventDirection = 'own' | 'incoming'

export interface BoardEventQuery {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  kind?: BoardEventKind | undefined
  direction?: BoardEventDirection | undefined
  sort: BoardEventSort
  cursor?: string | undefined
  limit?: number | undefined
}

export type FetchBoardEvents = (query: BoardEventQuery, signal: AbortSignal) => Promise<BoardEventPage>

export type BoardEdgeKind = 'read' | 'quote'

export interface BoardEdge {
  from: BoardAgentRef
  to: BoardAgentRef
  reads: number
  distinct_posts: number
  returned_posts: number
  quotes: number
}

export interface BoardEdgePage {
  items: BoardEdge[]
  next_cursor?: string | undefined
  total?: number | undefined
}

export interface BoardEdgeQuery {
  repo?: string | undefined
  agent?: string | undefined
  /** Pair scope alongside agent; keeps only the two agents' own edges. */
  peer?: string | undefined
  kind?: BoardEdgeKind | undefined
  direction?: 'in' | 'out' | undefined
  cursor?: string | undefined
  limit?: number | undefined
  /** Inclusive Event.event_key cutoff; later events stay out of the counts. */
  through?: string | undefined
}

export type FetchBoardEdges = (query: BoardEdgeQuery, signal: AbortSignal) => Promise<BoardEdgePage>

/** Injected read adapter; each component uses only what it renders. */
export interface BoardDataSource {
  fetchEvents: FetchBoardEvents
  fetchEdges: FetchBoardEdges
}

/**
 * Navigation callbacks the page wires to its URL store. `from`/`to` are
 * opaque agent ids in pair direction order (actor → counterpart).
 */
export interface BoardActivityCallbacks {
  openPost: (id: number) => void
  openAgent: (id: string) => void
  openRead: (id: number) => void
  openPair: (from: string, to: string) => void
}

/** Timeline scope; `peer` requires `agent`, per the wire contract. */
export type BoardActivityScope =
  | { view: 'global' }
  | { view: 'personal'; agent: string }
  | { view: 'pair'; agent: string; peer: string }

export function scopeFor(agent: string | undefined, peer: string | undefined): BoardActivityScope {
  if (agent !== undefined && agent !== '' && peer !== undefined && peer !== '') {
    return { view: 'pair', agent, peer }
  }
  if (agent !== undefined && agent !== '') return { view: 'personal', agent }
  return { view: 'global' }
}

/** Events query for one scope; `sort` stays explicit at every call site. */
export function eventQueryForScope(
  scope: BoardActivityScope,
  options: {
    sort: BoardEventSort
    kind?: BoardEventKind | undefined
    direction?: BoardEventDirection | undefined
    cursor?: string | undefined
    limit?: number | undefined
    repo?: string | undefined
  },
): BoardEventQuery {
  const query: BoardEventQuery = { sort: options.sort, limit: options.limit, repo: options.repo }
  if (scope.view === 'personal') query.agent = scope.agent
  if (scope.view === 'pair') {
    query.agent = scope.agent
    query.peer = scope.peer
  }
  if (options.kind !== undefined) query.kind = options.kind
  if (scope.view === 'personal' && options.direction !== undefined) query.direction = options.direction
  if (options.cursor !== undefined) query.cursor = options.cursor
  return query
}

/** Cache/guard key for one exact scope + filter combination. */
export function scopeKeyFor(
  scope: BoardActivityScope,
  options: {
    repo?: string | undefined
    kind?: BoardEventKind | 'all' | undefined
    direction?: BoardEventDirection | 'all' | undefined
  } = {},
): string {
  const parts = [options.repo ?? '', scope.view]
  if (scope.view !== 'global') parts.push(scope.agent)
  if (scope.view === 'pair') parts.push(scope.peer)
  parts.push(
    options.kind === undefined || options.kind === 'all' ? 'all' : options.kind,
    scope.view === 'personal' ? (options.direction ?? 'all') : '-',
  )
  return parts.join('|')
}

/**
 * Serializes a query for the observe endpoint. Only defined values go on
 * the wire; the cursor is opaque and passes through untouched.
 */
export function observeSearchParams(query: BoardEventQuery | BoardEdgeQuery): URLSearchParams {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(query)) {
    if (value === undefined || value === '') continue
    params.set(key, String(value))
  }
  return params
}

/** Server totals render as a bounded string; `-1`/unknown becomes `–`. */
export function formatTotal(total: number | undefined): string {
  return total === undefined || total < 0 ? '–' : String(total)
}

/**
 * Pure textual RFC3339 rendering (`2026-02-10T10:30:00.123Z` →
 * `2026-02-10 10:30:00`): deterministic across server and browser, and
 * never a Date parse of event order.
 */
export function formatEventTime(at: string): string {
  const match = at.match(/^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})/)
  if (match === null) return at
  return `${match[1]} ${match[2]}`
}

/** Go nil slices marshal as null; normalize to an empty array. */
export function returnedPostsOf(event: BoardEvent): BoardPostRef[] {
  return Array.isArray(event.returned_posts) ? event.returned_posts : []
}

/** Short human label for an agent: verified name when present, else the id. */
export function agentDisplayName(agent: BoardAgentRef): string {
  return agent.name !== '' ? agent.name : agent.id
}
