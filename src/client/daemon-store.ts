/**
 * Shared daemon state for the #194 board (#ISS-08).
 *
 * One DaemonWatcher instance lives for the whole plugin lifetime (started
 * from the apply effect in index.tsx while the overlay is closed); sidebar
 * and overlay subscriptions reuse it. Views subscribe via
 * useSyncExternalStore without owning the watcher.
 *
 * Offline semantics: the latest successful ONLINE snapshot is authoritative.
 * While a node is listed but unhealthy, its last-known tasks/intakes/attention
 * are merged into the display snapshot flagged stale (read-only UI); the next
 * successful online snapshot overwrites everything; removed nodes drop.
 */

import {
  DaemonWatcher,
  type DaemonSnapshot,
  type LegacyWishDetailData,
  type LegacyWishSummary,
  apiDaemonSnapshot,
  apiLegacyWishes,
  apiLegacyWishDetail,
  DaemonApiError,
} from './daemon-client.ts'
import {
  applyWaveEvent,
  collectAttention,
  collectingIntakes,
  countAttention,
  dedupeTasks,
  pruneWaveActivity,
  pruneWaveActivityForNode,
  type AttentionCount,
  type BoardAttentionItem,
  type BoardTasks,
  type WaveStoreState,
  groupByLane,
} from './board.ts'

export interface DaemonStoreState {
  /** Latest raw snapshot from the daemon (may contain unhealthy nodes). */
  snapshot: DaemonSnapshot | null
  /** Display snapshot: offline nodes contribute retained last-online data. */
  display: DaemonSnapshot
  loading: boolean
  streamError: string | null
  board: BoardTasks
  tasks: ReturnType<typeof dedupeTasks>
  attention: BoardAttentionItem[]
  intakes: ReturnType<typeof collectingIntakes>
  /** Same source the Attention lane renders; drives the sidebar badge. */
  attentionCount: AttentionCount
  wave: WaveStoreState
  /** Global task ids present in the latest snapshot from healthy nodes. */
  onlineTaskIds: Set<string>
  /** Tasks contributed by unhealthy nodes (stale / read-only). */
  staleTaskIds: Set<string>
  /** Node ids currently unhealthy (still listed, retained data shown stale). */
  offlineNodeIds: Set<string>
}

interface NodeRecord {
  tasks: NonNullable<DaemonSnapshot['nodes'][number]['tasks']>
  intakes: NonNullable<DaemonSnapshot['nodes'][number]['intakes']>
  attention: NonNullable<DaemonSnapshot['nodes'][number]['attention']>
}

const lastOnline = new Map<string, NodeRecord>()

function emptySnapshot(): DaemonSnapshot {
  return { nodes: [], stream_cursors: {}, generated_at: '' }
}

function mergedDisplay(snapshot: DaemonSnapshot): {
  display: DaemonSnapshot
  staleIds: Set<string>
  offlineIds: Set<string>
} {
  const nodes: DaemonSnapshot['nodes'] = []
  const staleIds = new Set<string>()
  const offlineIds = new Set<string>()
  for (const node of snapshot.nodes) {
    if (node.ok) {
      nodes.push(node)
      continue
    }
    offlineIds.add(node.node_id)
    const retained = lastOnline.get(node.node_id)
    if (!retained) {
      nodes.push(node) // keep the error visible, no data to retain
      continue
    }
    for (const task of retained.tasks) staleIds.add(task.global_task_id)
    nodes.push({ ...node, tasks: retained.tasks, intakes: retained.intakes, attention: retained.attention })
  }
  return { display: { ...snapshot, nodes }, staleIds, offlineIds }
}

let state: DaemonStoreState = {
  snapshot: null,
  display: emptySnapshot(),
  loading: true,
  streamError: null,
  board: { attention: [], running: [], queued: [], merged: [], terminal: [] },
  tasks: [],
  attention: [],
  intakes: [],
  attentionCount: { tasks: 0, intakes: 0, total: 0 },
  wave: { activity: new Map() },
  onlineTaskIds: new Set(),
  staleTaskIds: new Set(),
  offlineNodeIds: new Set(),
}

const listeners = new Set<() => void>()
let watcher: DaemonWatcher | null = null
let watcherRefs = 0

function emit(): void {
  for (const fn of listeners) fn()
}

function applyDerived(snapshot: DaemonSnapshot): void {
  // Update the last-online cache before merging: healthy nodes overwrite.
  for (const node of snapshot.nodes) {
    if (!node.ok) continue
    lastOnline.set(node.node_id, {
      tasks: node.tasks ?? [],
      intakes: node.intakes ?? [],
      attention: node.attention ?? [],
    })
  }
  // Nodes removed from the snapshot drop entirely.
  const listed = new Set(snapshot.nodes.map((n) => n.node_id))
  for (const nodeId of [...lastOnline.keys()]) {
    if (!listed.has(nodeId)) lastOnline.delete(nodeId)
  }

  const { display, staleIds, offlineIds } = mergedDisplay(snapshot)
  const prunedWave = pruneWaveActivity(state.wave, display)
  // Nodes that just went offline also lose their live wave activity.
  let wave = prunedWave
  for (const nodeId of offlineIds) wave = pruneWaveActivityForNode(wave, nodeId)

  const onlineTaskIds = new Set<string>()
  for (const node of snapshot.nodes) {
    // Explicitly unhealthy NodeInfo or probe failure means NOT online, even
    // if the node responded to the snapshot route.
    if (!node.ok || node.node_info?.healthy === false) continue
    for (const task of node.tasks ?? []) onlineTaskIds.add(task.global_task_id)
  }
  const tasks = dedupeTasks(display)
  state = {
    ...state,
    snapshot,
    display,
    loading: false,
    streamError: null,
    tasks,
    board: groupByLane(tasks),
    attention: collectAttention(display),
    intakes: collectingIntakes(display),
    attentionCount: countAttention(display),
    wave,
    onlineTaskIds,
    staleTaskIds: staleIds,
    offlineNodeIds: offlineIds,
  }
}

export function subscribeStore(cb: () => void): () => void {
  listeners.add(cb)
  acquireWatcher()
  return () => {
    listeners.delete(cb)
    releaseWatcher()
  }
}

export function getStoreState(): DaemonStoreState {
  return state
}

/** #196 registry mutation: reset one node's stream and refresh so fresh config (token rotation, base_url change) takes effect without duplicated streams. */
export function resetNodeAfterMutation(nodeId: string): void {
  watcher?.resetNode(nodeId)
}

function acquireWatcher(): void {
  watcherRefs += 1
  if (watcher) return
  watcher = new DaemonWatcher({
    fetchSnapshot: apiDaemonSnapshot,
    onUpdate: (snapshot) => {
      applyDerived(snapshot)
      emit()
    },
    onError: (message) => {
      // Snapshot errors are read-only: keep the last display state rendered
      // but treat every task as stale — nothing counts as online during a
      // failed snapshot.
      state = {
        ...state,
        loading: false,
        streamError: message,
        onlineTaskIds: new Set(),
        staleTaskIds: new Set(state.tasks.map((t) => t.global_task_id)),
      }
      emit()
    },
    onEvent: (nodeId, eventType, data) => {
      if (eventType === 'resync') {
        // Drop only that node's wave activity; the watcher refetches an
        // authoritative snapshot and reopens from the fresh cursor.
        const next = pruneWaveActivityForNode(state.wave, nodeId)
        if (next !== state.wave) {
          state = { ...state, wave: next }
          emit()
        }
        return
      }
      if (eventType !== 'wave.progress') return
      // Skip wave events for tasks absent from the latest online snapshot or
      // delivered from an offline node — never enrich from stale sources.
      const d = (typeof data === 'object' && data !== null ? data : {}) as { task?: unknown }
      const gid = typeof d.task === 'string' ? d.task : ''
      if (!gid || !state.onlineTaskIds.has(gid) || state.offlineNodeIds.has(nodeId)) return
      // Per-token wave events only enrich local activity; no refetch.
      const next = applyWaveEvent(state.wave, nodeId, data)
      if (next !== state.wave) {
        state = { ...state, wave: next }
        emit()
      }
    },
  })
}

function releaseWatcher(): void {
  watcherRefs -= 1
  if (watcherRefs > 0 || !watcher) return
  watcher.dispose()
  watcher = null
  // Keep last state rendered while nobody is subscribed; the badge stops.
}

// ---------------------------------------------------------------------------
// Legacy (read-only) history — fetched on demand, cached in-store
// ---------------------------------------------------------------------------

interface LegacyState {
  wishes: LegacyWishSummary[] | null
  error: string | null
  loadingDetail: Record<string, boolean>
  details: Record<string, LegacyWishDetailData | null>
  detailErrors: Record<string, string | undefined>
}

let legacy: LegacyState = {
  wishes: null,
  error: null,
  loadingDetail: {},
  details: {},
  detailErrors: {},
}

const legacyListeners = new Set<() => void>()

function emitLegacy(): void {
  for (const fn of legacyListeners) fn()
}

let legacyLoadingStarted = false

export function subscribeLegacy(cb: () => void): () => void {
  legacyListeners.add(cb)
  if (legacy.wishes === null && legacy.error === null && !legacyLoadingStarted) {
    legacyLoadingStarted = true
    void apiLegacyWishes()
      .then((data) => {
        legacy = { ...legacy, wishes: data.wishes, error: null }
        emitLegacy()
      })
      .catch((err) => {
        // Missing legacy DB means nothing ran locally: render as empty history.
        const missing = err instanceof DaemonApiError && err.code === 'not_found'
        legacy = {
          ...legacy,
          wishes: missing ? [] : null,
          error: missing ? null : err instanceof DaemonApiError ? err.message : String(err),
        }
        emitLegacy()
      })
  }
  return () => legacyListeners.delete(cb)
}

export function getLegacyState(): LegacyState {
  return legacy
}

export function loadLegacyDetail(wishId: string): void {
  if (legacy.details[wishId] !== undefined || legacy.detailErrors[wishId]) return
  legacy = { ...legacy, loadingDetail: { ...legacy.loadingDetail, [wishId]: true } }
  emitLegacy()
  void apiLegacyWishDetail(wishId)
    .then((detail) => {
      legacy = {
        ...legacy,
        details: { ...legacy.details, [wishId]: detail },
        loadingDetail: { ...legacy.loadingDetail, [wishId]: false },
      }
      emitLegacy()
    })
    .catch((err) => {
      legacy = {
        ...legacy,
        detailErrors: { ...legacy.detailErrors, [wishId]: err instanceof Error ? err.message : String(err) },
        loadingDetail: { ...legacy.loadingDetail, [wishId]: false },
      }
      emitLegacy()
    })
}

/** A successful write requests one coalesced authoritative refresh. */
export function refreshBoardAfterMutation(): void {
  watcher?.requestRefresh()
}
