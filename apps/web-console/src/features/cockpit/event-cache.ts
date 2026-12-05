import { create } from 'zustand'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { queryClient } from '@/api/query-client'
import {
  type AttentionRecord,
  compareCursors,
  isAttentionRecord,
  isAttentionState,
  isCursorString,
  maxCursor,
  parseTaskRecord,
  TASKS_KEY,
  type TaskRecord,
  type TasksCacheData,
} from '@/api/tasks'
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
  /** Highest event id folded into the current cache content ('' = none). */
  appliedCursor: string
  /** Epoch of the snapshot the cache content was built from (-1 = none). */
  cacheEpoch: number
  buffer: Map<string, BufferedEvent>
}

const NODE_REFRESH_THROTTLE_MS = 10_000

const timeline: Timeline = { epoch: 0, appliedCursor: '', cacheEpoch: -1, buffer: new Map() }

let recoveryActive = false
let lastResyncCursor = ''
let lastNodeRefreshMs = 0
/** Timestamp of the most recent heartbeat actually patched into the cache. */
let lastAppliedHeartbeatMs = 0

/** Small reactive store so pages can render the task-snapshot recovery. */
export const useCockpitStore = create<{ tasksResyncPending: boolean }>()(() => ({ tasksResyncPending: false }))

function setTasksResyncPending(pending: boolean): void {
  useCockpitStore.setState({ tasksResyncPending: pending })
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

function advanceAppliedCursor(id: string): void {
  timeline.appliedCursor = maxCursor(timeline.appliedCursor, id)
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

function isStreamKind(event: string): event is StreamKind {
  return event === 'task.updated' || event === 'attention.changed' || event === 'node.heartbeat'
}

function isKindPayload(kind: Exclude<StreamKind, 'task.updated'>, payload: unknown): boolean {
  if (kind === 'attention.changed') return isAttentionRecord(payload)
  return isHeartbeatPayload(payload)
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
    }
    return
  }
  const attentions = applyAttentionToOverlay(cache.attentions, cache.tasks, payload as AttentionRecord)
  if (attentions !== cache.attentions) {
    queryClient.setQueryData(TASKS_KEY, { ...cache, attentions, snapshot: false })
  }
}

/** Ingest one SSE frame into the caches. Never throws on bad frames. */
export function ingestStreamEvent(message: SSEMessage): void {
  ensureCockpitListeners()
  if (useSessionStore.getState().phase !== 'ready') return
  if (!isCursorString(message.id)) return
  const kind = message.event
  if (!isStreamKind(kind)) {
    advanceAppliedCursor(message.id)
    return
  }
  let payload: unknown
  try {
    payload = JSON.parse(message.data) as unknown
  } catch {
    advanceAppliedCursor(message.id)
    return
  }
  if (kind === 'task.updated') payload = parseTaskRecord(payload)
  if (kind === 'task.updated' ? payload === undefined : !isKindPayload(kind, payload)) {
    advanceAppliedCursor(message.id)
    return
  }
  // Already folded (e.g. replayed by a snapshot) — exact cursor compare.
  if (timeline.appliedCursor !== '' && compareCursors(message.id, timeline.appliedCursor) <= 0) return
  advanceAppliedCursor(message.id)
  if (kind === 'node.heartbeat') {
    applyHeartbeat(payload as HeartbeatPayload)
    return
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
  // Authoritative commit: fold the exact-cursor suffix from the in-flight
  // buffer (id > snapshot cursor). Keep the suffix until a snapshot covers it.
  const suffix = [...timeline.buffer.values()]
    .filter((event) => compareCursors(event.id, newData.cursor) > 0)
    .sort((a, b) => compareCursors(a.id, b.id))
  for (const [key, event] of timeline.buffer) {
    if (compareCursors(event.id, newData.cursor) <= 0) timeline.buffer.delete(key)
  }
  let tasks = mergeSnapshotTasks(base?.tasks, newData.tasks)
  let attentions: Record<string, AttentionRecord> = { ...(base?.attentions ?? newData.attentions) }
  let lastFoldedId = newData.cursor
  for (const bufferedEvent of suffix) {
    lastFoldedId = bufferedEvent.id
    if (bufferedEvent.kind === 'task.updated') {
      const task = bufferedEvent.payload as TaskRecord
      const merged = foldSseTask(tasks, task)
      if (merged !== tasks) attentions = pruneAttentionForTask(attentions, task)
      tasks = merged
    } else {
      attentions = applyAttentionToOverlay(attentions, tasks, bufferedEvent.payload as AttentionRecord)
    }
  }
  timeline.appliedCursor = maxCursor(maxCursor(timeline.appliedCursor, newData.cursor), lastFoldedId)
  timeline.cacheEpoch = newData.epoch
  attentions = pruneAttentionForSnapshot(attentions, tasks)
  recoveryActive = false
  setTasksResyncPending(false)
  return { tasks, cursor: newData.cursor, epoch: newData.epoch, snapshot: false, attentions }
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
  if (recoveryActive && resyncCursor === lastResyncCursor) return false
  lastResyncCursor = resyncCursor
  recoveryActive = true
  timeline.epoch += 1
  timeline.appliedCursor = ''
  timeline.cacheEpoch = -1
  timeline.buffer.clear()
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
  timeline.appliedCursor = ''
  timeline.cacheEpoch = -1
  timeline.buffer.clear()
  recoveryActive = false
  lastResyncCursor = ''
  lastNodeRefreshMs = 0
  lastAppliedHeartbeatMs = 0
  setTasksResyncPending(false)
}
