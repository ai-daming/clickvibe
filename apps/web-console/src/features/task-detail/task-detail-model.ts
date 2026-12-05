/**
 * Pure domain model for the task detail page.
 *
 * This module is the single frontend authority for:
 * - the exact human-control policy mirrored from the daemon
 *   (`apps/daemon/internal/hitl/action.go` + `apps/internal/reconcile/effect.go`),
 * - task-scoped SSE event matching by payload (never log progress),
 * - run selection over the shared task.runs ID namespace (legacy actor
 *   turns included),
 * - bounded, redacted action-failure diagnostics and the ambiguous-retry
 *   Idempotency-Key guard.
 *
 * It imports nothing from the API or React so every decision stays
 * independently testable in node-only vitest.
 */

import { type ApiFailure, MAX_DIAGNOSTIC_CHARS, toSingleLine } from '@/lib/api-error'

/** Task states exactly as the daemon's `store.TaskState` enum. */
export type TaskState =
  | 'waiting_deps'
  | 'queued'
  | 'running'
  | 'needs_input'
  | 'reviewing'
  | 'ready_to_merge'
  | 'merging'
  | 'merged'
  | 'reconcile'
  | 'cancelled'

/** Human-readable task state labels and badge tones. */
export function humanizeTaskState(state: string): string {
  switch (state as TaskState) {
    case 'waiting_deps':
      return 'Waiting for dependencies'
    case 'queued':
      return 'Queued'
    case 'running':
      return 'Running'
    case 'needs_input':
      return 'Needs input'
    case 'reviewing':
      return 'Reviewing'
    case 'ready_to_merge':
      return 'Ready to merge'
    case 'merging':
      return 'Merging'
    case 'merged':
      return 'Merged'
    case 'reconcile':
      return 'Reconcile required'
    case 'cancelled':
      return 'Cancelled'
    default:
      return state
  }
}

export type StateTone = 'queued' | 'active' | 'attention' | 'done' | 'cancelled' | 'unknown'

export function taskStateTone(state: string): StateTone {
  switch (state as TaskState) {
    case 'waiting_deps':
    case 'queued':
      return 'queued'
    case 'running':
    case 'reviewing':
    case 'merging':
      return 'active'
    case 'needs_input':
    case 'ready_to_merge':
    case 'reconcile':
      return 'attention'
    case 'merged':
      return 'done'
    case 'cancelled':
      return 'cancelled'
    default:
      return 'unknown'
  }
}

// ---------------------------------------------------------------------------
// Pending-effect journal (mirrors apps/internal/reconcile/effect.go Parse)
// ---------------------------------------------------------------------------

export type EffectKind =
  | ''
  | 'invalid'
  | 'push'
  | 'create_pr'
  | 'update_pr_body'
  | 'merge'
  | 'verify_merge'
  | 'close_issue'

export const EFFECT_KINDS: readonly Exclude<EffectKind, '' | 'invalid'>[] = [
  'push',
  'create_pr',
  'update_pr_body',
  'merge',
  'verify_merge',
  'close_issue',
]

export interface PendingEffect {
  kind: EffectKind
  identity: string
}

/**
 * Parse the existing `kind:identity` journal record exactly like the shared
 * Go parser: "" is no effect; the first ':' splits, the identity must be
 * non-blank and the kind must be one of the known kinds — anything else is
 * invalid (the daemon denies resume on invalid, cancel stays allowed).
 */
export function parsePendingEffect(record: string): PendingEffect {
  if (record === '') return { kind: '', identity: '' }
  const colon = record.indexOf(':')
  if (colon === -1) return { kind: 'invalid', identity: '' }
  const kind = record.slice(0, colon)
  const identity = record.slice(colon + 1)
  if (identity.trim() === '' || !EFFECT_KINDS.includes(kind as Exclude<EffectKind, '' | 'invalid'>)) {
    return { kind: 'invalid', identity: '' }
  }
  return { kind: kind as EffectKind, identity }
}

const EFFECT_LABELS: Record<Exclude<EffectKind, '' | 'invalid'>, string> = {
  push: 'Push',
  create_pr: 'Create PR',
  update_pr_body: 'Update PR body',
  merge: 'Merge',
  verify_merge: 'Verify merge',
  close_issue: 'Close issue',
}

/** Safe one-line description of a journaled operation for display. */
export function describePendingEffect(effect: PendingEffect): string {
  if (effect.kind === '') return ''
  if (effect.kind === 'invalid') return 'Unknown pending operation (unrecognized journal record)'
  const label = EFFECT_LABELS[effect.kind]
  return `${label} pending: ${effect.identity}`
}

/** The exact literal reply command that explicitly authorizes recovery. */
export const RESUME_CONFIRM_COMMAND = '/resume --confirm'
export const RESUME_COMMAND = '/resume'
export const RESOLVE_UNMERGED_COMMAND = '/resolve-unmerged'
export const RESOLVE_UNMERGED_ALIAS = '/resolve_unmerged'
export const CANCEL_COMMAND = '/cancel'

export interface EffectInterpretation {
  action: 'resume' | 'resolve_unmerged' | 'cancel'
  confirmed: boolean
}

/**
 * Mirror `reconcile.Effect.Interpret`: exact-match commands only; a command
 * the effect does not permit is not an action.
 */
export function interpretEffectCommand(effect: PendingEffect, rawText: string): EffectInterpretation | null {
  const text = rawText.trim()
  switch (text) {
    case CANCEL_COMMAND:
      return { action: 'cancel', confirmed: false }
    case RESUME_COMMAND:
      return effectAllowsResume(effect) ? { action: 'resume', confirmed: false } : null
    case RESUME_CONFIRM_COMMAND:
      return effectAllowsResumeConfirm(effect) ? { action: 'resume', confirmed: true } : null
    case RESOLVE_UNMERGED_COMMAND:
    case RESOLVE_UNMERGED_ALIAS:
      return effectAllowsResolveUnmerged(effect) ? { action: 'resolve_unmerged', confirmed: true } : null
    default:
      return null
  }
}

export function effectAllowsResume(effect: PendingEffect): boolean {
  return effect.kind !== 'invalid'
}

/** Explicit delivery confirmation exists only for the journaled delivery writes. */
export function effectAllowsResumeConfirm(effect: PendingEffect): boolean {
  return effect.kind === 'push' || effect.kind === 'create_pr' || effect.kind === 'update_pr_body'
}

/** Merge-replaying resolution is explicit only for a merge journal. */
export function effectAllowsResolveUnmerged(effect: PendingEffect): boolean {
  return effect.kind === 'merge'
}

// ---------------------------------------------------------------------------
// Wire shapes (display fields only — mirrors internal/api payloads)
// ---------------------------------------------------------------------------

/** `store.Task` JSON projection (docs/contracts/daemon-api.openapi.yaml Task). */
export interface TaskSnapshot {
  id: string
  issue_key: string
  repo: string
  issue_number: number
  title: string
  state: string
  depends_on: string[]
  branch?: string
  pr_number?: number
  pr_url?: string
  reviewed_sha?: string
  review_rounds: number
  base_drift_rounds: number
  ci_repair_rounds: number
  consecutive_design_trips: number
  steering: string[]
  reconcile_reason?: string
  created_at: string
  updated_at: string
  revision: number
  lead_session_id?: string
  pending_effect?: string
  reviewed_base_sha?: string
  review_report?: string
}

/** `store.Attention` JSON projection. */
export interface TaskAttention {
  id: number
  task_id: string
  kind: string
  revision: number
  prompt_text: string
  status: string
  external_refs: Record<string, string>
  created_at: string
  resolved_at?: string
  resolved_by_channel?: string
  response_text?: string
}

/**
 * One run from `GET /tasks/{id}`. `run_history` unions legacy actor turns
 * with task runs in one shared ID namespace, so IDs are compared numerically
 * and never assumed contiguous.
 */
export interface TaskRun {
  id: number
  task_id: string
  actor_id?: string
  trigger_kind?: string
  stage?: string
  role?: string
  parent_run_id?: number
  resumed_from?: number
  label?: string
  prompt_path?: string
  log_path?: string
  target_files: string[]
  changed_files: string[]
  attempt: number
  last_action?: string
  wave_index?: number
  subtask_id?: string
  session_id: string
  backend: string
  model: string
  pid: number
  process_start_time?: string
  status: string
  tokens_in: number
  tokens_out: number
  duration_ms: number
  result_summary?: string
  started_at: string
  finished_at?: string
}

export interface TaskDetailData extends TaskSnapshot {
  runs: TaskRun[]
  attention: TaskAttention | null
}

/** Public actor view (internal/api task_actors.go — display fields only). */
export interface TaskActor {
  id: string
  role: string
  label: string
  backend: string
  model: string
  state: string
  worktree_path: string
  base_sha: string
  target_files: string[]
  changed_files: string[]
  last_action: string
  last_summary: string
  created_at: string
  updated_at: string
  closed_at: string
}

/** Mailbox message metadata (no payload travels over the wire). */
export interface MailboxMessage {
  id: number
  task_id: string
  to_actor_id: string
  from_actor_id: string
  kind: string
  interrupt: boolean
  status: string
  created_at: string
  delivered_at: string
}

/** Runs count as active exactly when their store status is starting/running. */
export function activeRunCount(runs: readonly TaskRun[]): number {
  return runs.filter((run) => run.status === 'starting' || run.status === 'running').length
}

/** Project a full task detail payload onto the control-policy snapshot. */
export function toControlSnapshot(detail: {
  id: string
  state: string
  revision: number
  pending_effect?: string
  reviewed_sha?: string
  attention: Pick<TaskAttention, 'id' | 'task_id' | 'kind' | 'revision' | 'status'> | null
  runs: readonly TaskRun[]
}): ControlSnapshot {
  return {
    task: {
      id: detail.id,
      state: detail.state,
      revision: detail.revision,
      pending_effect: detail.pending_effect ?? '',
      reviewed_sha: detail.reviewed_sha ?? '',
    },
    attention: detail.attention,
    activeRuns: activeRunCount(detail.runs),
  }
}

// ---------------------------------------------------------------------------
// Control policy (mirrors hitl.Apply's action switch)
// ---------------------------------------------------------------------------

export type TaskActionId =
  | 'reply'
  | 'steer'
  | 'approve_merge'
  | 'resume'
  | 'resume_confirm'
  | 'resolve_unmerged'
  | 'cancel'

/** Wire endpoint segment: reply/steer are direct, everything else /actions/. */
export type ActionEndpoint = 'reply' | 'steer' | 'approve_merge' | 'resume' | 'resolve_unmerged' | 'cancel'

export interface PlannedAction {
  id: TaskActionId
  endpoint: ActionEndpoint
  label: string
  hint: string
  /** Requires non-empty free text (reply/steer). */
  requiresText: boolean
  /** The text must equal this exact literal (resume_confirm). */
  exactText: string | null
  /** Sends the live open attention id + attention revision. */
  binding: boolean
  /** Sends the task revision as a hint (steer; daemon currently ignores it). */
  sendsTaskRevision: boolean
  enabled: boolean
  /** Why the control is unavailable; null when enabled. */
  disabledReason: string | null
}

/** The snapshot slice the control policy reads. */
export interface ControlSnapshot {
  task: Pick<TaskSnapshot, 'id' | 'state' | 'revision' | 'pending_effect' | 'reviewed_sha'>
  /** Live open attention wire fields: the plan checks owner, status, kind, revision. */
  attention: Pick<TaskAttention, 'id' | 'task_id' | 'kind' | 'revision' | 'status'> | null
  /** Runs with status starting/running (`tx.ActiveRuns` semantics). */
  activeRuns: number
}

const NO_ATTENTION = 'Requires the open attention for this state'
const NOT_LIVE = 'The recorded attention is no longer open for this task; refresh and review before acting'

/**
 * The attention must still be the task's own open record: `GET /tasks/{id}`
 * embeds only the open attention, so a stale snapshot can carry a resolved
 * or foreign row that the daemon would refuse to resolve again.
 */
type AttentionKind = 'needs_input' | 'ready_to_merge' | 'reconcile_required'

function liveAttentionFor(snapshot: ControlSnapshot, kind: AttentionKind): boolean {
  const attention = snapshot.attention
  return (
    attention !== null &&
    attention.status === 'open' &&
    attention.task_id === snapshot.task.id &&
    attention.kind === kind
  )
}

/** Contextual reason when the attention binding is not satisfiable. */
function attentionReason(snapshot: ControlSnapshot): string {
  return snapshot.attention !== null ? NOT_LIVE : NO_ATTENTION
}

/**
 * Build the full action plan for one snapshot, mirroring the daemon's
 * `hitl.Apply` switch exactly so every disabled control names the reason the
 * daemon would reject it. Terminal and unsupported states produce no writes.
 */
export function planTaskActions(snapshot: ControlSnapshot): PlannedAction[] {
  const { task, attention } = snapshot
  const effect = parsePendingEffect(task.pending_effect ?? '')
  const noActiveRuns = snapshot.activeRuns === 0
  const PRIOR_RUNS = 'Prior runs have not been reconciled; wait for them to exit'
  const PENDING = 'A journaled operation is pending; reconcile the task first'
  const ATTENTION_REVISION =
    'The open attention revision differs from the task revision; refresh and review before confirming'

  switch (task.state as TaskState) {
    case 'needs_input': {
      const bound = liveAttentionFor(snapshot, 'needs_input')
      const reason = bound ? null : attentionReason(snapshot)
      return [
        {
          id: 'reply',
          endpoint: 'reply',
          label: 'Send reply',
          hint: 'Answers the open request and resumes the task.',
          requiresText: true,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: reason === null,
          disabledReason: reason,
        },
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Resolves the open request and cancels the task.',
          requiresText: false,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: reason === null,
          disabledReason: reason,
        },
      ]
    }
    case 'ready_to_merge': {
      const bound = liveAttentionFor(snapshot, 'ready_to_merge')
      const reason = bound ? null : attentionReason(snapshot)
      const approveReason =
        reason ?? ((task.reviewed_sha ?? '') !== '' ? null : 'No reviewed SHA has been recorded yet')
      return [
        {
          id: 'reply',
          endpoint: 'reply',
          label: 'Request rework',
          hint: 'Sends the task back to the Lead for rework with your note.',
          requiresText: true,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: reason === null,
          disabledReason: reason,
        },
        {
          id: 'approve_merge',
          endpoint: 'approve_merge',
          label: 'Approve merge',
          hint: 'Queues the merge at the reviewed commit.',
          requiresText: false,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: approveReason === null,
          disabledReason: approveReason,
        },
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Closes the merge approval and cancels the task.',
          requiresText: false,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: reason === null,
          disabledReason: reason,
        },
      ]
    }
    case 'running':
    case 'reviewing': {
      const plan: PlannedAction[] = [
        {
          id: 'steer',
          endpoint: 'steer',
          label: 'Send steering',
          hint: 'Delivers new guidance to the running task.',
          requiresText: true,
          exactText: null,
          binding: false,
          sendsTaskRevision: true,
          enabled: true,
          disabledReason: null,
        },
      ]
      // Ordinary cancel exists only for running/queued/waiting_deps without a
      // pending effect; reviewing is not cancellable at all.
      if (task.state === 'running') {
        const cancelReason = effect.kind === '' ? null : PENDING
        plan.push({
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Stops the task; sent without attention binding.',
          requiresText: false,
          exactText: null,
          binding: false,
          sendsTaskRevision: false,
          enabled: cancelReason === null,
          disabledReason: cancelReason,
        })
      }
      return plan
    }
    case 'queued':
    case 'waiting_deps': {
      const cancelReason = effect.kind === '' ? null : PENDING
      return [
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Cancels the queued task.',
          requiresText: false,
          exactText: null,
          binding: false,
          sendsTaskRevision: false,
          enabled: cancelReason === null,
          disabledReason: cancelReason,
        },
      ]
    }
    case 'reconcile': {
      const bound = liveAttentionFor(snapshot, 'reconcile_required')
      const bindReason = bound ? null : attentionReason(snapshot)
      const baseReason = bindReason ?? (noActiveRuns ? null : PRIOR_RUNS)
      const resumeReason =
        baseReason ?? (effectAllowsResume(effect) ? null : 'Unknown pending operation; only cancel is available')
      const confirmReason =
        resumeReason ?? (attention !== null && attention.revision === task.revision ? null : ATTENTION_REVISION)
      const plan: PlannedAction[] = [
        {
          id: 'resume',
          endpoint: 'resume',
          label: 'Resume',
          hint: 'Replays the recorded operation.',
          requiresText: false,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: resumeReason === null,
          disabledReason: resumeReason,
        },
      ]
      if (effectAllowsResumeConfirm(effect)) {
        plan.push({
          id: 'resume_confirm',
          endpoint: 'resume',
          label: 'Confirm recovery',
          hint: `Explicitly authorizes the recorded delivery with ${RESUME_CONFIRM_COMMAND}.`,
          requiresText: true,
          exactText: RESUME_CONFIRM_COMMAND,
          binding: true,
          sendsTaskRevision: false,
          enabled: confirmReason === null,
          disabledReason: confirmReason,
        })
      }
      // resolve_unmerged exists only for a recorded merge; other journal kinds
      // never render the control (no disabled placeholder, no hint).
      if (effectAllowsResolveUnmerged(effect)) {
        plan.push({
          id: 'resolve_unmerged',
          endpoint: 'resolve_unmerged',
          label: 'Resolve unmerged',
          hint: 'Confirms the merge did not land and replays delivery from the reviewed commit.',
          requiresText: false,
          exactText: null,
          binding: true,
          sendsTaskRevision: false,
          enabled: baseReason === null,
          disabledReason: baseReason,
        })
      }
      plan.push({
        id: 'cancel',
        endpoint: 'cancel',
        label: 'Cancel task',
        hint: 'Resolves the reconciliation and cancels the task.',
        requiresText: false,
        exactText: null,
        binding: true,
        sendsTaskRevision: false,
        enabled: baseReason === null,
        disabledReason: baseReason,
      })
      return plan
    }
    default:
      // merging, merged, cancelled and unknown states accept no human writes.
      return []
  }
}

/**
 * Client-side text validation mirroring the daemon's Interpret/trim rules so
 * invalid submissions never reach the wire.
 */
export function validateActionText(
  plan: PlannedAction,
  raw: string,
): { ok: true; value: string } | { ok: false; reason: string } {
  const value = raw.trim()
  if (plan.exactText !== null) {
    return value === plan.exactText ? { ok: true, value } : { ok: false, reason: `Enter exactly ${plan.exactText}` }
  }
  if (plan.requiresText) {
    return value !== '' ? { ok: true, value } : { ok: false, reason: 'Enter a non-empty message' }
  }
  return { ok: true, value: '' }
}

/**
 * Build the exact request for one action. The body is serialized with a
 * fixed key order so an ambiguous-failure retry can replay it byte-for-byte
 * under the same Idempotency-Key. Ordinary cancel sends neither revision nor
 * attention_id — the daemon rejects the contrary outright.
 */
export function buildActionRequest(
  plan: PlannedAction,
  snapshot: ControlSnapshot,
  rawText: string,
): { endpoint: ActionEndpoint; body: string } {
  const validated = validateActionText(plan, rawText)
  if (!validated.ok) throw new Error(validated.reason)
  const text = validated.value
  let body: Record<string, unknown>
  if (plan.binding && snapshot.attention !== null) {
    body = { attention_id: snapshot.attention.id, revision: snapshot.attention.revision }
  } else {
    body = {}
  }
  if (plan.id === 'reply' || plan.id === 'steer') {
    // Reply carries text first; steer sends the task revision as a hint.
    body = { ...body, ...(plan.id === 'reply' ? { text } : { text, revision: snapshot.task.revision }) }
  } else if (plan.id === 'resume_confirm') {
    body = { ...body, text: RESUME_CONFIRM_COMMAND }
  }
  return { endpoint: plan.endpoint, body: JSON.stringify(body) }
}

// ---------------------------------------------------------------------------
// Task-scoped SSE matching
// ---------------------------------------------------------------------------

export type EventRefreshScope = 'detail' | 'detail+actors'

/**
 * Match one SSE frame against this task **by payload** and decide which
 * queries to refresh. Only the daemon's committed lifecycle events qualify:
 * `run.progress` (log progress) and everything else never trigger refreshes.
 */
export function matchTaskEvent(message: { event: string; data: string }, taskId: string): EventRefreshScope | null {
  // Early return before parsing: log progress, heartbeats and unknown types
  // never reach the JSON decoder, let alone trigger refreshes.
  switch (message.event) {
    case 'task.updated':
    case 'attention.changed':
    case 'run.started':
    case 'run.resumed':
    case 'run.finished':
      break
    default:
      return null
  }
  let payload: Record<string, unknown>
  try {
    const parsed: unknown = JSON.parse(message.data)
    if (typeof parsed !== 'object' || parsed === null) return null
    payload = parsed as Record<string, unknown>
  } catch {
    return null
  }
  const scopedTaskId =
    payloadField(payload.task_id) ?? (message.event === 'task.updated' ? payloadField(payload.id) : undefined)
  if (scopedTaskId !== taskId) return null
  switch (message.event) {
    case 'task.updated':
      // Actor mailbox deliveries can commit with task.updated as the only
      // frame, so actor states/summaries ride along with the task snapshot.
      return 'detail+actors'
    case 'attention.changed':
      return 'detail'
    case 'run.started':
    case 'run.resumed':
    case 'run.finished':
      // Actor turns share these events, so actor state/summary ride along.
      return 'detail+actors'
  }
}

function payloadField(value: unknown): string | undefined {
  return typeof value === 'string' && value !== '' ? value : undefined
}

// ---------------------------------------------------------------------------
// Run selection over the shared runs namespace
// ---------------------------------------------------------------------------

/**
 * Preserve the selected run across refreshes: keep it while it still exists
 * (legacy actor-turn IDs included), otherwise fall back to the newest run.
 */
export function selectRunId(runs: readonly Pick<TaskRun, 'id'>[], previous: number | null): number | null {
  if (runs.length === 0) return null
  if (previous !== null && runs.some((run) => run.id === previous)) return previous
  let newest = runs[0]!
  for (const run of runs) if (run.id > newest.id) newest = run
  return newest.id
}

// ---------------------------------------------------------------------------
// Deterministic display formatting
// ---------------------------------------------------------------------------

/** Compact fixed-width duration: 750ms, 12.4s, 4m 12s, 3h 05m, 2d 04h. */
export function formatDuration(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  const totalSeconds = Math.floor(ms / 1000)
  if (totalSeconds < 60) return `${(ms / 1000).toFixed(1)}s`
  const totalMinutes = Math.floor(totalSeconds / 60)
  if (totalMinutes < 60) return `${totalMinutes}m ${String(totalSeconds % 60).padStart(2, '0')}s`
  const totalHours = Math.floor(totalMinutes / 60)
  if (totalHours < 48) return `${totalHours}h ${String(totalMinutes % 60).padStart(2, '0')}m`
  const days = Math.floor(totalHours / 24)
  return `${days}d ${String(totalHours % 24).padStart(2, '0')}h`
}

/** Compact token counts: 0, 999, 1.0k, 12.5k, 1.2m. */
export function formatTokenCount(count: number): string {
  if (!Number.isFinite(count) || count <= 0) return '0'
  if (count < 1000) return String(count)
  if (count < 1_000_000) return `${(count / 1000).toFixed(count < 10_000 ? 1 : 0)}k`
  return `${(count / 1_000_000).toFixed(1)}m`
}

export function formatTokens(tokensIn: number, tokensOut: number): string {
  return `${formatTokenCount(tokensIn)} in / ${formatTokenCount(tokensOut)} out`
}

/** Deterministic UTC timestamp display (RFC3339 input, no locale drift). */
export function formatTimestamp(iso: string): string {
  if (iso === '' || iso === '0001-01-01T00:00:00Z') return '—'
  const date = iso.slice(0, 10)
  const time = iso.slice(11, 16)
  if (date.length !== 10 || time.length !== 5) return iso
  return `${date} ${time} UTC`
}

/** One line summarizing a run for selectors and lists. */
export function describeRun(run: TaskRun): string {
  const role = run.role || run.stage || 'run'
  const status = run.status
  return `#${run.id} · ${role} · ${status}`
}

// ---------------------------------------------------------------------------
// Failure diagnostics + ambiguous retry key guard
// ---------------------------------------------------------------------------

/**
 * A write is ambiguous — its outcome unknown — when the request timed out or
 * failed before a response, when the daemon answered 5xx, or when a (2xx or
 * 5xx) response body was unreadable. Only then may an explicit retry reuse
 * the same Idempotency-Key; 4xx answers are definitive rejections.
 */
export function isAmbiguousFailure(failure: ApiFailure): boolean {
  if (failure.kind === 'network') return true
  // Malformed 4xx answers are definitive rejections; 2xx/5xx bodies leave
  // the outcome unknown.
  if (failure.kind === 'malformed') return failure.status < 400 || failure.status >= 500
  return failure.kind === 'server' && failure.status >= 500
}

/** The exact snapshot fields an idempotent retry is guarded against. */
export interface ActionRetryGuard {
  taskId: string
  revision: number
  attentionId: number | null
  attentionRevision: number | null
  pendingEffect: string
}

export interface HeldActionRetry {
  key: string
  endpoint: ActionEndpoint
  /** Byte-exact serialized body from the ambiguous attempt. */
  body: string
  /** Normalized (validated/trimmed) text of the ambiguous attempt. */
  text: string
  guard: ActionRetryGuard
}

export function retryGuardFromSnapshot(snapshot: ControlSnapshot): ActionRetryGuard {
  return {
    taskId: snapshot.task.id,
    revision: snapshot.task.revision,
    attentionId: snapshot.attention?.id ?? null,
    attentionRevision: snapshot.attention?.revision ?? null,
    pendingEffect: snapshot.task.pending_effect ?? '',
  }
}

/**
 * A held retry applies only when the user repeats the exact same intent and
 * the snapshot is unchanged in every guarded field (task revision, attention
 * id + revision, pending effect). Otherwise a fresh key must be generated.
 */
export function heldRetryMatches(held: HeldActionRetry, endpoint: ActionEndpoint, snapshot: ControlSnapshot): boolean {
  if (held.endpoint !== endpoint) return false
  const guard = retryGuardFromSnapshot(snapshot)
  return (
    held.guard.taskId === guard.taskId &&
    held.guard.revision === guard.revision &&
    held.guard.attentionId === guard.attentionId &&
    held.guard.attentionRevision === guard.attentionRevision &&
    held.guard.pendingEffect === guard.pendingEffect
  )
}

/**
 * Bounded, single-line, action-scoped failure text. The ApiFailure message /
 * cause was already secret-redacted at parse time; here it is composed with
 * the failing action and state-appropriate guidance, then re-bounded.
 */
export function describeActionFailure(actionLabel: string, failure: ApiFailure): string {
  switch (failure.kind) {
    case 'unauthorized':
      return clip(`${actionLabel} was not applied: your session has expired. Sign in again.`)
    case 'server': {
      const code = failure.code || 'error'
      if (failure.status === 409) {
        return clip(
          `${actionLabel} conflicts with the current task state (HTTP 409 ${code}): ${failure.message} — refresh the task, review the new state, then retry.`,
        )
      }
      if (failure.status >= 500) {
        return clip(
          `${actionLabel} failed (HTTP ${failure.status} ${code}): ${failure.message} — the outcome is unknown; an explicit retry reuses the same Idempotency-Key.`,
        )
      }
      return clip(`${actionLabel} was rejected (HTTP ${failure.status} ${code}): ${failure.message}`)
    }
    case 'malformed':
      if (failure.status >= 400 && failure.status < 500) {
        return clip(`${actionLabel} was rejected (HTTP ${failure.status}). ${failure.message}`)
      }
      return clip(
        `${actionLabel} finished but the response was unreadable (HTTP ${failure.status}): ${failure.message} — refresh the task before further actions.`,
      )
    case 'network':
      return clip(
        `${actionLabel} did not reach the daemon (${failure.cause}) — the outcome is unknown; an explicit retry reuses the same Idempotency-Key.`,
      )
  }
}

function clip(text: string): string {
  return toSingleLine(text, MAX_DIAGNOSTIC_CHARS)
}

// ---------------------------------------------------------------------------
// Ambiguous-attempt resolution (idempotent retry gate)
// ---------------------------------------------------------------------------

export type AttemptResolution =
  /** No held attempt: a brand-new submission under a fresh key. */
  | { kind: 'fresh' }
  /** Same guarded intent, unchanged snapshot, byte-exact request: reuse. */
  | { kind: 'reuse'; key: string; body: string }
  /** Same intent but the guarded snapshot moved: block with zero POST. */
  | { kind: 'blocked'; reason: string }

/**
 * Decide what one click means relative to a previously held ambiguous
 * attempt of the same action. The held attempt is matched by normalized
 * action text first: an edited draft is a NEW explicit submission under a
 * fresh key/body, never a replay of the earlier text. Only an unchanged
 * guard AND a byte-exact request may reuse the held key; the same intent
 * against a changed snapshot is blocked with actionable feedback so no
 * second POST races a write that may already have applied.
 */
export function resolveAttempt(
  held: HeldActionRetry | null,
  plan: PlannedAction,
  snapshot: ControlSnapshot,
  rawText: string,
): AttemptResolution {
  const validated = validateActionText(plan, rawText)
  if (!validated.ok) return { kind: 'blocked', reason: validated.reason }
  if (held === null) return { kind: 'fresh' }
  if (held.text !== validated.value || held.endpoint !== plan.endpoint) return { kind: 'fresh' }
  const request = buildActionRequest(plan, snapshot, validated.value)
  if (heldRetryMatches(held, plan.endpoint, snapshot) && held.body === request.body) {
    return { kind: 'reuse', key: held.key, body: held.body }
  }
  return { kind: 'blocked', reason: describeStaleAttempt(plan.label, held, snapshot) }
}

/** Contextual feedback when the same ambiguous intent hits a changed snapshot. */
export function describeStaleAttempt(actionLabel: string, held: HeldActionRetry, snapshot: ControlSnapshot): string {
  return clip(
    `${actionLabel} is paused because the previous attempt's outcome is unknown and the task changed ` +
      `(revision ${held.guard.revision} → ${snapshot.task.revision}). Review the refreshed task ` +
      `before sending a new instruction.`,
  )
}

// ---------------------------------------------------------------------------
// Legacy reconcile diagnostic suffixes
// ---------------------------------------------------------------------------

/** Exact suffixes older daemons appended to reconcile reasons (reconcile.Diagnostic). */
const LEGACY_DIAGNOSTIC_SUFFIXES = [
  ' If the merge did not land, use resolve_unmerged.',
  ' If the remote write did not happen, use resume.',
] as const

/**
 * Strip the exact legacy reconcile diagnostic suffixes for display, in the
 * same order as the daemon's `reconcile.Diagnostic`; other text is kept.
 */
export function stripLegacyDiagnostic(text: string): string {
  let out = text
  for (const suffix of LEGACY_DIAGNOSTIC_SUFFIXES) {
    if (out.endsWith(suffix)) out = out.slice(0, out.length - suffix.length)
  }
  return out
}
