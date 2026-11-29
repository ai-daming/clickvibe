/**
 * Pure board state + classification helpers for the #194 kanban (#ISS-08).
 * No JSX/TSX: importable from the built-in Node test runner.
 *
 * Lane classification, attention counting (shared source for lane + badge),
 * and bounded per-task wave activity are all derived from complete snapshots
 * treated as authoritative — live SSE events only enrich wave activity.
 */

import type { DaemonIntakeSummary, DaemonSnapshot, DaemonTask } from './daemon-client.ts'

export type BoardLane = 'attention' | 'running' | 'queued' | 'merged' | 'terminal'

export const LANE_ORDER: readonly BoardLane[] = ['attention', 'running', 'queued', 'merged', 'terminal']

export const LANE_LABELS: Record<BoardLane, string> = {
  attention: '需要我 Attention',
  running: '无人值守中 Running',
  queued: '排队与等依赖',
  merged: '近期交付 Merged',
  terminal: '已终止 / 未知状态',
}

const LANE_BY_STATUS: Record<string, BoardLane> = {
  awaiting_reply: 'attention',
  blocked: 'attention',
  reconcile: 'attention',
  ready_to_merge: 'attention',
  unknown: 'attention',
  running: 'running',
  spec: 'running',
  review: 'running',
  queued: 'queued',
  waiting_dependency: 'queued',
  merged: 'merged',
  failed: 'terminal',
  cancelled: 'terminal',
}

/**
 * Four explicit lanes; failed/cancelled and unrecognized future statuses land
 * in `terminal` so they stay visible without counting as merged or running.
 * Spec/review in progress count as Running.
 */
export function classifyLane(status: string): BoardLane {
  // Object.hasOwn guard: prototype names like 'toString' must not resolve.
  return Object.hasOwn(LANE_BY_STATUS, status) ? LANE_BY_STATUS[status] : 'terminal'
}

export interface BoardAttentionItem {
  globalTaskId: string
  level: string
  reason: string
  since?: string
  /** True when derived from task status/question rather than an attention[] entry. */
  derived: boolean
}

/**
 * Single attention source used by BOTH the Attention lane and the badge:
 * snapshot `attention[]` entries first, then per-task derivation for any
 * task status in the attention set not already covered (dedupe by global
 * task id). Pending collecting intakes are appended separately by
 * `countAttention` and never double-counted against tasks.
 */
export function collectAttention(snapshot: DaemonSnapshot): BoardAttentionItem[] {
  const byTask = new Map<string, BoardAttentionItem>()
  // Server attention entries count only per node, and only for IDs present in
  // THAT node's tasks list (absent/expired identifiers never count).
  for (const node of snapshot.nodes) {
    const knownIds = new Set((node.tasks ?? []).map((t) => t.global_task_id))
    for (const entry of node.attention ?? []) {
      if (!isAttentionLevel(entry.level) || !knownIds.has(entry.task)) continue
      if (!byTask.has(entry.task)) {
        byTask.set(entry.task, {
          globalTaskId: entry.task,
          level: entry.level,
          reason: entry.reason,
          since: entry.since,
          derived: false,
        })
      }
    }
  }
  for (const task of allTasks(snapshot)) {
    const derived = deriveAttention(task)
    if (!derived) continue
    const existing = byTask.get(task.global_task_id)
    if (existing) {
      // Prefer the server summary (it carries question/reason context).
      continue
    }
    byTask.set(task.global_task_id, derived)
  }
  return [...byTask.values()]
}

function isAttentionLevel(level: string): boolean {
  return ['awaiting_reply', 'blocked', 'reconcile', 'ready_to_merge', 'unknown'].includes(level)
}

/** Attention from task fields: status + pending question/block_reason. */
function deriveAttention(task: DaemonTask): BoardAttentionItem | null {
  if (task.question) {
    return {
      globalTaskId: task.global_task_id,
      level: 'awaiting_reply',
      reason: task.question.question,
      since: task.updated_at,
      derived: true,
    }
  }
  if (task.status === 'blocked') {
    return {
      globalTaskId: task.global_task_id,
      level: 'blocked',
      reason: task.block_reason ?? '执行/审查失败，需人裁决',
      since: task.updated_at,
      derived: true,
    }
  }
  if (['awaiting_reply', 'ready_to_merge', 'reconcile', 'unknown'].includes(task.status)) {
    return {
      globalTaskId: task.global_task_id,
      level: task.status,
      reason: reasonForStatus(task.status),
      since: task.updated_at,
      derived: true,
    }
  }
  return null
}

function reasonForStatus(status: string): string {
  switch (status) {
    case 'awaiting_reply':
      return 'Spec 阻塞问题等待答复'
    case 'ready_to_merge':
      return '待审批合并'
    case 'reconcile':
      return 'GitHub 写结果未知，对账中'
    default:
      return '远端状态未知待探测'
  }
}

export interface AttentionCount {
  /** Deduped by global task id with distinct nodes. */
  tasks: number
  /** Pending collecting intakes (counted once each, never merged into tasks). */
  intakes: number
  total: number
}

/** Badge count source: same items the Attention lane renders, plus intakes. */
export function countAttention(snapshot: DaemonSnapshot): AttentionCount {
  const tasks = collectAttention(snapshot).length
  const intakes = collectingIntakes(snapshot).length
  return { tasks, intakes, total: tasks + intakes }
}

/** Collecting intakes across nodes, deduped by intake id (node-qualified). */
export function collectingIntakes(snapshot: DaemonSnapshot): Array<DaemonIntakeSummary & { node_id: string }> {
  const seen = new Set<string>()
  const out: Array<DaemonIntakeSummary & { node_id: string }> = []
  for (const node of snapshot.nodes) {
    for (const intake of node.intakes ?? []) {
      if (intake.status !== 'collecting') continue
      const key = `${node.node_id}:${intake.id}`
      if (seen.has(key)) continue
      seen.add(key)
      out.push({ ...intake, node_id: node.node_id })
    }
  }
  return out.sort((a, b) => b.created_at.localeCompare(a.created_at))
}

/** Deduped tasks across nodes (global id is identity), snapshot-ordered. */
export function dedupeTasks(snapshot: DaemonSnapshot): DaemonTask[] {
  const seen = new Set<string>()
  const out: DaemonTask[] = []
  for (const node of snapshot.nodes) {
    for (const task of node.tasks ?? []) {
      if (seen.has(task.global_task_id)) continue
      seen.add(task.global_task_id)
      out.push(task)
    }
  }
  return out.sort((a, b) => (b.updated_at ?? '').localeCompare(a.updated_at ?? ''))
}

export type BoardTasks = Record<BoardLane, DaemonTask[]>

export function groupByLane(tasks: DaemonTask[]): BoardTasks {
  const board: BoardTasks = { attention: [], running: [], queued: [], merged: [], terminal: [] }
  for (const task of tasks) board[classifyLane(task.status)].push(task)
  return board
}

function allTasks(snapshot: DaemonSnapshot): DaemonTask[] {
  const out: DaemonTask[] = []
  for (const node of snapshot.nodes) for (const task of node.tasks ?? []) out.push(task)
  return out
}

// ---------------------------------------------------------------------------
// Bounded per-task wave activity (live SSE only; never triggers refetch)
// ---------------------------------------------------------------------------

export interface WaveActivity {
  /** Global task id from the event payload (e.g. "fusion-node-a:t-44"). */
  globalTaskId: string
  wave: number
  turn: number
  file?: string
  bash?: string
  tokens: { input: number; output: number; cache?: number }
  /** Only set when the event supplied a valid duration_ms; never fabricated. */
  duration_ms?: number
  /** Origin node the SSE stream came from; must match the payload task prefix. */
  node_id: string
  ts: string
}

export const MAX_ACTIVITY_PER_TASK = 30

export interface WaveStoreState {
  /** global task id → most recent activities (oldest first, bounded). */
  activity: Map<string, WaveActivity[]>
}

/**
 * Applies one wave.progress event. The payload `task` is the authoritative
 * global id; `nodeId` records which node stream delivered it. Returns a new
 * state only when the event is well-formed; unknown/stale ids are dropped
 * later by `pruneWaveActivity` on the next authoritative snapshot.
 */
export function applyWaveEvent(state: WaveStoreState, nodeId: string, data: unknown): WaveStoreState {
  if (typeof data !== 'object' || data === null) return state
  const d = data as Record<string, unknown>
  if (typeof d.task !== 'string' || d.task.indexOf(':') <= 0) return state
  // Per-node wave payloads must carry the origin node prefix; drop otherwise.
  if (d.task.slice(0, d.task.indexOf(':')) !== nodeId) return state
  // Contract requires wave + turn + tokens.input/output; consume only valid
  // finite nonnegative values — never fabricate zeros from malformed events.
  const isCount = (v: unknown): v is number => typeof v === 'number' && Number.isFinite(v) && v >= 0
  if (!isCount(d.wave) || !isCount(d.turn)) return state
  const tokensRaw = (typeof d.tokens === 'object' && d.tokens !== null ? d.tokens : {}) as Record<string, unknown>
  if (!isCount(tokensRaw.input) || !isCount(tokensRaw.output)) return state
  const activity: WaveActivity = {
    globalTaskId: d.task,
    wave: d.wave,
    turn: d.turn,
    file: typeof d.file === 'string' ? d.file : undefined,
    bash: typeof d.bash === 'string' ? d.bash : undefined,
    tokens: {
      input: tokensRaw.input,
      output: tokensRaw.output,
      cache: isCount(tokensRaw.cache) ? tokensRaw.cache : undefined,
    },
    duration_ms: typeof d.duration_ms === 'number' && Number.isFinite(d.duration_ms) ? d.duration_ms : undefined,
    node_id: nodeId,
    ts: typeof d.ts === 'string' ? d.ts : new Date().toISOString(),
  }
  const activityMap = new Map(state.activity)
  const list = [...(activityMap.get(activity.globalTaskId) ?? []), activity]
  activityMap.set(activity.globalTaskId, list.slice(-MAX_ACTIVITY_PER_TASK))
  return { activity: activityMap }
}

/**
 * Snapshot apply: drop activity for tasks no longer present (removed nodes /
 * finished tasks) so stale gap activity never lingers. Complete snapshots
 * are authoritative; per-token events never cause a whole-board refetch.
 */
export function pruneWaveActivity(state: WaveStoreState, snapshot: DaemonSnapshot): WaveStoreState {
  const live = new Set<string>()
  for (const node of snapshot.nodes) for (const task of node.tasks ?? []) live.add(task.global_task_id)
  let changed = false
  const activityMap = new Map<string, WaveActivity[]>()
  for (const [id, list] of state.activity) {
    if (live.has(id)) activityMap.set(id, list)
    else changed = true
  }
  return changed ? { activity: activityMap } : state
}

/** Resync / offline: drop wave activity only for tasks of that one node. */
export function pruneWaveActivityForNode(state: WaveStoreState, nodeId: string): WaveStoreState {
  const prefix = `${nodeId}:`
  let changed = false
  const activityMap = new Map<string, WaveActivity[]>()
  for (const [id, list] of state.activity) {
    if (id.startsWith(prefix)) {
      changed = true
      continue
    }
    activityMap.set(id, list)
  }
  return changed ? { activity: activityMap } : state
}

export function latestActivity(state: WaveStoreState, globalTaskId: string): WaveActivity | undefined {
  const list = state.activity.get(globalTaskId)
  return list && list.length > 0 ? list[list.length - 1] : undefined
}

/** Duration if derivable: from the first timeline entry to updated_at. */
export function taskDuration(task: DaemonTask): string | null {
  const first = task.timeline?.[0]?.ts
  const last = task.updated_at
  if (!first || !last) return null
  const ms = Date.parse(last) - Date.parse(first)
  if (!Number.isFinite(ms) || ms < 0) return null
  const minutes = Math.floor(ms / 60_000)
  if (minutes < 60) return `${minutes} 分钟`
  return `${Math.floor(minutes / 60)} 小时 ${minutes % 60} 分钟`
}
