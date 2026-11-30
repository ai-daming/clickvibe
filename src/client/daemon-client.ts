/**
 * Same-origin client transport for the multi-node daemon host (#193).
 * Independent of host/server imports: talks only to /clickvibe/api/* routes.
 * Node tokens never reach the browser — all upstream auth stays server-side.
 */

import type {
  DaemonPrReviewEvidence,
  DaemonPullRequest,
  DaemonReviewFinding,
  DaemonReviewReport,
  DaemonReviewStatus,
  DaemonTaskReview,
} from './daemon-review-types'

export type {
  DaemonPrReviewEvidence,
  DaemonPullRequest,
  DaemonReviewFinding,
  DaemonReviewReport,
  DaemonReviewStatus,
  DaemonTaskReview,
}

const API = '/clickvibe/api'

export interface DaemonIssueRef {
  owner: string
  repo: string
  number: number
  url?: string
  title?: string
}

export interface DaemonTimelineEntry {
  phase: string
  event: string
  ts: string
  /** Runtime-supplied detail beyond the minimal schema (#189 serialize). */
  detail?: string
}

export interface DaemonSpecInfo {
  revision: number
  diff_ref?: string
}

export interface DaemonQuestion {
  question_id: string
  question: string
}

export interface DaemonWaveProgress {
  wave: number
  turn: number
  file?: string
  bash?: string
  tokens: { input: number; output: number; cache?: number }
}

export interface DaemonWaitInfo {
  reason: 'spec_question' | 'human_decision' | 'dependency' | 'reconcile'
  since: string
}

export interface DaemonDependencyInfo {
  depends_on: string[]
}

export type DaemonTaskAction = 'resume' | 'resolve_unmerged' | 'approve_merge' | 'cancel' | 'retry_discovery'
export type DaemonAvailableAction = DaemonTaskAction | 'steer' | 'reply'

/** Wire shape per daemon contract; `global_task_id` is the UI identity. */
export interface DaemonTask {
  node_id: string
  local_id: string
  global_task_id: string
  repo: string
  channel?: string
  dsh_session_id?: string
  status: string
  action?: DaemonTaskAction | null
  phase?: string | null
  timeline?: DaemonTimelineEntry[]
  spec?: DaemonSpecInfo | null
  question?: DaemonQuestion | null
  block_reason?: string | null
  wave_progress?: DaemonWaveProgress | null
  issue?: DaemonIssueRef | null
  parent_issue?: DaemonIssueRef | null
  pr?: DaemonPullRequest | null
  /** 任务级审查历史（#198）；仅任务详情返回，离线保留只读。 */
  review?: DaemonTaskReview | null
  wait?: DaemonWaitInfo | null
  dependency?: DaemonDependencyInfo | null
  merge_policy?: string | null
  available_actions?: DaemonAvailableAction[]
  revision?: number
  updated_at?: string
}

/** Collecting intake summary inside GET /tasks snapshots (board discovery). */
export interface DaemonIntakeSummary {
  id: string
  channel?: string
  dsh_session_id?: string
  repo: string
  status: string
  message_count?: number
  created_at: string
}

/** Per-task attention summary inside GET /tasks snapshots. */
export interface DaemonAttentionSummary {
  task: string
  level: 'awaiting_reply' | 'blocked' | 'reconcile' | 'ready_to_merge'
  reason: string
  since: string
}

export interface DaemonNodeSnapshot {
  node_id: string
  name?: string
  /** Current node base_url; changed endpoints for the same id force SSE replacement. */
  endpoint?: string
  ok: boolean
  error?: string
  node_info?: {
    node_id: string
    version?: string
    healthy: boolean
    slots?: { used: number; capacity: number }
    repos: string[]
    backends?: Array<{ name: string; models: string[]; available: boolean }>
  }
  tasks?: DaemonTask[]
  intakes?: DaemonIntakeSummary[]
  attention?: DaemonAttentionSummary[]
  next_cursor?: string | null
  snapshot_revision?: number
  stream_cursor?: string
  incomplete?: boolean
}

export interface DaemonSnapshot {
  nodes: DaemonNodeSnapshot[]
  stream_cursors: Record<string, string>
  generated_at: string
}

export interface LegacyWishSummary {
  wish_id: string
  title: string
  status: string
  github_ref?: string
  updated_at: string
  potentially_in_flight: boolean
  running_stages: Array<{ id: string; stage: string; started_at: string }>
  integrity_warning?: boolean
}

export interface LegacyWishDetailData extends LegacyWishSummary {
  workspace: string
  pack_id: string
  created_at: string
  events: Array<{ seq: number; type: string; created_at: string }>
  runs: Array<{ id: string; stage: string; status: string; started_at: string; finished_at?: string }>
}

export class DaemonApiError extends Error {
  status: number
  code: string

  constructor(status: number, code: string, message: string) {
    super(message)
    this.name = 'DaemonApiError'
    this.status = status
    this.code = code
  }
}

const IDEMPOTENCY_KEY_PATTERN = /^[\w.-]{1,128}$/

export async function daemonFetch<T>(
  path: string,
  init?: RequestInit,
  onResponseHeaders?: (status: number, getHeader: (name: string) => string | null) => void,
): Promise<T> {
  const res = await fetch(`${API}${path}`, init)
  onResponseHeaders?.(res.status, (name) => res.headers.get(name))
  let data: unknown
  try {
    data = await res.json()
  } catch {
    throw new DaemonApiError(res.status, 'bad_response', `服务返回了无法解析的响应 (${res.status})`)
  }
  if (!res.ok) {
    const err = (data as { error?: { code?: string; message?: string } })?.error
    throw new DaemonApiError(res.status, err?.code ?? 'request_failed', err?.message ?? `请求失败 (${res.status})`)
  }
  return data as T
}

export async function apiDaemonSnapshot(signal?: AbortSignal): Promise<DaemonSnapshot> {
  return daemonFetch<DaemonSnapshot>('/daemon/snapshot', { signal })
}

/** Full contract Task (timeline, pr, question…) for the process view. */
export type DaemonTaskDetail = DaemonTask

/** task_get via the validated op route; host picks the node by global id prefix. */
export function apiDaemonTaskGet(
  task: Pick<DaemonTask, 'global_task_id' | 'node_id' | 'local_id' | 'repo'>,
): Promise<DaemonTaskDetail> {
  return daemonRequestOp<DaemonTaskDetail>('task_get', {
    global_task_id: task.global_task_id,
    owner: task.repo.split('/')[0],
    repo: task.repo.split('/')[1],
  })
}

export interface DaemonActionResult {
  task: string
  action: string
  accepted: boolean
  /** true = 外部侧（GitHub）结果未知，待对账；经 SSE task.updated 收终态。 */
  reconcile?: boolean
}

/** Explicit action (resume/resolve_unmerged/approve_merge/cancel/retry_discovery). */
export function apiDaemonTaskAction(
  task: Pick<DaemonTask, 'global_task_id' | 'node_id' | 'local_id' | 'repo'>,
  action: DaemonTaskAction,
  options?: { note?: string; idempotencyKey?: string },
): Promise<DaemonActionResult> {
  const payload: Record<string, unknown> = options?.note ? { note: options.note } : {}
  return daemonRequestOp<DaemonActionResult>(
    'task_action',
    {
      global_task_id: task.global_task_id,
      owner: task.repo.split('/')[0],
      repo: task.repo.split('/')[1],
      action,
      payload,
    },
    { idempotencyKey: options?.idempotencyKey },
  )
}

/** Reply to a pending spec question (#195 entrypoint). question_id is the upstream typed-digit string. */
export function apiDaemonTaskReply(
  task: Pick<DaemonTask, 'global_task_id' | 'node_id' | 'local_id' | 'repo'>,
  reply: { question_id: string; answer: string; specRevision?: number },
  options?: { idempotencyKey?: string },
): Promise<DaemonActionResult> {
  // Optional CAS: refers to the raw contract SPEC revision (task.spec.revision),
  // not the outer observation revision (see daemon/pipeline/api/actions.py).
  const payload: Record<string, unknown> = { question_id: reply.question_id, answer: reply.answer }
  if (reply.specRevision !== undefined) payload.revision = reply.specRevision
  return daemonRequestOp<DaemonActionResult>(
    'task_reply',
    {
      global_task_id: task.global_task_id,
      owner: task.repo.split('/')[0],
      repo: task.repo.split('/')[1],
      payload,
    },
    { idempotencyKey: options?.idempotencyKey },
  )
}

export async function apiLegacyWishes(): Promise<{ wishes: LegacyWishSummary[] }> {
  const data = await daemonFetch<{ wishes?: LegacyWishSummary[] }>('/legacy/wishes')
  return { wishes: data.wishes ?? [] }
}

export async function apiLegacyWishDetail(wishId: string): Promise<LegacyWishDetailData> {
  const data = await daemonFetch<{ wishes: LegacyWishDetailData[] }>(
    `/legacy/wishes/detail?wish_id=${encodeURIComponent(wishId)}`,
  )
  return data.wishes[0]
}

/**
 * Typed op-based request helper for later phases (#194 actions/timeline,
 * #195 conversation, #196 node management). Ops are validated host-side;
 * see src/host/daemon-http.ts for the allowlist. Idempotency keys go via the
 * standard header and must match the host-side key format.
 */
export async function daemonRequestOp<T = unknown>(
  op: string,
  fields: Record<string, unknown>,
  options?: { idempotencyKey?: string },
): Promise<T> {
  const headers: Record<string, string> = { 'content-type': 'application/json' }
  if (options?.idempotencyKey !== undefined) {
    if (!IDEMPOTENCY_KEY_PATTERN.test(options.idempotencyKey)) {
      throw new Error('idempotencyKey contains invalid characters')
    }
    headers['idempotency-key'] = options.idempotencyKey
  }
  return daemonFetch<T>('/daemon/request', {
    method: 'POST',
    headers,
    body: JSON.stringify({ op, ...fields }),
  })
}

// ---------------------------------------------------------------------------
// Watcher: snapshot → per-node SSE (own stream_cursor) → coalesced refresh
// ---------------------------------------------------------------------------

export interface EventSourceLike {
  addEventListener(type: string, listener: (ev: MessageEvent) => void): void
  close(): void
}

export interface DaemonWatcherOptions {
  fetchSnapshot: (signal: AbortSignal) => Promise<DaemonSnapshot>
  /** Test seam: default opens the same-origin /daemon/events route. */
  createEventSource?: (nodeId: string, afterCursor: string) => EventSourceLike
  /** Re-probe cadence for initially offline nodes (ms). */
  offlineReprobeMs?: number
  /** Coalescing debounce for refreshes triggered by state events (ms). */
  refreshDebounceMs?: number
  onUpdate: (snapshot: DaemonSnapshot) => void
  onError?: (message: string) => void
  /** Optional live event feed for later phases (#194 wave progress etc). */
  onEvent?: (nodeId: string, eventType: string, data: unknown) => void
}

export class DaemonWatcher {
  private streams = new Map<string, EventSourceLike>()
  /** Node → endpoint (base_url) of the open stream; same id with new settings replaces the stream. */
  private endpoints = new Map<string, string>()
  /** Node → refresh generation during which a resync/disconnect occurred. */
  private resyncAt = new Map<string, number>()
  private refreshGeneration = 0
  private disposed = false
  private refreshInFlight = false
  private refreshQueued = false
  private debounceTimer: ReturnType<typeof setTimeout> | null = null
  private reprobeTimer: ReturnType<typeof setInterval> | null = null
  private refreshController: AbortController | null = null
  private readonly refreshDebounceMs: number
  private readonly options: DaemonWatcherOptions

  constructor(options: DaemonWatcherOptions) {
    this.options = options
    this.refreshDebounceMs = options.refreshDebounceMs ?? 250
    void this.refresh()
    // Bounded periodic re-probe keeps recovery available for offline nodes.
    this.reprobeTimer = setInterval(() => void this.refresh(), options.offlineReprobeMs ?? 15_000)
  }

  private defaultEventSource(nodeId: string, afterCursor: string): EventSourceLike {
    return new EventSource(
      `${API}/daemon/events?node=${encodeURIComponent(nodeId)}&after=${encodeURIComponent(afterCursor)}`,
    )
  }

  /** Applies a snapshot: prune removed nodes, open streams for online nodes. */
  private applySnapshot(snapshot: DaemonSnapshot, generation: number): void {
    const nodeIds = new Set(snapshot.nodes.map((n) => n.node_id))
    const nodeEndpoints = new Map(snapshot.nodes.map((n) => [n.node_id, n.endpoint ?? '']))
    for (const nodeId of [...this.streams.keys()]) {
      if (!nodeIds.has(nodeId) || this.endpoints.get(nodeId) !== nodeEndpoints.get(nodeId)) this.closeStream(nodeId)
    }
    const factory = this.options.createEventSource ?? ((id, cursor) => this.defaultEventSource(id, cursor))
    for (const node of snapshot.nodes) {
      if (!node.ok || !node.stream_cursor || this.streams.has(node.node_id)) continue
      const es = factory(node.node_id, node.stream_cursor)
      es.addEventListener('task.updated', (ev) => {
        this.options.onEvent?.(node.node_id, 'task.updated', safeParse(ev))
        this.scheduleRefresh()
      })
      es.addEventListener('attention.changed', (ev) => {
        this.options.onEvent?.(node.node_id, 'attention.changed', safeParse(ev))
        this.scheduleRefresh()
      })
      // Heartbeat and per-token wave.progress must not trigger refetches;
      // they are only surfaced through onEvent for consumers that want them.
      es.addEventListener('node.heartbeat', (ev) =>
        this.options.onEvent?.(node.node_id, 'node.heartbeat', safeParse(ev)),
      )
      es.addEventListener('wave.progress', (ev) => this.options.onEvent?.(node.node_id, 'wave.progress', safeParse(ev)))
      // Gap: server tells us to resnapshot; close and reopen from fresh cursor.
      es.addEventListener('resync', (ev) => {
        this.options.onEvent?.(node.node_id, 'resync', safeParse(ev))
        this.markResynced(node.node_id)
      })
      es.addEventListener('error', () => {
        // EventSource retries with Last-Event-ID; if it gave up (CLOSED),
        // reopen from a freshly read snapshot cursor.
        if ((es as unknown as { readyState?: number }).readyState === 2) {
          this.markResynced(node.node_id)
        }
      })
      this.streams.set(node.node_id, es)
      this.endpoints.set(node.node_id, node.endpoint ?? '')
    }
    // A resync that happened during this snapshot's own generation means the
    // snapshot may predate the resync: schedule one more fresh read so the
    // resyncing node reopens at its new stream_cursor, never the stale one.
    for (const nodeId of this.resyncAt.keys()) {
      if ((this.resyncAt.get(nodeId) ?? 0) >= generation) {
        this.scheduleRefresh()
        break
      }
    }
  }

  private markResynced(nodeId: string): void {
    this.closeStream(nodeId)
    this.resyncAt.set(nodeId, this.refreshGeneration)
    this.scheduleRefresh()
  }

  /** #196 registry mutation: explicitly reset one node's stream and resnapshot, so fresh config (e.g. token rotation at the same URL) takes effect without duplicated streams. */
  resetNode(nodeId: string): void {
    if (this.disposed) return
    this.markResynced(nodeId)
  }

  private closeStream(nodeId: string): void {
    const es = this.streams.get(nodeId)
    if (!es) return
    es.close()
    this.streams.delete(nodeId)
    this.endpoints.delete(nodeId)
  }

  /** Coalesced refresh: never overlapping, trailing update never dropped. */
  private scheduleRefresh(): void {
    if (this.disposed) return
    if (this.refreshInFlight) {
      this.refreshQueued = true
      return
    }
    if (this.debounceTimer !== null) return
    this.debounceTimer = setTimeout(() => {
      this.debounceTimer = null
      void this.refresh()
    }, this.refreshDebounceMs)
  }

  private async refresh(): Promise<void> {
    if (this.disposed) return
    if (this.refreshInFlight) {
      this.refreshQueued = true
      return
    }
    this.refreshInFlight = true
    const controller = new AbortController()
    this.refreshController = controller
    const generation = ++this.refreshGeneration
    try {
      const snapshot = await this.options.fetchSnapshot(controller.signal)
      if (this.disposed) return
      this.options.onUpdate(snapshot)
      this.applySnapshot(snapshot, generation)
    } catch (err) {
      if (!this.disposed && (err as Error)?.name !== 'AbortError') {
        this.options.onError?.(err instanceof Error ? err.message : String(err))
      }
    } finally {
      this.refreshInFlight = false
      this.refreshController = null
      if (this.refreshQueued && !this.disposed) {
        this.refreshQueued = false
        this.scheduleRefresh()
      }
    }
  }

  /** Public, coalesced refresh entrypoint (e.g. after an accepted mutation). */
  requestRefresh(): void {
    this.scheduleRefresh()
  }

  dispose(): void {
    this.disposed = true
    // Abort an in-flight snapshot fetch immediately.
    this.refreshController?.abort()
    for (const nodeId of [...this.streams.keys()]) this.closeStream(nodeId)
    if (this.debounceTimer !== null) clearTimeout(this.debounceTimer)
    if (this.reprobeTimer !== null) clearInterval(this.reprobeTimer)
    this.streams.clear()
    this.resyncAt.clear()
  }
}

function safeParse(ev: MessageEvent): unknown {
  try {
    return JSON.parse(String(ev.data)) as unknown
  } catch {
    return undefined
  }
}
