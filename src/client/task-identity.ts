/**
 * #195 fresh-state task/Intake identity helpers (#195 review correction).
 *
 * Pure reads over ONE authoritative snapshot — no writes, no mutation from
 * cache. Semantics follow the staged daemon behavior:
 * - `dsh_control._bind_placeholder` binds original session/repo BEFORE
 *   admission and serialize keeps the same-session placeholder (status
 *   reconcile) visible while the own Intake is promoting;
 * - therefore an existing session task is only "settled" when NO active
 *   (collecting/promoting) Intake for the exact session+repo remains;
 * - ambiguity (multiple tasks, cross-repo) is a hard block; never pick newest;
 * - snapshot transport failures are retryable-unavailable, never proof of
 *   absence.
 */

import type { DaemonSnapshot, DaemonTask } from './daemon-client.ts'
import type { DaemonTaskDetail } from './daemon-client.ts'

export interface TaskRef {
  global_task_id: string
  node_id: string
  local_id: string
  repo: string
}

export function reposEqual(a: string, b: string): boolean {
  return a.toLowerCase() === b.toLowerCase()
}

export function taskRefOf(globalTaskId: string, repo: string): TaskRef | null {
  const idx = globalTaskId.indexOf(':')
  if (idx <= 0 || idx === globalTaskId.length - 1) return null
  return {
    global_task_id: globalTaskId,
    node_id: globalTaskId.slice(0, idx),
    local_id: globalTaskId.slice(idx + 1),
    repo,
  }
}

/** Node contributes only when online AND its NodeInfo is not unhealthy. */
function nodeUsable(node: DaemonSnapshot['nodes'][number]): boolean {
  return Boolean(node.ok) && node.node_info?.healthy !== false
}

export type FindResult =
  | { ok: true; task: TaskRef; status: string }
  | { ok: false; kind: 'missing' | 'ambiguous' | 'pending_placeholder' | 'unavailable'; reason: string }

/**
 * Session-bound task resolution from one snapshot. When the unique
 * same-repo candidate coexists with an active exact Intake, the phase is a
 * promote placeholder — pending, not settled.
 */
export function findSessionTask(snap: DaemonSnapshot, sessionId: string, repo: string): FindResult {
  const candidates: DaemonTask[] = []
  let crossRepo = false
  for (const node of snap.nodes ?? []) {
    if (!nodeUsable(node)) continue
    for (const task of node.tasks ?? []) {
      if (task.dsh_session_id !== sessionId) continue
      if (!reposEqual(task.repo, repo)) {
        crossRepo = true
        continue
      }
      candidates.push(task)
    }
  }
  if (candidates.length === 0 && crossRepo) {
    return {
      ok: false,
      kind: 'ambiguous',
      reason: '当前会话在新快照中只匹配到跨仓库任务，无法唯一确定目标；已拒绝写入',
    }
  }
  if (candidates.length === 0) return { ok: false, kind: 'missing', reason: '' }
  if (candidates.length > 1 || crossRepo) {
    return {
      ok: false,
      kind: 'ambiguous',
      reason: '当前会话在新快照中匹配到多个任务或跨仓库任务，无法唯一确定目标；已拒绝写入',
    }
  }
  // Unique candidate found.
  const ref = taskRefOf(candidates[0].global_task_id, candidates[0].repo)
  if (!ref) return { ok: false, kind: 'ambiguous', reason: '任务标识无法解析' }
  if (hasActiveExactIntake(snap, sessionId, repo)) {
    return {
      ok: false,
      kind: 'pending_placeholder',
      reason: '本会话的收集会话（Intake）仍在收集/放行中，任务处于占位阶段；保持待重试',
    }
  }
  return { ok: true, task: ref, status: candidates[0].status }
}

/** True when a collecting/promoting Intake for the exact session+repo exists. */
export function hasActiveExactIntake(snap: DaemonSnapshot, sessionId: string, repo: string): boolean {
  for (const node of snap.nodes ?? []) {
    if (!nodeUsable(node)) continue
    for (const intake of node.intakes ?? []) {
      if (intake.dsh_session_id === sessionId && reposEqual(intake.repo, repo)) {
        if (intake.status === 'collecting' || intake.status === 'promoting') return true
      }
    }
  }
  return false
}

/** Exact-id ownership check for a cached Intake breadcrumb (same rules). */
export function verifyIntakeOwningInSnap(
  snap: DaemonSnapshot,
  intakeId: string,
  sessionId: string,
  repo: string,
): boolean {
  const matches = (snap.nodes ?? [])
    .filter(nodeUsable)
    .flatMap((n) => n.intakes ?? [])
    .filter((intake) => intake.id === intakeId && intake.dsh_session_id === sessionId && reposEqual(intake.repo, repo))
  return matches.length === 1
}

/**
 * task_get detail must confirm the exact identity (global id, session,
 * canonical repo) before any steer/reply — never act on stale identity.
 */
export async function loadVerifiedTaskDetail(
  taskGet: (task: TaskRef) => Promise<DaemonTaskDetail>,
  task: TaskRef,
  sessionId: string,
): Promise<{ ok: true; task: DaemonTask } | { ok: false; kind: 'blocked' | 'failed'; reason: string }> {
  let detail: DaemonTask
  try {
    detail = await taskGet(task)
  } catch (err) {
    return {
      ok: false,
      kind: 'failed',
      reason: `无法读取任务详情：${err instanceof Error ? err.message : String(err)}`,
    }
  }
  if (
    detail.global_task_id !== task.global_task_id ||
    detail.dsh_session_id !== sessionId ||
    !reposEqual(detail.repo, task.repo)
  ) {
    return { ok: false, kind: 'blocked', reason: '任务详情与目标身份不一致（可能已过期），已拒绝操作' }
  }
  return { ok: true, task: detail }
}

/** Unique fresh task candidate for steering/reply entry points. */
export function uniqueFreshTask(
  snap: DaemonSnapshot,
  sessionId: string,
): { ok: true; task: TaskRef } | { ok: false; kind: 'blocked' | 'failed'; reason: string } {
  const candidates: DaemonTask[] = []
  let repo: string | undefined
  for (const node of snap.nodes ?? []) {
    if (!nodeUsable(node)) continue
    for (const task of node.tasks ?? []) {
      if (task.dsh_session_id !== sessionId) continue
      if (repo && !reposEqual(repo, task.repo)) {
        return { ok: false, kind: 'blocked', reason: '当前会话匹配到跨仓库任务，无法唯一确定目标' }
      }
      repo = repo ?? task.repo
      candidates.push(task)
    }
  }
  if (candidates.length === 0) {
    return { ok: false, kind: 'blocked', reason: '最新在线快照中未找到绑定到当前会话的任务' }
  }
  if (candidates.length > 1) {
    return { ok: false, kind: 'blocked', reason: '当前会话匹配到多个任务，无法唯一确定目标；已拒绝写入' }
  }
  const ref = taskRefOf(candidates[0].global_task_id, repo!)
  if (!ref) return { ok: false, kind: 'blocked', reason: '任务标识无法解析' }
  return { ok: true, task: ref }
}
