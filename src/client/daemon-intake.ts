/**
 * #195 daemon client APIs for DSH conversation soft alignment: DSH intake
 * create / append / promote and typed task steering. Thin wrappers over the
 * validated daemonRequestOp route; op names and payload shapes follow the
 * host allowlist (src/host/daemon-http.ts) and docs/contracts/daemon-api.
 */

import { daemonRequestOp, type DaemonTask } from './daemon-client.ts'

/** Wire Intake (POST /api/v1/intakes response). */
export interface DaemonIntake {
  id: string
  channel: string
  dsh_session_id?: string
  repo: string
  status: 'collecting' | 'promoted' | 'closed'
  messages?: Array<{ seq: number; author: string; text: string; created_at: string }>
  created_at: string
}

export interface DaemonPromoteResult {
  intake_id: string
  status: 'enqueued' | 'reconcile'
  /** Nullable per contract: enqueued/reconcile responses may not carry it. */
  task: { node_id: string; local_id: string; global_task_id: string } | null
  issue: { owner: string; repo: string; number: number; url?: string } | null
  parent_issue?: { owner: string; repo: string; number: number; url?: string } | null
}

export interface DaemonSteerResult {
  task: string
  kind: 'steering' | 'scope_change'
  accepted_at: string
}

function repoSplit(repo: string): { owner: string; name: string } {
  const idx = repo.indexOf('/')
  if (idx <= 0 || idx === repo.length - 1) throw new Error(`无效的仓库标识：${repo}`)
  return { owner: repo.slice(0, idx), name: repo.slice(idx + 1) }
}

/** Create a DSH-channel intake bound to the exact current dsh_session_id. */
export function apiDaemonIntakeCreate(
  repo: string,
  dshSessionId: string,
  options?: { idempotencyKey?: string },
): Promise<DaemonIntake> {
  const { owner, name } = repoSplit(repo)
  return daemonRequestOp<DaemonIntake>(
    'intake_create',
    { owner, repo: name, payload: { channel: 'dsh', repo, dsh_session_id: dshSessionId } },
    { idempotencyKey: options?.idempotencyKey },
  )
}

/** Append one discussion entry (the explicitly captured transcript) to an intake. */
export function apiDaemonIntakeMessage(
  repo: string,
  dshSessionId: string,
  intakeId: string,
  message: { author: string; text: string },
  options?: { idempotencyKey?: string },
): Promise<{ seq: number; author: string; text: string; created_at: string }> {
  const { owner, name } = repoSplit(repo)
  return daemonRequestOp<{ seq: number; author: string; text: string; created_at: string }>(
    'intake_messages',
    // Top-level dsh_session_id only: #190 host validates it against the
    // actual Intake's session; it never belongs in the upstream payload.
    { owner, repo: name, intake_id: intakeId, dsh_session_id: dshSessionId, payload: message },
    { idempotencyKey: options?.idempotencyKey },
  )
}

/** Explicit human approval only: dedupe → GitHub issue → enqueue (daemon side). */
export function apiDaemonIntakePromote(
  repo: string,
  dshSessionId: string,
  intakeId: string,
  promote: { title: string },
  options?: { idempotencyKey?: string },
): Promise<DaemonPromoteResult> {
  const { owner, name } = repoSplit(repo)
  return daemonRequestOp<DaemonPromoteResult>(
    'intake_promote',
    // Top-level dsh_session_id only: #190 host validates it against the
    // actual Intake's session; it never belongs in the upstream payload.
    { owner, repo: name, intake_id: intakeId, dsh_session_id: dshSessionId, payload: { title: promote.title } },
    { idempotencyKey: options?.idempotencyKey },
  )
}

/** Typed soft steering at the daemon task (running work), not the DSH session. */
export function apiDaemonTaskSteer(
  task: Pick<DaemonTask, 'global_task_id' | 'node_id' | 'local_id' | 'repo'>,
  steer: { kind: 'steering' | 'scope_change'; text: string },
  options?: { idempotencyKey?: string },
): Promise<DaemonSteerResult> {
  return daemonRequestOp<DaemonSteerResult>(
    'task_steer',
    {
      global_task_id: task.global_task_id,
      owner: task.repo.split('/')[0],
      repo: task.repo.split('/')[1],
      payload: { kind: steer.kind, text: steer.text },
    },
    { idempotencyKey: options?.idempotencyKey },
  )
}
