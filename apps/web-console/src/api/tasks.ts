import type { ApiFailure } from '@/lib/api-error'
import { getJson } from '@/lib/http'
import {
  type ExternalWait,
  type PartialDelivery,
  readAttentionRefs,
  readExternalWait,
  readPartialDelivery,
  readTaskBranches,
} from '@/lib/wire-fields'

export const TASKS_PATH = '/api/v1/tasks'
const TASKS_TIMEOUT_MS = 30_000

/**
 * `GET /api/v1/tasks` snapshot plus the exact stream cursor it was taken at.
 * The daemon's cursor is a non-negative int64 rendered as a decimal string;
 * it must never pass through a JS number.
 */
export interface TasksSnapshot {
  /** Go nil slices marshal as null; normalized to an empty array here. */
  tasks: TaskRecord[]
  streamCursor: string
}

/** Only the fields the cockpit renders; the rest of the wire payload is ignored. */
export interface TaskRecord {
  id: string
  issue_key: string
  repo: string
  issue_number: number
  title: string
  state: string
  /** Head branch the task works on; '' when unbound or absent on the wire. */
  branch: string
  /**
   * Issue-declared base branch override; '' (or absent) means no valid
   * declaration, never a specific branch. Rendering prefers the persisted
   * effective_base_branch when present.
   */
  base_branch?: string | undefined
  /** Fixed safe reason set when the declaration was malformed; '' otherwise. */
  base_branch_error?: string | undefined
  /** Persisted, validated target branch. */
  effective_base_branch?: string | undefined
  /**
   * Repository default target branch as of this read; omitted when absent,
   * empty or malformed on the wire. Display fallback only — after the bound
   * target and a valid explicit declaration, never an approval guard.
   */
  default_base_branch?: string | undefined
  /**
   * Optional external-wait overlay on a task in the ordinary `queued` state.
   * Absent (or malformed — dropped) for every task that is not externally
   * waiting; the record itself never depends on it.
   */
  external_wait?: ExternalWait | undefined
  /**
   * Optional partial-delivery record: present only when the human agreed this
   * round delivers only part of the source Issue. A merged task carrying it is
   * a partial delivery — the source Issue stays open and work remains — not a
   * finished requirement; malformed projections drop like external_wait.
   */
  partial_delivery?: PartialDelivery | undefined
  pr_number: number
  pr_url: string
  created_at: string
  updated_at: string
  revision: number
}

export interface AttentionRecord {
  id: number
  task_id: string
  kind: string
  status: 'open' | 'resolved'
  prompt_text: string
  external_refs?: Record<string, string> | undefined
  /** Task revision the attention was created at (guards replay order). */
  revision: number
}

/** Cache entry for the single shared tasks query (`GET /api/v1/tasks`). */
export interface TasksCacheData {
  tasks: TaskRecord[]
  /** Exact cursor string of the snapshot this array was built from. */
  cursor: string
  /** Timeline epoch the content belongs to (bumped on every resync). */
  epoch: number
  /** True while the content came straight from a GET and awaits merge. */
  snapshot: boolean
  /** Attention overlay by task id; entries with status 'resolved' are tombstones. */
  attentions: Record<string, AttentionRecord>
}

/** Task states whose open attention means a human decision is pending. */
export const ATTENTION_STATES: readonly string[] = ['needs_input', 'ready_to_merge', 'reconcile']

/** States after which no open attention can exist. */
export const TERMINAL_TASK_STATES: readonly string[] = ['merged', 'cancelled']

export const TASK_STATES: readonly string[] = [
  'waiting_deps',
  'queued',
  'running',
  'needs_input',
  'reviewing',
  'ready_to_merge',
  'merging',
  'merged',
  'reconcile',
  'cancelled',
]

export function isAttentionState(state: string): boolean {
  return ATTENTION_STATES.includes(state)
}

export function isTerminalTaskState(state: string): boolean {
  return TERMINAL_TASK_STATES.includes(state)
}

export const TASKS_KEY = ['tasks', 'list'] as const

/**
 * Exact int64 cursor helpers. Cursors are decimal digit strings of at most 19
 * digits; comparisons pad to equal length so `'9' < '10'` holds lexically.
 */
/** int64 cursors are decimal digit strings within the signed range. */
const CURSOR_MAX = '9223372036854775807'

export function isCursorString(value: unknown): value is string {
  if (typeof value !== 'string' || !/^\d{1,19}$/.test(value)) return false
  const digits = value.replace(/^0+(?=\d)/, '')
  return digits.length < CURSOR_MAX.length || digits <= CURSOR_MAX
}

export function compareCursors(a: string, b: string): number {
  const left = a.padStart(19, '0')
  const right = b.padStart(19, '0')
  return left === right ? 0 : left < right ? -1 : 1
}

export function maxCursor(a: string, b: string): string {
  return compareCursors(a, b) >= 0 ? a : b
}

function isTaskRecord(value: unknown): value is TaskRecord {
  if (typeof value !== 'object' || value === null) return false
  const task = value as Record<string, unknown>
  return (
    typeof task.id === 'string' &&
    task.id !== '' &&
    typeof task.issue_key === 'string' &&
    typeof task.repo === 'string' &&
    typeof task.title === 'string' &&
    typeof task.issue_number === 'number' &&
    Number.isSafeInteger(task.issue_number) &&
    typeof task.state === 'string' &&
    typeof task.created_at === 'string' &&
    typeof task.updated_at === 'string' &&
    typeof task.revision === 'number' &&
    Number.isSafeInteger(task.revision) &&
    task.revision >= 0
  )
}

function isAttentionRecord(value: unknown): value is AttentionRecord {
  if (typeof value !== 'object' || value === null) return false
  const attention = value as Record<string, unknown>
  return (
    typeof attention.id === 'number' &&
    Number.isSafeInteger(attention.id) &&
    attention.id > 0 &&
    typeof attention.task_id === 'string' &&
    attention.task_id !== '' &&
    typeof attention.kind === 'string' &&
    typeof attention.revision === 'number' &&
    Number.isSafeInteger(attention.revision) &&
    attention.revision >= 0 &&
    (attention.status === 'open' || attention.status === 'resolved') &&
    typeof attention.prompt_text === 'string'
  )
}

export function parseAttentionRecord(value: unknown): AttentionRecord | undefined {
  if (!isAttentionRecord(value)) return undefined
  return { ...value, external_refs: readAttentionRefs(value.external_refs) }
}

export function parseTaskRecord(value: unknown): TaskRecord | undefined {
  if (!isTaskRecord(value)) return undefined
  const branches = readTaskBranches(value)
  return {
    id: value.id,
    issue_key: value.issue_key,
    repo: value.repo,
    issue_number: value.issue_number,
    title: value.title,
    state: value.state,
    ...branches,
    branch: branches.branch ?? '',
    pr_number: Number.isSafeInteger(value.pr_number) ? value.pr_number : 0,
    pr_url: typeof value.pr_url === 'string' ? value.pr_url : '',
    external_wait: readExternalWait(value.external_wait),
    partial_delivery: readPartialDelivery(value.partial_delivery),
    created_at: value.created_at,
    updated_at: value.updated_at,
    revision: value.revision,
  }
}

function malformed(message: string): ApiFailure {
  return { kind: 'malformed', status: 200, message }
}

/** `GET /api/v1/tasks/{id}` path; task ids are opaque hex, but escape anyway. */
export function taskDetailPath(id: string): string {
  return `${TASKS_PATH}/${encodeURIComponent(id)}`
}

/**
 * Flattened `GET /api/v1/tasks/{id}` payload: the task fields inline plus the
 * open attention read in the same store transaction — the authoritative pair
 * for recovery. `attention` is null when the task has no open attention.
 */
export interface TaskDetail {
  task: TaskRecord
  attention: AttentionRecord | null
}

export function parseTaskDetail(body: unknown): TaskDetail {
  const task = parseTaskRecord(body)
  if (task === undefined) throw malformed('Expected a flattened task detail payload.')
  // The daemon always marshals the open attention field: present and null,
  // or present and open — a missing field is a malformed payload, not "none".
  if (!('attention' in (body as Record<string, unknown>))) {
    throw malformed('The task detail was missing its attention field.')
  }
  const rawAttention = (body as { attention?: unknown }).attention
  if (rawAttention === null) return { task, attention: null }
  const attention = parseAttentionRecord(rawAttention)
  if (
    attention === undefined ||
    attention.status !== 'open' ||
    attention.task_id !== task.id ||
    attention.revision > task.revision
  ) {
    throw malformed('The task detail carried an invalid attention payload.')
  }
  return { task, attention }
}

/**
 * GET /api/v1/tasks/{id}. Read-only and idempotent; used for the scoped
 * post-snapshot attention recovery (never on render or heartbeat paths).
 */
export async function fetchTaskDetail(
  id: string,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<TaskDetail> {
  const body = await getJson<unknown>({ path: taskDetailPath(id), fetchImpl, signal })
  const detail = parseTaskDetail(body)
  if (detail.task.id !== id) throw malformed('The task detail returned a different task.')
  return detail
}

export function parseTasksSnapshot(body: unknown): TasksSnapshot {
  if (typeof body !== 'object' || body === null) throw malformed('Expected a JSON task snapshot.')
  const raw = body as { tasks?: unknown; stream_cursor?: unknown }
  if (!isCursorString(raw.stream_cursor)) {
    throw malformed('The task snapshot was missing its stream cursor.')
  }
  if (raw.tasks === null) return { tasks: [], streamCursor: raw.stream_cursor }
  if (!Array.isArray(raw.tasks)) throw malformed('The task snapshot carried an unexpected tasks payload.')
  const tasks: TaskRecord[] = []
  for (const item of raw.tasks) {
    const task = parseTaskRecord(item)
    if (task === undefined) throw malformed('A task entry was missing required fields.')
    tasks.push(task)
  }
  return { tasks, streamCursor: raw.stream_cursor }
}

/**
 * GET /api/v1/tasks. A null `tasks` array (Go nil slice) is normalized to
 * `[]`; the snapshot cursor stays an exact string.
 */
export async function fetchTasks(
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<TasksSnapshot> {
  const body = await getJson<unknown>({ path: TASKS_PATH, fetchImpl, signal, timeoutMs: TASKS_TIMEOUT_MS })
  return parseTasksSnapshot(body)
}
