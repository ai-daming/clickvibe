import { create } from 'zustand'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { queryClient } from '@/api/query-client'
import {
  type AttentionRecord,
  compareCursors,
  fetchTaskDetail,
  isAttentionState,
  isCursorString,
  maxCursor,
  parseAttentionRecord,
  parseTaskRecord,
  TASKS_KEY,
  type TaskDetail,
  type TaskRecord,
  type TasksCacheData,
} from '@/api/tasks'
import {
  type ApiFailure,
  asApiFailure,
  describeControlFailure,
  describeSessionFailure,
  isRetryable,
} from '@/lib/api-error'
import type { SSEMessage } from '@/lib/sse'
import { useSessionStore } from '@/session/store'

// Task snapshots and SSE share one daemon timeline. Reconcile at Query's cache
// commit, when both the authoritative snapshot and the latest live cache are
// available. Node recovery remains owned by the session store.

export interface TasksReadTicket {
  epoch: number
}

type StreamKind = 'task.updated' | 'attention.changed' | 'node.heartbeat'

interface HeartbeatPayload {
  node_id: string
  healthy: boolean
  ts: string
  slots?: { used: number; capacity: number }
  draining?: boolean
  drain_mode?: string
}

interface BufferedEvent {
  id: string
  kind: Exclude<StreamKind, 'node.heartbeat'>
  payload: TaskRecord | AttentionRecord
}

interface Timeline {
  epoch: number
  /**
   * Highest actual SSE frame id ingested, any kind ('' = none). One global
   * ordered-stream floor: a higher task/heartbeat/unknown frame blocks lower
   * replays of every kind. It initializes at the supplied resync cursor and
   * clears on session change; the list snapshot never raises it.
   */
  sseCursor: string
  /**
   * Latest list snapshot cursor whose fetched rows cover task.updated
   * frames. It covers task rows only — the list cursor alone must never
   * block attention frames, which the SSE floor guards instead.
   */
  taskCursor: string
  /** Epoch of the snapshot the cache content was built from (-1 = none). */
  cacheEpoch: number
  buffer: Map<string, BufferedEvent>
}

const NODE_REFRESH_THROTTLE_MS = 10_000

const timeline: Timeline = { epoch: 0, sseCursor: '', taskCursor: '', cacheEpoch: -1, buffer: new Map() }

/**
 * Authoritative "no open attention" verdicts from the detail endpoint, by
 * task and the list cursor each verdict was captured at. Open frames at or
 * below the verdict cursor are subsumed history and can never recreate the
 * entry; genuinely newer stream events fold normally. Cleared on resync and
 * session change.
 */
const nullAttentionCursor = new Map<string, string>()

function openAttentionSubsumed(taskId: string, eventId: string): boolean {
  const verdict = nullAttentionCursor.get(taskId)
  return verdict !== undefined && compareCursors(eventId, verdict) <= 0
}

let recoveryActive = false
let lastResyncCursor = ''
let lastNodeRefreshMs = 0
/** Timestamp of the most recent heartbeat actually patched into the cache. */
let lastAppliedHeartbeatMs = 0

/**
 * One failed missing-prompt detail read, keyed by task and pinned to the
 * exact pending revision/state it was captured at. `message` is the
 * phase-specific, bounded, single-line, redacted cause; `retryable` marks
 * transient read failures (the only kind the manual Retry action re-asks).
 */
export interface AttentionRecoveryFailure {
  taskId: string
  revision: number
  state: string
  message: string
  retryable: boolean
}

/** Stable empty identity so idle syncs never churn subscribers. */
const NO_RECOVERY_FAILURES: AttentionRecoveryFailure[] = []

/**
 * Small reactive store so pages can render the task-snapshot recovery and
 * the failed missing-prompt diagnostics with their in-place Retry action.
 */
export const useCockpitStore = create<{
  tasksResyncPending: boolean
  attentionRecoveryFailures: AttentionRecoveryFailure[]
  attentionRecoveryBusy: boolean
}>()(() => ({
  tasksResyncPending: false,
  attentionRecoveryFailures: NO_RECOVERY_FAILURES,
  attentionRecoveryBusy: false,
}))

function setTasksResyncPending(pending: boolean): void {
  useCockpitStore.setState({ tasksResyncPending: pending })
}

/** Failed detail reads by task id; at most one (the latest) per task. */
const recoveryFailures = new Map<string, AttentionRecoveryFailure>()

/** Materialize the failure map into the store (sorted, change-detected). */
function syncRecoveryFailures(): void {
  const busy = recoveryRunning
  if (recoveryFailures.size === 0) {
    const state = useCockpitStore.getState()
    if (state.attentionRecoveryFailures.length === 0 && state.attentionRecoveryBusy === busy) return
    useCockpitStore.setState({ attentionRecoveryFailures: NO_RECOVERY_FAILURES, attentionRecoveryBusy: busy })
    return
  }
  const failures = Array.from(recoveryFailures.values()).sort((a, b) =>
    a.taskId < b.taskId ? -1 : a.taskId > b.taskId ? 1 : 0,
  )
  const previous = useCockpitStore.getState().attentionRecoveryFailures
  const unchanged =
    useCockpitStore.getState().attentionRecoveryBusy === busy &&
    previous.length === failures.length &&
    previous.every((item, index) => {
      const next = failures[index]!
      return (
        item.taskId === next.taskId &&
        item.revision === next.revision &&
        item.state === next.state &&
        item.message === next.message &&
        item.retryable === next.retryable
      )
    })
  if (unchanged) return
  useCockpitStore.setState({ attentionRecoveryFailures: failures, attentionRecoveryBusy: busy })
}

/**
 * Drop failures for tasks that no longer wait for a missing prompt: the
 * prompt arrived (stream or detail), an authoritative null answered it, or
 * the task left the attention states on a newer accepted update/snapshot.
 */
function pruneRecoveryFailures(cacheArg?: TasksCacheData): void {
  if (recoveryFailures.size === 0) return
  const pending = new Map(pendingPrompts(cacheArg).map((item) => [item.id, item]))
  let changed = false
  for (const [id, failure] of recoveryFailures) {
    const entry = pending.get(id)
    // Exact id/revision/state match: a newer revision still awaiting input
    // invalidates the settled diagnostic (its retry action would be stale).
    if (entry === undefined || entry.revision !== failure.revision || entry.state !== failure.state) {
      recoveryFailures.delete(id)
      changed = true
    }
  }
  if (changed) syncRecoveryFailures()
}

/** Resync and session changes start a clean era: no stale diagnostics. */
function clearRecoveryFailures(): void {
  if (recoveryFailures.size === 0) return
  recoveryFailures.clear()
  syncRecoveryFailures()
}

/**
 * The attention queue's in-place Retry action: one bounded pass over the
 * still-missing entries whose last failure was retryable (same scope,
 * concurrency and attempt cap as the automatic pass). Repeated clicks while
 * a pass runs are ignored — never queued, never duplicated.
 */
export function retryAttentionRecovery(): void {
  startAttentionRecovery('retryable')
}

function currentTasks(): TasksCacheData | undefined {
  return queryClient.getQueryData<TasksCacheData>(TASKS_KEY)
}

// ---------------------------------------------------------------------------
// Task and attention folds (pure functions over the cache data parts).
// ---------------------------------------------------------------------------

/** SSE fold: applies only strictly newer revisions ('>' only for SSE). */
function foldSseTask(tasks: TaskRecord[], incoming: TaskRecord): TaskRecord[] {
  const index = tasks.findIndex((item) => item.id === incoming.id)
  if (index === -1) return [...tasks, incoming]
  const current = tasks[index]!
  if (current.revision >= incoming.revision) return tasks
  const next = tasks.slice()
  next[index] = incoming
  return next
}

/** The snapshot wins ties. Preserve newer revisions already seen on the stream. */
function mergeSnapshotTasks(base: TaskRecord[] | undefined, snapshotTasks: TaskRecord[]): TaskRecord[] {
  if (base === undefined) return snapshotTasks
  const previous = new Map(base.map((task) => [task.id, task]))
  return snapshotTasks.map((task) => {
    const cached = previous.get(task.id)
    return cached !== undefined && cached.revision > task.revision ? cached : task
  })
}

/** Reconcile attention kind against the task state (reconcile_required ↔ reconcile). */
function attentionKindMatchesState(kind: string, state: string): boolean {
  return (
    (kind === 'needs_input' && state === 'needs_input') ||
    (kind === 'ready_to_merge' && state === 'ready_to_merge') ||
    (kind === 'reconcile_required' && state === 'reconcile')
  )
}

/** A task leaving the attention states (or closing) drops its overlay entry. */
function pruneAttentionForTask(
  attentions: Record<string, AttentionRecord>,
  task: TaskRecord,
): Record<string, AttentionRecord> {
  const attention = attentionForTask(attentions, task)
  if (attention !== undefined || !Object.hasOwn(attentions, task.id)) return attentions
  const next = { ...attentions }
  delete next[task.id]
  return next
}

/** At snapshot commit, drop entries that no longer match a live task state. */
function pruneAttentionForSnapshot(
  attentions: Record<string, AttentionRecord>,
  tasks: TaskRecord[],
): Record<string, AttentionRecord> {
  return Object.fromEntries(
    tasks.flatMap((task) => {
      const attention = attentionForTask(attentions, task)
      return attention === undefined ? [] : [[task.id, attention]]
    }),
  )
}

/**
 * Overlay fold with exact-status tracking: resolved entries stay as
 * tombstones so an older open attention can never resurrect; open entries
 * require the matching state/kind pair and a live (non-closed) task.
 */
function applyAttentionToOverlay(
  attentions: Record<string, AttentionRecord>,
  tasks: TaskRecord[],
  attention: AttentionRecord,
): Record<string, AttentionRecord> {
  const task = tasks.find((item) => item.id === attention.task_id)
  if (
    task === undefined ||
    !attentionKindMatchesState(attention.kind, task.state) ||
    attention.revision !== task.revision
  )
    return attentions

  const existing = attentionForTask(attentions, task)
  if (existing !== undefined && !supersedesAttention(attention, existing)) return attentions
  return { ...attentions, [attention.task_id]: attention }
}

function supersedesAttention(incoming: AttentionRecord, previous: AttentionRecord): boolean {
  if (incoming.revision !== previous.revision) return incoming.revision > previous.revision
  if (incoming.id !== previous.id) return incoming.id > previous.id
  return incoming.status === 'resolved' && previous.status === 'open'
}

export function attentionForTask(
  attentions: Record<string, AttentionRecord> | undefined,
  task: TaskRecord,
): AttentionRecord | undefined {
  if (attentions === undefined || !Object.hasOwn(attentions, task.id)) return undefined
  const entry = attentions[task.id]
  return entry?.revision === task.revision && attentionKindMatchesState(entry.kind, task.state) ? entry : undefined
}

export function needsAttention(task: TaskRecord, attentions: Record<string, AttentionRecord> | undefined): boolean {
  return isAttentionState(task.state) && attentionForTask(attentions, task)?.status !== 'resolved'
}

// ---------------------------------------------------------------------------
// Node heartbeat: partial merge of fresh frames only.
// ---------------------------------------------------------------------------

const TIMESTAMP_PATTERN = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?Z$/

function isHeartbeatPayload(value: unknown): value is HeartbeatPayload {
  if (typeof value !== 'object' || value === null) return false
  const heartbeat = value as Record<string, unknown>
  if (typeof heartbeat.node_id !== 'string' || heartbeat.node_id === '') return false
  if (typeof heartbeat.healthy !== 'boolean') return false
  if (
    typeof heartbeat.ts !== 'string' ||
    !TIMESTAMP_PATTERN.test(heartbeat.ts) ||
    !Number.isFinite(Date.parse(heartbeat.ts))
  ) {
    return false
  }
  const slots = heartbeat.slots
  if (slots !== undefined) {
    if (typeof slots !== 'object' || slots === null) return false
    const { used, capacity } = slots as Record<string, unknown>
    if (typeof used !== 'number' || !Number.isSafeInteger(used) || used < 0) return false
    if (typeof capacity !== 'number' || !Number.isSafeInteger(capacity) || capacity < 0) return false
  }
  if (heartbeat.draining !== undefined && typeof heartbeat.draining !== 'boolean') return false
  if (heartbeat.drain_mode !== undefined && typeof heartbeat.drain_mode !== 'string') return false
  return true
}

/** Partial merge: only the fields the frame carries; omitted fields are kept. */
function mergeNodeHeartbeat(cached: NodeInfo, heartbeat: HeartbeatPayload): NodeInfo {
  const next: NodeInfo = { ...cached, node_id: heartbeat.node_id, healthy: heartbeat.healthy }
  if (heartbeat.slots !== undefined) {
    next.slots = heartbeat.slots
  }
  if (heartbeat.draining !== undefined) next.draining = heartbeat.draining
  if (heartbeat.drain_mode !== undefined) next.drain_mode = heartbeat.drain_mode
  return next
}

/**
 * Bounded authoritative node refresh: active query only, idle, throttled,
 * `cancelRefetch: false` so an in-flight GET is never cancelled, and never
 * during the M1 resync recovery (it owns the exact refetch schedule).
 */
function refreshNodeInfo(): void {
  const session = useSessionStore.getState()
  if (session.phase !== 'ready' || session.resync !== null) return
  const now = Date.now()
  if (now - lastNodeRefreshMs < NODE_REFRESH_THROTTLE_MS) return
  const query = queryClient.getQueryCache().find({ queryKey: NODE_INFO_KEY, exact: true })
  if (!query?.isActive() || query.state.fetchStatus !== 'idle') return
  lastNodeRefreshMs = now
  void queryClient.refetchQueries({ queryKey: NODE_INFO_KEY, exact: true, type: 'active' }, { cancelRefetch: false })
}

/**
 * Patch the node cache with a validated heartbeat: only when the frame is
 * strictly newer than the last applied one and than the authoritative
 * `NODE_INFO_KEY` write (`dataUpdatedAt`, preserved on the patch), the node
 * matches, the query is idle and no M1 recovery is running. Impossible or
 * future timestamps are rejected. A bounded refresh runs either way so
 * runner counts stay authoritative.
 */
function applyHeartbeat(payload: HeartbeatPayload): void {
  const cached = queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)
  const state = queryClient.getQueryState(NODE_INFO_KEY)
  const session = useSessionStore.getState()
  const tsMs = Date.parse(payload.ts)
  const now = Date.now()
  const fresh =
    Number.isFinite(tsMs) &&
    tsMs <= now &&
    tsMs > lastAppliedHeartbeatMs &&
    state !== undefined &&
    state.fetchStatus === 'idle' &&
    session.phase === 'ready' &&
    session.resync === null &&
    cached !== undefined &&
    cached.node_id === payload.node_id &&
    tsMs > state.dataUpdatedAt
  if (fresh) {
    lastAppliedHeartbeatMs = tsMs
    const query = queryClient.getQueryCache().find({ queryKey: NODE_INFO_KEY, exact: true })
    if (query !== undefined) {
      // Preserve dataUpdatedAt: the heartbeat patch must not present itself
      // as an authoritative write.
      query.setData(mergeNodeHeartbeat(cached, payload), { manual: true, updatedAt: state!.dataUpdatedAt })
    }
  }
  refreshNodeInfo()
}

// ---------------------------------------------------------------------------
// Stream ingest.
// ---------------------------------------------------------------------------

/** Already-seen task frame: the fetched rows cover ids up to the list cursor. */
function taskCoveredByList(id: string): boolean {
  return timeline.taskCursor !== '' && compareCursors(id, timeline.taskCursor) <= 0
}

function rememberEvent(event: BufferedEvent): void {
  const key =
    event.kind === 'task.updated'
      ? `task:${(event.payload as TaskRecord).id}`
      : `attention:${(event.payload as AttentionRecord).task_id}`
  const previous = timeline.buffer.get(key)
  if (previous !== undefined) {
    if (event.kind === 'task.updated' && event.payload.revision <= previous.payload.revision) return
    if (
      event.kind === 'attention.changed' &&
      !supersedesAttention(event.payload as AttentionRecord, previous.payload as AttentionRecord)
    )
      return
  }
  timeline.buffer.set(key, event)
}

/** Apply a validated task/attention frame to the current cache content. */
function applyLive(kind: StreamKind, payload: TaskRecord | AttentionRecord): void {
  const cache = currentTasks()
  if (cache === undefined) return
  if (kind === 'task.updated') {
    const task = payload as TaskRecord
    const tasks = foldSseTask(cache.tasks, task)
    const attentions = tasks === cache.tasks ? cache.attentions : pruneAttentionForTask(cache.attentions, task)
    if (tasks !== cache.tasks || attentions !== cache.attentions) {
      queryClient.setQueryData(TASKS_KEY, { ...cache, tasks, attentions, snapshot: false })
      pruneRecoveryFailures()
    }
    return
  }
  const attentions = applyAttentionToOverlay(cache.attentions, cache.tasks, payload as AttentionRecord)
  if (attentions !== cache.attentions) {
    queryClient.setQueryData(TASKS_KEY, { ...cache, attentions, snapshot: false })
    pruneRecoveryFailures()
  }
}

/**
 * Ingest one SSE frame into the caches. Never throws on bad frames.
 *
 * Every actual frame (task, attention, heartbeat, unknown, malformed) raises
 * one global ordered-stream floor before any payload work: a higher frame of
 * any kind blocks lower replays of every kind. The list snapshot cursor
 * covers task rows only — it never touches this floor, so attention frames
 * at or below it stay ingestible.
 */
export function ingestStreamEvent(message: SSEMessage): void {
  ensureCockpitListeners()
  if (useSessionStore.getState().phase !== 'ready') return
  if (!isCursorString(message.id)) return
  if (timeline.sseCursor !== '' && compareCursors(message.id, timeline.sseCursor) <= 0) return
  timeline.sseCursor = maxCursor(timeline.sseCursor, message.id)
  const kind = message.event
  if (kind === 'node.heartbeat') {
    try {
      const heartbeat: unknown = JSON.parse(message.data) as unknown
      if (isHeartbeatPayload(heartbeat)) applyHeartbeat(heartbeat)
    } catch {
      // Malformed frames are dropped; the floor already advanced.
    }
    return
  }
  if (kind !== 'task.updated' && kind !== 'attention.changed') return
  let payload: unknown
  try {
    payload = JSON.parse(message.data) as unknown
  } catch {
    return
  }
  if (kind === 'task.updated') {
    const task = parseTaskRecord(payload)
    if (task === undefined || taskCoveredByList(message.id)) return
    payload = task
  } else {
    const attention = parseAttentionRecord(payload)
    if (attention === undefined) return
    // A historical open replay subsumed by an authoritative null verdict
    // (frame id ≤ the verdict's captured list cursor) can never recreate the
    // entry; genuinely newer stream events fold normally.
    if (attention.status === 'open' && openAttentionSubsumed(attention.task_id, message.id)) return
    payload = attention
  }
  const event: BufferedEvent = { id: message.id, kind, payload: payload as BufferedEvent['payload'] }
  rememberEvent(event)
  // Task/attention frames apply live only when the cache content belongs to
  // the current epoch; otherwise (pre-snapshot, post-resync) they stay
  // buffered for the next authoritative snapshot commit.
  if (timeline.cacheEpoch === timeline.epoch) {
    applyLive(kind, event.payload)
  }
}

// ---------------------------------------------------------------------------
// Snapshot commit via useQuery structuralSharing.
// ---------------------------------------------------------------------------

/**
 * `structuralSharing` for the tasks query: the queryFn returns the fetched
 * snapshot marked `snapshot: true`; here — with the live cache content
 * available at the authoritative commit — it is merged (revision guards,
 * exact-cursor suffix replay) and the marker cleared. Live event patches
 * already carry merged data and pass through untouched.
 *
 * The snapshot cursor covers task rows only: buffered task frames at or
 * below it are covered by the fetched rows and dropped, while buffered
 * attention frames replay regardless of age (the list snapshot carries no
 * attention overlay). After the fold every attention candidate leaves the
 * buffer — replayed frames are already folded and the overlay is
 * authoritative — so later commits never re-replay old attention history.
 */
export function mergeTasksData(oldData: TasksCacheData | undefined, newData: TasksCacheData): TasksCacheData {
  if (newData.snapshot !== true) return newData
  if (newData.epoch !== timeline.epoch) {
    // The GET predates a resync epoch: its timeline is stale; discard.
    return oldData ?? { ...newData, tasks: [], cursor: '0', snapshot: false }
  }
  const base = oldData !== undefined && oldData.epoch === newData.epoch ? oldData : undefined
  if (base !== undefined && compareCursors(newData.cursor, base.cursor) < 0) {
    // Same-era stale duplicate GET: keep the cache.
    return base
  }
  const coveredBySnapshot = (event: BufferedEvent): boolean =>
    event.kind === 'task.updated' && compareCursors(event.id, newData.cursor) <= 0
  // Authoritative commit: fold the uncovered suffix from the in-flight
  // buffer. Keep covered task frames until the fold settles; attention
  // frames are all cleared once they have replayed.
  const suffix = [...timeline.buffer.values()].filter((event) => !coveredBySnapshot(event))
  suffix.sort((a, b) => compareCursors(a.id, b.id))
  let tasks = mergeSnapshotTasks(base?.tasks, newData.tasks)
  let attentions: Record<string, AttentionRecord> = { ...(base?.attentions ?? newData.attentions) }
  let lastFoldedTaskId = newData.cursor
  for (const bufferedEvent of suffix) {
    if (bufferedEvent.kind === 'task.updated') {
      const task = bufferedEvent.payload as TaskRecord
      const merged = foldSseTask(tasks, task)
      if (merged !== tasks) attentions = pruneAttentionForTask(attentions, task)
      tasks = merged
      lastFoldedTaskId = bufferedEvent.id
    } else {
      attentions = applyAttentionToOverlay(attentions, tasks, bufferedEvent.payload as AttentionRecord)
    }
  }
  timeline.taskCursor = maxCursor(timeline.taskCursor, lastFoldedTaskId)
  for (const [key, event] of timeline.buffer) {
    if (event.kind === 'attention.changed' || coveredBySnapshot(event)) timeline.buffer.delete(key)
  }
  timeline.cacheEpoch = newData.epoch
  attentions = pruneAttentionForSnapshot(attentions, tasks)
  recoveryActive = false
  setTasksResyncPending(false)
  // Prune against the freshly merged object: the query has not written it
  // yet, so a currentTasks() read here would still see the previous cache.
  const merged = { tasks, cursor: newData.cursor, epoch: newData.epoch, snapshot: false, attentions }
  pruneRecoveryFailures(merged)
  // The commit is the only recovery trigger: resync, initial load or a
  // refresh that still finds prompts unknown to the overlay. Deferred one
  // microtask so the scan reads the cache this commit actually wrote, and
  // guarded by the committed epoch so a stale callback never fires.
  const committedEpoch = newData.epoch
  queueMicrotask(() => {
    if (timeline.epoch === committedEpoch) scheduleAttentionRecovery()
  })
  return merged
}

// ---------------------------------------------------------------------------
// Tickets, resync and lifecycle.
// ---------------------------------------------------------------------------

/** Capture a read ticket embedding the current epoch for a tasks GET. */
export function beginTasksRead(): TasksReadTicket {
  ensureCockpitListeners()
  return { epoch: timeline.epoch }
}

/**
 * Resync frame handler: start a new event-cache epoch for tasks, drop the
 * old timeline, cancel the stale-era tasks GET (first resync only — equal
 * resync cursors coalesce while a recovery runs) and invalidate the active
 * tasks query. The M1 node recovery stays session-owned.
 */
export function beginTasksResync(resyncCursor: string): boolean {
  ensureCockpitListeners()
  const session = useSessionStore.getState()
  if (session.phase !== 'ready') return false
  if (!isCursorString(resyncCursor)) return false
  if (recoveryActive && resyncCursor === lastResyncCursor) return false
  lastResyncCursor = resyncCursor
  recoveryActive = true
  timeline.epoch += 1
  // The reconnect resumes at the supplied latest cursor: initialize the SSE
  // floor there so pre-gap stale frames can never reappear.
  timeline.sseCursor = resyncCursor
  timeline.taskCursor = ''
  timeline.cacheEpoch = -1
  timeline.buffer.clear()
  // Events between the old cursor and the resync cursor are gone for good
  // (retention gap): any prompt they carried is recovered from the detail
  // endpoint after the fresh snapshot commits, never from the stream.
  nullAttentionCursor.clear()
  stopAttentionRecovery()
  clearRecoveryFailures()
  setTasksResyncPending(true)
  // Old-timeline attention overlays cannot survive the epoch reset.
  const cache = currentTasks()
  if (cache !== undefined) queryClient.setQueryData(TASKS_KEY, { ...cache, attentions: {}, snapshot: false })
  // Cancel only the stale-era tasks GET (the node path stays untouched);
  // once the cancel settles, invalidate the active tasks query so the
  // recovery refetch starts from a clean epoch.
  const epoch = timeline.epoch
  void queryClient.cancelQueries({ queryKey: TASKS_KEY, exact: true }).then(() => {
    if (timeline.epoch !== epoch || useSessionStore.getState().sessionId !== session.sessionId) return
    void queryClient.invalidateQueries({ queryKey: TASKS_KEY, exact: true, refetchType: 'active' })
  })
  return true
}

let listenersReady = false

/** Attach the session subscription once (no callback-driven cache writes). */
function ensureCockpitListeners(): void {
  if (listenersReady) return
  listenersReady = true
  let watchedSessionId = useSessionStore.getState().sessionId
  useSessionStore.subscribe((state) => {
    if (state.sessionId === watchedSessionId) return
    watchedSessionId = state.sessionId
    resetCockpitTimeline()
  })
}

/** Session change: drop every timeline artifact (in-flight tickets go stale). */
function resetCockpitTimeline(): void {
  timeline.epoch += 1
  timeline.sseCursor = ''
  timeline.taskCursor = ''
  timeline.cacheEpoch = -1
  timeline.buffer.clear()
  nullAttentionCursor.clear()
  recoveryActive = false
  lastResyncCursor = ''
  lastNodeRefreshMs = 0
  lastAppliedHeartbeatMs = 0
  stopAttentionRecovery()
  clearRecoveryFailures()
  setTasksResyncPending(false)
}

// ---------------------------------------------------------------------------
// Scoped attention recovery via GET /api/v1/tasks/{id}.
//
// The list snapshot covers task rows only, and a genuine retention gap
// reconnects at the daemon's latest cursor, so prompts carried by events the
// console never saw (initial load, post-resync) cannot be streamed back.
// After every authoritative snapshot commit, tasks that sit in an attention
// state without a known overlay prompt recover the authoritative flattened
// task + attention|null pair — read-only, low concurrency, bounded transient
// retries, sanitized failures, and aborts on resync or session change.
// ---------------------------------------------------------------------------

const RECOVERY_CONCURRENCY = 2
const RECOVERY_ATTEMPTS = 3
const RECOVERY_BACKOFF_MS = 250

interface RecoveryHooks {
  fetchImpl?: typeof fetch | undefined
  sleep?(ms: number): Promise<void>
}

let recoveryHooks: RecoveryHooks = {}

/** Test seam: inject the detail transport and the retry delay. */
export function setAttentionRecoveryHooks(hooks: RecoveryHooks): void {
  recoveryHooks = hooks
}

let recoveryController: AbortController | undefined
let recoveryRunning = false
let recoveryRerun = false

function stopAttentionRecovery(): void {
  recoveryRerun = false
  recoveryController?.abort()
  recoveryController = undefined
}

/** True while this run may continue: ready session, same id, not aborted. */
function recoveryAlive(sessionId: number, controller: AbortController): boolean {
  const session = useSessionStore.getState()
  return session.phase === 'ready' && session.sessionId === sessionId && !controller.signal.aborted
}

/** A task waiting for its authoritative prompt, pinned to revision/state. */
interface PendingPrompt {
  id: string
  revision: number
  state: string
}

/** The request context captured at the actual GET start. */
interface CapturedRequest {
  /** Latest committed list cursor; results cannot outlive it. */
  cursor: string
  /** The pending task row exactly as captured. */
  task: TaskRecord
}

/**
 * Attention-state tasks whose open prompt is still unknown to the overlay.
 * `cache` defaults to the live cache read; snapshot commits pass the freshly
 * merged object instead (the query has not written it yet).
 */
function pendingPrompts(cacheArg?: TasksCacheData): PendingPrompt[] {
  const cache = cacheArg ?? currentTasks()
  if (cache === undefined || timeline.cacheEpoch !== timeline.epoch) return []
  return cache.tasks.flatMap((task) => {
    if (!isAttentionState(task.state)) return []
    if (attentionForTask(cache.attentions, task) !== undefined) return []
    // A null verdict covering the current list cursor is a known answer.
    const verdict = nullAttentionCursor.get(task.id)
    if (verdict !== undefined && compareCursors(cache.cursor, verdict) <= 0) return []
    return [{ id: task.id, revision: task.revision, state: task.state }]
  })
}

/**
 * Recheck before every queued attempt (fresh or retried): the task must
 * still be the exact pending revision/state and still lack a prompt. On a
 * match, capture the latest committed list cursor and task at the actual
 * request start for the result's discard validation.
 */
function capturePendingRequest(pending: PendingPrompt): CapturedRequest | undefined {
  const cache = currentTasks()
  if (cache === undefined || timeline.cacheEpoch !== timeline.epoch) return undefined
  const task = cache.tasks.find((item) => item.id === pending.id)
  if (task === undefined || task.revision !== pending.revision || task.state !== pending.state) return undefined
  if (attentionForTask(cache.attentions, task) !== undefined) return undefined
  // An authoritative null verdict covering the current cursor is a known
  // answer too: there is nothing left to capture for this pending prompt.
  const verdict = nullAttentionCursor.get(pending.id)
  if (verdict !== undefined && compareCursors(cache.cursor, verdict) <= 0) return undefined
  return { cursor: cache.cursor, task }
}

type RecoveryScope = 'all' | 'retryable'

/** Snapshot commits are the only automatic trigger; concurrent commits coalesce. */
function scheduleAttentionRecovery(): void {
  startAttentionRecovery('all')
}

/**
 * One recovery pass. Automatic ('all') passes re-ask every still-missing
 * prompt; the manual Retry action ('retryable') re-asks only the entries
 * whose last failure was a transient read failure — never terminal ones.
 * While a pass runs, repeated manual clicks are ignored and automatic
 * triggers coalesce into a single rerun of the full automatic scope.
 */
function startAttentionRecovery(scope: RecoveryScope): void {
  if (useSessionStore.getState().phase !== 'ready') return
  if (recoveryRunning) {
    if (scope === 'all') recoveryRerun = true
    return
  }
  recoveryRunning = true
  syncRecoveryFailures()
  void runAttentionRecovery(scope).finally(() => {
    recoveryRunning = false
    syncRecoveryFailures()
    if (recoveryRerun) {
      recoveryRerun = false
      startAttentionRecovery('all')
    }
  })
}

async function runAttentionRecovery(scope: RecoveryScope): Promise<void> {
  const controller = new AbortController()
  recoveryController = controller
  const sessionId = useSessionStore.getState().sessionId
  const epoch = timeline.epoch
  const pending = pendingPrompts()
  const targets =
    scope === 'retryable'
      ? pending.filter((item) => {
          const failure = recoveryFailures.get(item.id)
          return (
            failure !== undefined &&
            failure.retryable &&
            failure.revision === item.revision &&
            failure.state === item.state
          )
        })
      : pending
  if (targets.length === 0) return
  let next = 0
  const worker = async (): Promise<void> => {
    while (next < targets.length && timeline.epoch === epoch && recoveryAlive(sessionId, controller)) {
      await recoverTaskAttention(targets[next++]!, sessionId, epoch, controller)
    }
  }
  await Promise.all(Array.from({ length: Math.min(RECOVERY_CONCURRENCY, targets.length) }, worker))
}

function recoverySleep(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.resolve()
  if (recoveryHooks.sleep !== undefined) return recoveryHooks.sleep(ms)
  return new Promise((resolve) => {
    const finish = () => {
      clearTimeout(timer)
      signal.removeEventListener('abort', finish)
      resolve()
    }
    const timer = setTimeout(finish, ms)
    signal.addEventListener('abort', finish, { once: true })
  })
}

/**
 * One task's bounded recovery: up to `RECOVERY_ATTEMPTS` attempts, retrying
 * only transient read failures (network / 5xx) after a short abortable
 * backoff. Every attempt rechecks the pending work before the GET. 401
 * expires the session; 404, malformed payloads and other 4xx wait for the
 * next snapshot commit.
 */
async function recoverTaskAttention(
  pending: PendingPrompt,
  sessionId: number,
  epoch: number,
  controller: AbortController,
): Promise<void> {
  for (let attempt = 1; attempt <= RECOVERY_ATTEMPTS; attempt++) {
    if (attempt > 1) {
      await recoverySleep(RECOVERY_BACKOFF_MS, controller.signal)
      if (timeline.epoch !== epoch || !recoveryAlive(sessionId, controller)) return
    }
    const captured = capturePendingRequest(pending)
    if (captured === undefined) return // task moved on; the next commit re-evaluates
    let detail: TaskDetail
    try {
      detail = await fetchTaskDetail(pending.id, recoveryHooks.fetchImpl, controller.signal)
    } catch (cause: unknown) {
      if (controller.signal.aborted || timeline.epoch !== epoch) return
      const session = useSessionStore.getState()
      if (session.phase !== 'ready' || session.sessionId !== sessionId) return
      const failure = asApiFailure(cause)
      if (failure.kind === 'unauthorized') {
        session.expire(describeSessionFailure(failure))
        return
      }
      // The same capture guards as an accepted success, against the exact
      // list cursor this attempt was issued at: a newer snapshot re-subsumes
      // the stale attempt — it is discarded before any retry or recording,
      // and never re-recorded against the newer cursor (the rerun re-asks).
      const still = capturePendingRequest(pending)
      if (still === undefined || compareCursors(still.cursor, captured.cursor) > 0) return
      if (!isRetryable(failure) || attempt === RECOVERY_ATTEMPTS) {
        recordRecoveryFailure(pending, failure)
        return
      }
      continue
    }
    if (timeline.epoch !== epoch || !recoveryAlive(sessionId, controller)) return
    applyRecoveredDetail(sessionId, epoch, captured, detail)
    return
  }
}

/**
 * Record the exhausted read's failure so the cockpit can surface the cause
 * and an in-place action for the missing prompt. The caller has already
 * applied the same capture guards as an accepted success (epoch, session,
 * exact pending revision/state and the attempt's own list cursor), so stale
 * or superseded failures are never recorded; 401 stays session-scoped
 * (expiry, no diagnostic).
 */
function recordRecoveryFailure(pending: PendingPrompt, failure: ApiFailure): void {
  recoveryFailures.set(pending.id, {
    taskId: pending.id,
    revision: pending.revision,
    state: pending.state,
    message: describeControlFailure(`Recovering the missing prompt for task ${pending.id}`, failure),
    retryable: isRetryable(failure),
  })
  syncRecoveryFailures()
}

/**
 * Fold one recovered authoritative detail into the live cache, discarding
 * results that raced newer content: a snapshot commit past the captured
 * list cursor re-subsumes the request (its own pass re-evaluates), and a
 * newer task row or any stream attention answer for the task voids the
 * result. On a match the row folds only strictly newer and never
 * resurrects a row a newer snapshot removed, and the attention overlay
 * applies through the same state/revision/supersedes guards as the stream —
 * resolved prompts can never come back. An authoritative null records the
 * verdict at the captured cursor: subsumed historical open replays stay
 * blocked while genuinely newer stream events still apply.
 */
function applyRecoveredDetail(sessionId: number, epoch: number, captured: CapturedRequest, detail: TaskDetail): void {
  const session = useSessionStore.getState()
  if (session.phase !== 'ready' || session.sessionId !== sessionId) return
  if (epoch !== timeline.epoch || timeline.cacheEpoch !== timeline.epoch) return
  const cache = currentTasks()
  if (cache === undefined || cache.epoch !== epoch) return
  if (compareCursors(cache.cursor, captured.cursor) > 0) return // newer snapshot re-subsumed this
  const index = cache.tasks.findIndex((item) => item.id === captured.task.id)
  if (index === -1) return // a newer snapshot removed the task
  const live = cache.tasks[index]!
  if (live.revision !== captured.task.revision || live.state !== captured.task.state) return
  if (detail.task.revision < live.revision) return
  if (attentionForTask(cache.attentions, live) !== undefined) {
    // The stream already answered: the settled diagnostic is obsolete even
    // though this success fold is rejected.
    pruneRecoveryFailures()
    return
  }
  let tasks = cache.tasks
  let attentions = cache.attentions
  if (live.revision < detail.task.revision) {
    tasks = cache.tasks.slice()
    tasks[index] = detail.task
    attentions = pruneAttentionForTask(attentions, detail.task)
  }
  if (detail.attention === null) {
    if (captured.cursor !== '') nullAttentionCursor.set(captured.task.id, captured.cursor)
  } else {
    // A newer authoritative open supersedes any earlier null verdict.
    nullAttentionCursor.delete(captured.task.id)
    attentions = applyAttentionToOverlay(attentions, tasks, detail.attention)
  }
  if (tasks !== cache.tasks || attentions !== cache.attentions) {
    queryClient.setQueryData(TASKS_KEY, { ...cache, tasks, attentions, snapshot: false })
  }
  if (recoveryFailures.delete(captured.task.id)) syncRecoveryFailures()
}
