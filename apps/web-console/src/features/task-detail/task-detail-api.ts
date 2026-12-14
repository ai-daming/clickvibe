/**
 * Data layer for the task detail page: session-guarded reads and
 * one-attempt idempotent writes against the daemon control API.
 *
 * Invariants (AGENTS.md):
 * - Reads may retry on transient failures; writes never retry. An uncertain
 *   write outcome is reconciled by the caller (same Idempotency-Key on an
 *   explicit repetition of the same guarded intent, then snapshot refresh).
 * - Requests carry no Authorization header: the session cookie travels via
 *   same-origin credentials only.
 * - 401 that survives to the result expires the session; everything else is
 *   a bounded, redacted, panel-local failure.
 */

import type { QueryClient } from '@tanstack/react-query'
import { skipToken, useQuery } from '@tanstack/react-query'
import {
  type ApiFailure,
  asApiFailure,
  describeSessionFailure,
  knownStatusBodyFailure,
  networkFailure,
  parseDaemonError,
} from '@/lib/api-error'
import { createRequestDeadline, getJson, NODE_INFO_TIMEOUT_MS, raceWithDeadline } from '@/lib/http'
import {
  readAttentionRefs,
  readDeliveryHistory,
  readExternalWait,
  readPartialDelivery,
  readTaskBranches,
} from '@/lib/wire-fields'
import { useSessionStore } from '@/session/store'
import type {
  ApprovalPaths,
  MailboxMessage,
  TaskActor,
  TaskAttention,
  TaskDetailData,
  TaskRun,
  TaskSnapshot,
} from './task-detail-model'

// ---------------------------------------------------------------------------
// Query keys
// ---------------------------------------------------------------------------

export const taskDetailKey = (taskId: string) => ['tasks', taskId, 'detail'] as const
export const taskActorsKey = (taskId: string) => ['tasks', taskId, 'actors'] as const

/** Refresh the task snapshot and the actor/mailbox panel after writes or conflicts. */
export function invalidateTaskQueries(cache: QueryClient, taskId: string): void {
  void cache.invalidateQueries({ queryKey: taskDetailKey(taskId) })
  void cache.invalidateQueries({ queryKey: taskActorsKey(taskId) })
}

// ---------------------------------------------------------------------------
// GET /api/v1/tasks/{id}
// ---------------------------------------------------------------------------

export async function fetchTaskDetail(
  taskId: string,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<TaskDetailData> {
  const data = await getJson<unknown>({
    path: `/api/v1/tasks/${encodeURIComponent(taskId)}`,
    fetchImpl,
    signal,
  })
  if (!isTaskDetail(data) || data.id !== taskId) {
    throw {
      kind: 'malformed',
      status: 200,
      message: 'The task snapshot was missing required fields.',
    } satisfies ApiFailure
  }
  const { attention } = data
  return {
    ...data,
    ...readTaskBranches(data),
    external_wait: readExternalWait(data.external_wait),
    partial_delivery: readPartialDelivery(data.partial_delivery),
    delivery_history: readDeliveryHistory(data.delivery_history),
    attention: attention && {
      ...attention,
      prompt_text: typeof attention.prompt_text === 'string' ? attention.prompt_text : '',
      external_refs: readAttentionRefs(attention.external_refs),
    },
  }
}

function isTaskDetail(value: unknown): value is TaskDetailData {
  if (!isTaskSnapshot(value)) return false
  const detail = value as unknown as Record<string, unknown>
  const runs = detail.runs
  if (!Array.isArray(runs) || !runs.every(isTaskRun)) return false
  const attention = detail.attention
  if (attention === null) return true
  return (
    typeof attention === 'object' &&
    attention !== null &&
    typeof (attention as TaskAttention).id === 'number' &&
    typeof (attention as TaskAttention).revision === 'number' &&
    typeof (attention as TaskAttention).kind === 'string'
  )
}

function isTaskSnapshot(value: unknown): value is TaskSnapshot {
  if (typeof value !== 'object' || value === null) return false
  const task = value as Partial<TaskSnapshot>
  return (
    typeof task.id === 'string' &&
    task.id !== '' &&
    typeof task.state === 'string' &&
    typeof task.revision === 'number' &&
    typeof task.title === 'string' &&
    typeof task.repo === 'string' &&
    Array.isArray(task.depends_on) &&
    Array.isArray(task.steering) &&
    typeof task.created_at === 'string' &&
    typeof task.updated_at === 'string'
  )
}

function isTaskRun(value: unknown): value is TaskRun {
  if (typeof value !== 'object' || value === null) return false
  const run = value as Partial<TaskRun>
  // Only fields the page actually renders are required; private/unused run
  // fields (session_id, pid, process_start_time, paths, workspace) must not
  // gate validation.
  return (
    typeof run.id === 'number' &&
    typeof run.task_id === 'string' &&
    typeof run.status === 'string' &&
    typeof run.backend === 'string' &&
    typeof run.started_at === 'string' &&
    Array.isArray(run.target_files) &&
    Array.isArray(run.changed_files)
  )
}

// ---------------------------------------------------------------------------
// GET /api/v1/tasks/{id}/actors
// ---------------------------------------------------------------------------

export interface TaskActorsData {
  task_id: string
  actors: TaskActor[]
  mailbox: MailboxMessage[]
}

export async function fetchTaskActors(
  taskId: string,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<TaskActorsData> {
  const data = await getJson<unknown>({
    path: `/api/v1/tasks/${encodeURIComponent(taskId)}/actors`,
    fetchImpl,
    signal,
  })
  if (!isTaskActors(data)) {
    throw {
      kind: 'malformed',
      status: 200,
      message: 'The actor panel snapshot was missing required fields.',
    } satisfies ApiFailure
  }
  return data
}

function isTaskActors(value: unknown): value is TaskActorsData {
  if (typeof value !== 'object' || value === null) return false
  const data = value as Partial<TaskActorsData>
  return (
    typeof data.task_id === 'string' &&
    Array.isArray(data.actors) &&
    Array.isArray(data.mailbox) &&
    data.actors.every(
      (actor) => typeof actor === 'object' && actor !== null && typeof (actor as TaskActor).id === 'string',
    ) &&
    data.mailbox.every(
      (message) =>
        typeof message === 'object' && message !== null && typeof (message as MailboxMessage).id === 'number',
    )
  )
}

// ---------------------------------------------------------------------------
// GET /api/v1/tasks/{id}/approval-paths/{revision}
// ---------------------------------------------------------------------------

/** Validate optional evidence separately so it cannot invalidate a task snapshot. */
export function readApprovalPathsPreview(value: unknown): ApprovalPaths | null {
  if (typeof value !== 'object' || value === null) return null
  const candidate = value as Partial<ApprovalPaths>
  const { paths, total } = candidate
  if (
    !Array.isArray(paths) ||
    !paths.every((path) => typeof path === 'string') ||
    typeof total !== 'number' ||
    !Number.isSafeInteger(total) ||
    total <= 0 ||
    paths.length > total
  )
    return null
  return { paths, total }
}

/** Read the unpaged saved list for an attention revision in one cookie-authenticated attempt. */
export async function fetchApprovalPaths(
  taskId: string,
  revision: number,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<ApprovalPaths> {
  const data = await getJson<unknown>({
    path: `/api/v1/tasks/${encodeURIComponent(taskId)}/approval-paths/${revision}`,
    fetchImpl,
    signal,
  })
  const evidence = readApprovalPathsPreview(data)
  if (evidence === null || evidence.paths.length !== evidence.total) {
    throw {
      kind: 'malformed',
      status: 200,
      message: 'The protected-path list was incomplete or malformed.',
    } satisfies ApiFailure
  }
  return evidence
}

// ---------------------------------------------------------------------------
// POST writes: reply/steer direct endpoints, actions via /actions/{action}
// ---------------------------------------------------------------------------

const WRITE_ENDPOINTS: ReadonlySet<string> = new Set([
  'reply',
  'steer',
  'approve_merge',
  'resume',
  'resolve_unmerged',
  'cancel',
  'review_takeover',
  'continue',
])

export interface TaskActionInput {
  taskId: string
  /** reply|steer hit /tasks/{id}/{endpoint}; others hit /tasks/{id}/actions/{endpoint}. */
  endpoint: string
  /** Byte-exact serialized JSON body (stable key order for key replays). */
  body: string
  idempotencyKey: string
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
}

/**
 * Apply one human action. Exactly one attempt is made: no retries, no
 * backoff — the caller owns reconciliation of uncertain outcomes. Failures
 * surface as bounded, redacted ApiFailures.
 */
export async function postTaskAction({
  taskId,
  endpoint,
  body,
  idempotencyKey,
  fetchImpl = fetch,
  signal,
}: TaskActionInput): Promise<TaskSnapshot> {
  if (!WRITE_ENDPOINTS.has(endpoint)) {
    throw { kind: 'malformed', status: 400, message: `Unsupported task action ${endpoint}.` } satisfies ApiFailure
  }
  if (signal?.aborted) throw signal.reason
  const path =
    endpoint === 'reply' || endpoint === 'steer'
      ? `/api/v1/tasks/${encodeURIComponent(taskId)}/${endpoint}`
      : `/api/v1/tasks/${encodeURIComponent(taskId)}/actions/${endpoint}`
  const deadline = createRequestDeadline(NODE_INFO_TIMEOUT_MS, signal)
  try {
    let pending: Promise<Response> | undefined
    let response: Response
    try {
      pending = fetchImpl(path, {
        method: 'POST',
        headers: {
          Accept: 'application/json',
          'Content-Type': 'application/json',
          'Idempotency-Key': idempotencyKey,
        },
        body,
        signal: deadline.signal,
        // Cookie-authenticated write: same-origin credentials only, no
        // Authorization header.
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
      })
      response = await raceWithDeadline(pending, deadline)
    } catch (cause: unknown) {
      if (pending !== undefined) {
        void pending
          .then((settled) => {
            void settled.body?.cancel().catch(() => {})
          })
          .catch(() => {})
      }
      if (signal?.aborted) throw cause
      if (deadline.timedOut) {
        throw {
          kind: 'network',
          cause: `timed out after ${NODE_INFO_TIMEOUT_MS / 1000}s (request deadline)`,
        } satisfies ApiFailure
      }
      throw networkFailure(cause)
    }

    let bodyText: string
    try {
      bodyText = await raceWithDeadline(response.text(), deadline)
    } catch (cause: unknown) {
      if (signal?.aborted) throw cause
      const failure = knownStatusBodyFailure(response.status, cause)
      if (response.ok && failure.kind === 'server') {
        throw { kind: 'malformed', status: response.status, message: failure.message } satisfies ApiFailure
      }
      throw failure
    }
    if (!response.ok) {
      throw parseDaemonError(response.status, bodyText)
    }
    let parsed: unknown
    try {
      parsed = JSON.parse(bodyText)
    } catch {
      // The action may have applied even when the envelope is unreadable.
      throw {
        kind: 'malformed',
        status: response.status,
        message: 'Expected a JSON task envelope.',
      } satisfies ApiFailure
    }
    const task = typeof parsed === 'object' && parsed !== null ? (parsed as { task?: unknown }).task : undefined
    if (!isTaskSnapshot(task)) {
      throw {
        kind: 'malformed',
        status: response.status,
        message: 'The task envelope was missing required fields.',
      } satisfies ApiFailure
    }
    return task
  } finally {
    deadline.dispose()
  }
}

// ---------------------------------------------------------------------------
// Session-guarded query hooks (mirrors api/use-node-info.ts conventions)
// ---------------------------------------------------------------------------

function guardUnauthorized(cause: unknown, sessionId: number, signal: AbortSignal): never {
  const failure = asApiFailure(cause)
  const session = useSessionStore.getState()
  // Only a live, ready session may be expired: late 401s from an aborted or
  // superseded session must never tear down the current one.
  if (
    !signal.aborted &&
    failure.kind === 'unauthorized' &&
    session.phase === 'ready' &&
    session.sessionId === sessionId
  ) {
    session.expire(describeSessionFailure(failure))
  }
  throw cause
}

export function createTaskDetailQueryFn(sessionId: number, taskId: string, fetchImpl?: typeof fetch) {
  return async ({ signal }: { signal: AbortSignal }): Promise<TaskDetailData> => {
    try {
      return await fetchTaskDetail(taskId, fetchImpl, signal)
    } catch (cause) {
      guardUnauthorized(cause, sessionId, signal)
    }
  }
}

export function createTaskActorsQueryFn(sessionId: number, taskId: string, fetchImpl?: typeof fetch) {
  return async ({ signal }: { signal: AbortSignal }): Promise<TaskActorsData> => {
    try {
      return await fetchTaskActors(taskId, fetchImpl, signal)
    } catch (cause) {
      guardUnauthorized(cause, sessionId, signal)
    }
  }
}

/** Task + runs + open attention snapshot. Retries per the app-wide policy. */
export function useTaskDetail(taskId: string) {
  const phase = useSessionStore((state) => state.phase)
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: taskDetailKey(taskId),
    queryFn: phase === 'ready' ? createTaskDetailQueryFn(sessionId, taskId) : skipToken,
  })
}

/**
 * Actor/mailbox snapshot. Panel-local failures with manual retry only: no
 * automatic retries, so the panel never flaps behind the user's back.
 */
export function useTaskActors(taskId: string) {
  const phase = useSessionStore((state) => state.phase)
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: taskActorsKey(taskId),
    queryFn: phase === 'ready' ? createTaskActorsQueryFn(sessionId, taskId) : skipToken,
    retry: false,
  })
}

/** Fresh idempotency key: randomUUID when available, else a v4 UUID from crypto.getRandomValues (HTTP contexts). */
export function createActionIdempotencyKey(): string {
  const source = globalThis.crypto
  if (typeof source.randomUUID === 'function') return source.randomUUID()
  const bytes = new Uint8Array(16)
  source.getRandomValues(bytes)
  bytes[6] = (bytes[6]! & 0x0f) | 0x40
  bytes[8] = (bytes[8]! & 0x3f) | 0x80
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('')
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`
}
