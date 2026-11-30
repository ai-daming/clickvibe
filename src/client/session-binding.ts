/**
 * #195 authoritative binding derivation (UI display only).
 *
 * The UI derives exclusively from the fresh snapshot: unhealthy nodes are
 * skipped and duplicate exact-session tasks/intakes fail visibly (never
 * silently pick the newest). No mutation gating reads any cache — pending
 * promote state lives separately in pending-handoff.ts.
 */

import type { DaemonSnapshot } from './daemon-client.ts'

export interface DerivedBinding {
  intake: { id: string; repo: string; status: string } | null
  task: {
    global_task_id: string
    repo: string
    status: string
    question: { question_id: string; question: string } | null
    canSteer: boolean
    canReply: boolean
  } | null
}

export type DerivedResult = { ok: true; binding: DerivedBinding } | { ok: false; reason: string }

function nodeUsable(node: DaemonSnapshot['nodes'][number]): boolean {
  return Boolean(node.ok) && node.node_info?.healthy !== false
}

/**
 * Authoritative derivation: unhealthy nodes are skipped; duplicate exact-
 * session tasks/intakes fail visibly (never silently pick the newest).
 */
export function deriveAuthoritativeBinding(snapshot: DaemonSnapshot, dshSessionId: string): DerivedResult {
  const intakes: Array<{ id: string; repo: string; status: string }> = []
  const tasks: NonNullable<DaemonSnapshot['nodes'][number]['tasks']> = []
  for (const node of snapshot.nodes) {
    if (!nodeUsable(node)) continue
    for (const candidate of node.intakes ?? []) {
      if (candidate.dsh_session_id === dshSessionId && candidate.status === 'collecting') {
        intakes.push({ id: candidate.id, repo: candidate.repo, status: candidate.status })
      }
    }
    for (const candidate of node.tasks ?? []) {
      if (candidate.dsh_session_id === dshSessionId) tasks.push(candidate)
    }
  }
  if (intakes.length > 1 || tasks.length > 1) {
    return { ok: false, reason: `会话 ${dshSessionId} 匹配到多个 Intake/任务，无法唯一确定绑定` }
  }
  const intake = intakes[0] ?? null
  const task = tasks[0]
  const actions = task?.available_actions ?? []
  return {
    ok: true,
    binding: {
      intake,
      task: task
        ? {
            global_task_id: task.global_task_id,
            repo: task.repo,
            status: task.status,
            question: task.question ?? null,
            canSteer: actions.includes('steer'),
            canReply: actions.includes('reply'),
          }
        : null,
    },
  }
}
