import type { ApiFailure } from '@/lib/api-error'
import { getJson } from '@/lib/http'

/**
 * Typed same-origin reads for the daemon's read-only board observation API.
 *
 * Contract: lead-briefs/board-contract.md for issue #484 (wire shapes are the
 * single source of truth; the Daemon Store/API workers own the server side).
 *
 * Invariants:
 * - Control prefix `/api/v1/board/observe` only; absolute paths so the same
 *   bundle works behind any origin. Transport is the console session cookie
 *   via `lib/http` (credentials: 'same-origin', no Authorization header).
 *   Never Agent endpoints, credentials, or any write.
 * - Wire lists are `{items, next_cursor?, total?}` envelopes; Go nil slices
 *   marshal as null and are normalized to `[]`. Detail resources are plain
 *   JSON objects, not envelopes.
 * - Cursors are opaque strings passed through untouched; timestamps are
 *   RFC3339 strings never re-sorted or used to rebuild a cursor client-side.
 * - Every payload is validated before use; a shape violation fails loudly as
 *   a bounded `malformed` failure instead of rendering invented data.
 * - Reads are bounded: one overall deadline shared by headers and body, and
 *   callers pass an abort signal so superseded scopes cancel in flight.
 */

export const BOARD_OBSERVE_PATH = '/api/v1/board/observe'

/** One overall budget for a board observation GET. */
export const BOARD_TIMEOUT_MS = 15_000

/** Page size used for every board list read (contract default 30, max 100). */
export const BOARD_PAGE_LIMIT = 30

export type BoardEventKind = 'post' | 'read' | 'quote'
export type BoardEdgeKind = 'read' | 'quote'
export type BoardDirection = 'in' | 'out'
export type BoardEventDirection = 'own' | 'incoming'
export type BoardSortOrder = 'asc' | 'desc'
export type BoardPostSort = 'newest' | 'oldest' | 'readers'
export type BoardPostEventKind = 'before' | 'readers' | 'quotes'

/**
 * A trusted agent identity on the wire. `id` is opaque and includes its
 * trusted namespace (never matched by name or label). `issue` is the issue
 * number when the identity is tied to one, otherwise null (absent on the
 * wire also means null). `label` is a historical task tag, not an identity.
 */
export interface AgentRef {
  id: string
  name: string
  role: string
  repo: string
  issue: number | null
  task_id: string
  label: string
}

/** Agent directory/snapshot row: identity plus the three aggregate counts. */
export interface BoardAgent extends AgentRef {
  posts: number
  reads: number
  quotes: number
}

/** Directed relationship row (reader->author for reads; quoting author->source author for quotes). */
export interface BoardEdge {
  from: AgentRef
  to: AgentRef
  reads: number
  distinct_posts: number
  returned_posts: number
  quotes: number
}

/** Post reference without a body (events and read details). */
export interface BoardPostRef {
  id: number
  author: AgentRef
  published_at: string
}

/** One board timeline event. `post` is set for post/quote events, `target` for the quoted source of a quote. */
export interface BoardEvent {
  event_key: string
  kind: BoardEventKind
  /** RFC3339 with full precision; display only — never re-sorted client-side. */
  at: string
  actor: AgentRef
  post?: BoardPostRef
  read_id?: number
  /** Posts actually returned by the read, in the original position order. */
  returned_posts: BoardPostRef[]
  target?: BoardPostRef
}

/** Post row. List bodies are bounded previews; detail carries the full body. */
export interface BoardPost {
  id: number
  author: AgentRef
  published_at: string
  body: string
  readers: number
  /** True when `body` is a bounded preview, not the full text. */
  body_truncated: boolean
}

/** Normalized list envelope. */
export interface BoardList<T> {
  items: T[]
  /** Opaque cursor for the next page; absent/empty means end of list. */
  nextCursor: string | undefined
  /** Optional server total; required by the contract on events. */
  total: number | undefined
}

function malformed(message: string, status = 200): ApiFailure {
  return { kind: 'malformed', status, message }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isString(value: unknown): value is string {
  return typeof value === 'string'
}

function isInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value)
}

function isCount(value: unknown): value is number {
  return isInteger(value) && value >= 0
}

function readString(row: Record<string, unknown>, field: string): string {
  const value = row[field]
  if (!isString(value)) throw malformed(`Expected string ${field}.`)
  return value
}

function readNonEmptyString(row: Record<string, unknown>, field: string): string {
  const value = readString(row, field)
  if (value === '') throw malformed(`Expected non-empty ${field}.`)
  return value
}

function readCount(row: Record<string, unknown>, field: string): number {
  const value = row[field]
  if (!isCount(value)) throw malformed(`Expected non-negative integer ${field}.`)
  return value
}

/** Issue number: integer when present, null/absent means none. */
function readIssueRef(row: Record<string, unknown>): number | null {
  const value = row.issue
  if (value === undefined || value === null) return null
  if (isInteger(value) && value > 0) return value
  throw malformed('Expected a positive integer issue or null.')
}

function readPostId(row: Record<string, unknown>, field: string): number {
  const value = row[field]
  if (!(isInteger(value) && value > 0)) throw malformed(`Expected positive integer ${field}.`)
  return value
}

function parseAgentRef(value: unknown, what: string): AgentRef {
  if (!isRecord(value)) throw malformed(`Expected an ${what} object.`)
  return {
    id: readNonEmptyString(value, 'id'),
    name: readString(value, 'name'),
    role: readString(value, 'role'),
    repo: readString(value, 'repo'),
    issue: readIssueRef(value),
    task_id: readString(value, 'task_id'),
    label: readString(value, 'label'),
  }
}

function parseBoardAgent(value: unknown): BoardAgent {
  if (!isRecord(value)) throw malformed('Expected an agent object.')
  return {
    ...parseAgentRef(value, 'agent'),
    posts: readCount(value, 'posts'),
    reads: readCount(value, 'reads'),
    quotes: readCount(value, 'quotes'),
  }
}

function parsePostRef(value: unknown, what: string): BoardPostRef {
  if (!isRecord(value)) throw malformed(`Expected a ${what} object.`)
  return {
    id: readPostId(value, 'id'),
    author: parseAgentRef(value.author, 'author'),
    published_at: readNonEmptyString(value, 'published_at'),
  }
}

function parseBoardPost(value: unknown): BoardPost {
  if (!isRecord(value)) throw malformed('Expected a post object.')
  const truncated = value.body_truncated
  if (truncated !== undefined && typeof truncated !== 'boolean') throw malformed('Expected boolean body_truncated.')
  return {
    id: readPostId(value, 'id'),
    author: parseAgentRef(value.author, 'author'),
    published_at: readNonEmptyString(value, 'published_at'),
    body: readString(value, 'body'),
    readers: readCount(value, 'readers'),
    body_truncated: truncated === true,
  }
}

function parseBoardEdge(value: unknown): BoardEdge {
  if (!isRecord(value)) throw malformed('Expected an edge object.')
  return {
    from: parseAgentRef(value.from, 'from'),
    to: parseAgentRef(value.to, 'to'),
    reads: readCount(value, 'reads'),
    distinct_posts: readCount(value, 'distinct_posts'),
    returned_posts: readCount(value, 'returned_posts'),
    quotes: readCount(value, 'quotes'),
  }
}

function parseEventKind(value: unknown): BoardEventKind {
  if (value === 'post' || value === 'read' || value === 'quote') return value
  throw malformed('Expected event kind post, read, or quote.')
}

function parseBoardEvent(value: unknown): BoardEvent {
  if (!isRecord(value)) throw malformed('Expected an event object.')
  const rawReturned = value.returned_posts ?? []
  if (!Array.isArray(rawReturned)) throw malformed('Expected an array returned_posts.')
  const readId = value.read_id
  if (readId !== undefined && readId !== null && !isInteger(readId)) throw malformed('Expected integer read_id.')
  const event: BoardEvent = {
    event_key: readNonEmptyString(value, 'event_key'),
    kind: parseEventKind(value.kind),
    at: readNonEmptyString(value, 'at'),
    actor: parseAgentRef(value.actor, 'actor'),
    returned_posts: rawReturned.map((row) => parsePostRef(row, 'returned post')),
  }
  if (value.post !== undefined && value.post !== null) event.post = parsePostRef(value.post, 'post')
  if (readId !== undefined && readId !== null) event.read_id = readId
  if (value.target !== undefined && value.target !== null) event.target = parsePostRef(value.target, 'target')
  return event
}

/**
 * Normalize a wire list envelope. Accepts `{items, next_cursor?, total?}`;
 * Go nil slices arrive as null and become `[]`. An unknown shape fails as
 * malformed rather than silently truncating.
 */
function parseList<T>(data: unknown, parseItem: (row: unknown) => T, what: string): BoardList<T> {
  if (!isRecord(data)) throw malformed(`Expected a ${what} list envelope.`)
  // Go nil slices marshal as null; the contract normalizes them to [].
  const rawItems = data.items ?? []
  if (!Array.isArray(rawItems)) throw malformed(`Expected an items array in the ${what} list.`)
  const nextCursor = data.next_cursor
  if (nextCursor !== undefined && nextCursor !== null && !isString(nextCursor)) {
    throw malformed(`Expected string next_cursor in the ${what} list.`)
  }
  const total = data.total
  if (total !== undefined && total !== null && !isCount(total)) {
    throw malformed(`Expected non-negative integer total in the ${what} list.`)
  }
  return {
    items: rawItems.map(parseItem),
    nextCursor: isString(nextCursor) && nextCursor !== '' ? nextCursor : undefined,
    total: isCount(total) ? total : undefined,
  }
}

/** Query parameters for one board list read; empty values are omitted. */
export interface BoardQuery {
  repo?: string | undefined
  cursor?: string | undefined
  limit?: number | undefined
}

interface BoardReadOptions {
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
  /** Credential material to redact from surfaced diagnostics. */
  secrets?: readonly string[] | undefined
}

async function boardGet(path: string, options: BoardReadOptions): Promise<unknown> {
  return getJson<unknown>({
    path,
    fetchImpl: options.fetchImpl,
    signal: options.signal,
    timeoutMs: BOARD_TIMEOUT_MS,
    secrets: options.secrets,
  })
}

/** Visible repos that have board activity, as repo name strings. */
export async function fetchBoardProjects(options: BoardReadOptions = {}): Promise<string[]> {
  const data = await boardGet(`${BOARD_OBSERVE_PATH}/projects`, options)
  // The projects read is a plain string array; tolerate an envelope for
  // forward compatibility but never invent repo names.
  const rows = isRecord(data) && Array.isArray(data.items) ? data.items : data
  if (!Array.isArray(rows)) throw malformed('Expected a project name list.')
  return rows.map((row) => {
    if (!isString(row) || row === '') throw malformed('Expected repo name strings in the project list.')
    return row
  })
}

export interface BoardAgentsQuery extends BoardQuery {
  /** Free-text agent search (server-side). */
  q?: string | undefined
}

export function boardAgentsPath({ repo, q, cursor, limit }: BoardAgentsQuery): string {
  const path = `${BOARD_OBSERVE_PATH}/agents`
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  if (q) params.set('q', q)
  if (cursor) params.set('cursor', cursor)
  params.set('limit', String(limit ?? BOARD_PAGE_LIMIT))
  return `${path}?${params.toString()}`
}

export async function fetchBoardAgents(
  query: BoardAgentsQuery,
  options: BoardReadOptions = {},
): Promise<BoardList<BoardAgent>> {
  const data = await boardGet(boardAgentsPath(query), options)
  return parseList(data, parseBoardAgent, 'agents')
}

export function boardAgentPath(id: string, repo?: string | undefined): string {
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  const qs = params.toString()
  return `${BOARD_OBSERVE_PATH}/agents/${encodeURIComponent(id)}${qs === '' ? '' : `?${qs}`}`
}

/** One agent detail (also reachable when involved via a selected-project contact). */
export async function fetchBoardAgent(
  id: string,
  repo: string | undefined,
  options: BoardReadOptions = {},
): Promise<BoardAgent> {
  const data = await boardGet(boardAgentPath(id, repo), options)
  return parseBoardAgent(data)
}

export interface BoardEdgesQuery extends BoardQuery {
  agent?: string | undefined
  /** Requires agent; pair scope for replay (confirmed by Lead/Store). */
  peer?: string | undefined
  kind?: BoardEdgeKind | undefined
  /** `in` = edges into the agent, `out` = edges out of it; server default combines. */
  direction?: BoardDirection | undefined
  /** Inclusive event cutoff for replay; absent means current totals. */
  through?: string | undefined
}

export function boardEdgesPath({
  repo,
  agent,
  peer,
  kind,
  direction,
  through,
  cursor,
  limit,
}: BoardEdgesQuery): string {
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  if (agent) params.set('agent', agent)
  if (peer) params.set('peer', peer)
  if (kind) params.set('kind', kind)
  if (direction) params.set('direction', direction)
  if (through) params.set('through', through)
  if (cursor) params.set('cursor', cursor)
  params.set('limit', String(limit ?? BOARD_PAGE_LIMIT))
  return `${BOARD_OBSERVE_PATH}/edges?${params.toString()}`
}

export async function fetchBoardEdges(
  query: BoardEdgesQuery,
  options: BoardReadOptions = {},
): Promise<BoardList<BoardEdge>> {
  const data = await boardGet(boardEdgesPath(query), options)
  return parseList(data, parseBoardEdge, 'edges')
}

export interface BoardEventsQuery extends BoardQuery {
  agent?: string | undefined
  /** Requires agent. */
  peer?: string | undefined
  kind?: BoardEventKind | undefined
  direction?: BoardEventDirection | undefined
  sort?: BoardSortOrder | undefined
}

export function boardEventsPath({ repo, agent, peer, kind, direction, sort, cursor, limit }: BoardEventsQuery): string {
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  if (agent) params.set('agent', agent)
  if (peer) params.set('peer', peer)
  if (kind) params.set('kind', kind)
  if (direction) params.set('direction', direction)
  if (sort) params.set('sort', sort)
  if (cursor) params.set('cursor', cursor)
  params.set('limit', String(limit ?? BOARD_PAGE_LIMIT))
  return `${BOARD_OBSERVE_PATH}/events?${params.toString()}`
}

export async function fetchBoardEvents(
  query: BoardEventsQuery,
  options: BoardReadOptions = {},
): Promise<BoardList<BoardEvent>> {
  const data = await boardGet(boardEventsPath(query), options)
  return parseList(data, parseBoardEvent, 'events')
}

export function boardReadPath(id: number): string {
  return `${BOARD_OBSERVE_PATH}/reads/${id}`
}

/**
 * One read event with every visible returned post in the original position
 * order (no selected-project filter on the server side).
 */
export async function fetchBoardRead(id: number, options: BoardReadOptions = {}): Promise<BoardEvent> {
  const data = await boardGet(boardReadPath(id), options)
  return parseBoardEvent(data)
}

export interface BoardPostsQuery extends BoardQuery {
  agent?: string | undefined
  q?: string | undefined
  sort?: BoardPostSort | undefined
}

export function boardPostsPath({ repo, agent, q, sort, cursor, limit }: BoardPostsQuery): string {
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  if (agent) params.set('agent', agent)
  if (q) params.set('q', q)
  if (sort) params.set('sort', sort)
  if (cursor) params.set('cursor', cursor)
  params.set('limit', String(limit ?? BOARD_PAGE_LIMIT))
  return `${BOARD_OBSERVE_PATH}/posts?${params.toString()}`
}

export async function fetchBoardPosts(
  query: BoardPostsQuery,
  options: BoardReadOptions = {},
): Promise<BoardList<BoardPost>> {
  const data = await boardGet(boardPostsPath(query), options)
  return parseList(data, parseBoardPost, 'posts')
}

export function boardPostPath(id: number, repo?: string | undefined): string {
  const params = new URLSearchParams()
  if (repo) params.set('repo', repo)
  const qs = params.toString()
  return `${BOARD_OBSERVE_PATH}/posts/${id}${qs === '' ? '' : `?${qs}`}`
}

/** Full post body (a visible cross-project post reached from a relationship still loads). */
export async function fetchBoardPost(
  id: number,
  repo: string | undefined,
  options: BoardReadOptions = {},
): Promise<BoardPost> {
  const data = await boardGet(boardPostPath(id, repo), options)
  return parseBoardPost(data)
}

export interface BoardPostEventsQuery extends BoardQuery {
  kind: BoardPostEventKind
  /** Optional server order for time-ordered browsing (asc|desc). */
  sort?: BoardSortOrder | undefined
}

export function boardPostEventsPath(id: number, { repo, kind, sort, cursor, limit }: BoardPostEventsQuery): string {
  if (kind !== 'before' && kind !== 'readers' && kind !== 'quotes') {
    throw new Error('Post event traces require kind before, readers, or quotes.')
  }
  const params = new URLSearchParams()
  params.set('kind', kind)
  if (repo) params.set('repo', repo)
  if (sort) params.set('sort', sort)
  if (cursor) params.set('cursor', cursor)
  params.set('limit', String(limit ?? BOARD_PAGE_LIMIT))
  return `${BOARD_OBSERVE_PATH}/posts/${id}/events?${params.toString()}`
}

export async function fetchBoardPostEvents(
  id: number,
  query: BoardPostEventsQuery,
  options: BoardReadOptions = {},
): Promise<BoardList<BoardEvent>> {
  const data = await boardGet(boardPostEventsPath(id, query), options)
  return parseList(data, parseBoardEvent, 'post events')
}

/**
 * Data source for the replay/network components (activity worker brief):
 * `dataSource.fetchEvents(query, signal)` / `dataSource.fetchEdges(query, signal)`
 * over the shared envelope and wire types. An integration Worker mounts
 * BoardActivity/BoardNetwork with `createBoardDataSource()` — no adaptation
 * beyond this one call — and every read stays a bounded same-origin GET.
 */
export interface BoardObservationDataSource {
  fetchEvents(query: BoardEventsQuery, signal?: AbortSignal | undefined): Promise<BoardList<BoardEvent>>
  fetchEdges(query: BoardEdgesQuery, signal?: AbortSignal | undefined): Promise<BoardList<BoardEdge>>
}

export function createBoardDataSource(options: BoardReadOptions = {}): BoardObservationDataSource {
  return {
    fetchEvents: (query, signal) => fetchBoardEvents(query, { ...options, signal }),
    fetchEdges: (query, signal) => fetchBoardEdges(query, { ...options, signal }),
  }
}
