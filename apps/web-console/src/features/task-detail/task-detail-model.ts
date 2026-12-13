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
import type { DeliveryHistoryRound, ExternalWait, PartialDelivery } from '@/lib/wire-fields'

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

/**
 * Display state label. A merged task carrying a partial-delivery record is a
 * merged PARTIAL delivery — the label must never read as a plain "Merged",
 * because the source Issue stays open and work remains. Every other state
 * (including non-merged tasks that only carry the recorded decision) keeps
 * the ordinary label; those tasks show the partial marker badge instead.
 */
export function stateBadgeLabel(state: string, partialDelivery: PartialDelivery | undefined): string {
  if (state === 'merged' && partialDelivery !== undefined) return 'Merged · 部分交付'
  return humanizeTaskState(state)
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
  | 'update_github_metadata'
  | 'merge'
  | 'verify_merge'
  | 'close_issue'

export const EFFECT_KINDS: readonly Exclude<EffectKind, '' | 'invalid'>[] = [
  'push',
  'create_pr',
  'update_pr_body',
  'update_github_metadata',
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
  update_github_metadata: 'Update GitHub metadata',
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

export function effectAllowsResume(effect: PendingEffect): boolean {
  return effect.kind !== 'invalid'
}

/** Merge-replaying resolution is explicit only for a merge journal. */
export function effectAllowsResolveUnmerged(effect: PendingEffect): boolean {
  return effect.kind === 'merge'
}

/**
 * Phase-accurate Resume guidance, mirroring the daemon's
 * `reconcileInstructions` (apps/daemon/internal/hitl/github.go): plain resume
 * verifies the recorded result — for the journaled delivery writes it also
 * continues delivery when the checks pass — and no surface advertises a
 * separate confirm command anymore. A merge resume never replays the merge
 * write; only the explicit resolve-unmerged does.
 */
function resumeHint(effect: PendingEffect): string {
  switch (effect.kind) {
    case 'push':
    case 'create_pr':
    case 'update_pr_body':
    case 'update_github_metadata':
      return 'Checks the recorded result and continues delivery when the checks pass.'
    case 'merge':
      return 'Verifies the recorded merge result on GitHub.'
    case 'verify_merge':
      return 'Verifies the recorded merge commit and finishes delivery.'
    case 'close_issue':
      return 'Verifies the merged PR and finishes the source-issue closure.'
    default:
      return 'Continues the paused stage.'
  }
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
  branch?: string | undefined
  base_branch?: string | undefined
  effective_base_branch?: string | undefined
  base_branch_error?: string | undefined
  /** Repo default at read time; '' on the wire when the config is unreadable. */
  default_base_branch?: string | undefined
  pr_number?: number
  pr_url?: string
  reviewed_sha?: string
  review_rounds: number
  base_drift_rounds: number
  ci_repair_rounds: number
  consecutive_design_trips: number
  steering: string[]
  reconcile_reason?: string
  /** Optional queued-state external-wait overlay; dropped when malformed. */
  external_wait?: ExternalWait | undefined
  /**
   * Optional partial-delivery record; present only when the human agreed this
   * round delivers only part of the source Issue. A merged task carrying it is
   * a partial delivery — the source Issue stays open and work remains, and it
   * is the only shape that can start the next round.
   */
  partial_delivery?: PartialDelivery | undefined
  /**
   * Finished partial rounds of this task, oldest first; omitted for every
   * task that never continued. The record of delivered rounds survives the
   * next round and every later state.
   */
  delivery_history?: DeliveryHistoryRound[] | undefined
  created_at: string
  updated_at: string
  revision: number
  lead_session_id?: string
  pending_effect?: string
  reviewed_base_sha?: string
  review_report?: string
}

/** Saved matches, with a possibly empty prefix in the task detail preview. */
export interface ApprovalPaths {
  paths: string[]
  total: number
}

export interface ReviewBinding {
  pr_number: number
  candidate_sha: string
  base_sha: string
  base_branch: string
  issue_digest: string
}

export interface ReviewRequirement {
  kind: string
  name: string
  command?: string
  command_from_evidence?: boolean
  description?: string
  complete: boolean
  deficit?: string
}

export interface ReviewVerification extends ReviewBinding {
  requirements: ReviewRequirement[] | null
}

export interface ReviewTakeover extends ReviewVerification {
  run_id: number
  reason: string
}

export type ReviewVerdict = 'pass' | 'changes_requested' | 'insufficient_evidence'

export interface ManualReviewEvidence {
  name: string
  candidate_sha: string
  command: string
  result: string
  evidence_url: string
}

export interface HumanReview extends ReviewVerification {
  attention_id: number
  revision: number
  submitter_id: number
  verdict: ReviewVerdict
  requested_verdict?: ReviewVerdict
  accepted: boolean
  summary?: string
  manual_evidence: ManualReviewEvidence[] | null
}

export type MergeEvidenceState = 'satisfied' | 'missing' | 'unknown'

/** `store.ExternalMerge` JSON projection. */
export interface ExternalMergeDetail {
  source: 'github_external'
  candidate_sha: string
  merge_commit_sha: string
  independent_review: MergeEvidenceState
  acceptance_evidence: MergeEvidenceState
  requirements: ReviewRequirement[]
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
  /** Optional evidence validated separately from the approval snapshot. */
  protected_paths?: unknown
  review_takeover?: ReviewTakeover
  review_verification?: ReviewVerification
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

export interface TaskLeadReply {
  task_id: string
  turn_id: number
  decision_id: number
  status: string
  text: string
}

export function taskLeadReplies(value: unknown, taskId: string): TaskLeadReply[] {
  if (!Array.isArray(value)) return []
  const replies = new Map<number, TaskLeadReply>()
  for (const candidate of value as unknown[]) {
    if (typeof candidate !== 'object' || candidate === null) continue
    const reply = candidate as TaskLeadReply
    if (
      reply.task_id === taskId &&
      Number.isSafeInteger(reply.turn_id) &&
      reply.turn_id > 0 &&
      Number.isSafeInteger(reply.decision_id) &&
      reply.decision_id > 0 &&
      typeof reply.status === 'string' &&
      reply.status !== '' &&
      typeof reply.text === 'string' &&
      reply.text.trim() !== '' &&
      !replies.has(reply.decision_id)
    ) {
      replies.set(reply.decision_id, reply)
    }
  }
  return [...replies.values()]
}

export interface TaskDetailData extends TaskSnapshot {
  lead_replies?: TaskLeadReply[]
  lead_conversation?: boolean
  human_review?: HumanReview
  review_verification_pending?: boolean
  external_merge?: ExternalMergeDetail
  runs: TaskRun[]
  attention: TaskAttention | null
}

/** Read the report’s own candidate from the daemon’s raw JSON or exact JSON fence. */
export function reviewReportBaseline(raw: string): string | null {
  let candidate = raw.trim()
  if (candidate.startsWith('```json\n')) {
    const body = candidate.slice('```json\n'.length)
    if (!body.endsWith('\n```')) return null
    candidate = body.slice(0, -'\n```'.length)
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(candidate)
  } catch {
    return null
  }
  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null
  const { baseline } = parsed as Record<string, unknown>
  return typeof baseline === 'string' && baseline.trim() !== '' ? baseline : null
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
  return runs.filter(runIsActive).length
}

/** Project a full task detail payload onto the control-policy snapshot. */
export function toControlSnapshot(
  detail: {
    id: string
    state: string
    revision: number
    pending_effect?: string
    reviewed_sha?: string
    lead_conversation?: boolean
    attention: Pick<TaskAttention, 'id' | 'task_id' | 'kind' | 'revision' | 'status' | 'review_takeover'> | null
    runs: readonly TaskRun[]
    pr_number?: number
    reviewed_base_sha?: string
    effective_base_branch?: string | undefined
    external_wait?: ExternalWait | undefined
    partial_delivery?: PartialDelivery | undefined
  },
  reviewAdmin = false,
): ControlSnapshot {
  return {
    task: {
      id: detail.id,
      state: detail.state,
      revision: detail.revision,
      pending_effect: detail.pending_effect ?? '',
      reviewed_sha: detail.reviewed_sha ?? '',
      pr_number: detail.pr_number ?? 0,
      reviewed_base_sha: detail.reviewed_base_sha ?? '',
      effective_base_branch: detail.effective_base_branch ?? '',
      external_wait: detail.external_wait,
      partial_delivery: detail.partial_delivery,
    },
    attention: detail.attention,
    leadConversation: detail.lead_conversation === true,
    reviewAdmin,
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
  | 'resolve_unmerged'
  | 'cancel'
  | 'review_takeover'
  | 'continue'

/** Wire endpoint segment: reply/steer are direct, everything else /actions/. */
export type ActionEndpoint =
  | 'reply'
  | 'steer'
  | 'approve_merge'
  | 'resume'
  | 'resolve_unmerged'
  | 'cancel'
  | 'review_takeover'
  | 'continue'

export interface PlannedAction {
  id: TaskActionId
  endpoint: ActionEndpoint
  label: string
  hint: string
  /** Requires non-empty free text (reply/steer). */
  requiresText: boolean
  /** Sends the live open attention id + attention revision. */
  binding: boolean
  enabled: boolean
  /** Why the control is unavailable; null when enabled. */
  disabledReason: string | null
}

/** The snapshot slice the control policy reads. */
export interface ControlSnapshot {
  task: Pick<
    TaskSnapshot,
    | 'id'
    | 'state'
    | 'revision'
    | 'pending_effect'
    | 'reviewed_sha'
    | 'pr_number'
    | 'reviewed_base_sha'
    | 'effective_base_branch'
    | 'external_wait'
    | 'partial_delivery'
  >
  reviewAdmin?: boolean
  /** Live open attention wire fields: the plan checks owner, status, kind, revision. */
  attention: Pick<TaskAttention, 'id' | 'task_id' | 'kind' | 'revision' | 'status' | 'review_takeover'> | null
  /** Runs with status starting/running (`tx.ActiveRuns` semantics). */
  activeRuns: number
  leadConversation?: boolean
}

const NO_ATTENTION = 'Requires the open attention for this state'
const NOT_LIVE = 'The recorded attention is no longer open for this task; refresh and review before acting'

/**
 * The attention must still be the task's own open record: `GET /tasks/{id}`
 * embeds only the open attention, so a stale snapshot can carry a resolved
 * or foreign row that the daemon would refuse to resolve again.
 */
type AttentionKind = 'review_takeover' | 'needs_input' | 'ready_to_merge' | 'reconcile_required'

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
  const { task } = snapshot
  const effect = parsePendingEffect(task.pending_effect ?? '')
  const noActiveRuns = snapshot.activeRuns === 0
  const PRIOR_RUNS = 'Prior runs have not been reconciled; wait for them to exit'
  const PENDING = 'A journaled operation is pending; reconcile the task first'

  switch (task.state as TaskState) {
    case 'needs_input': {
      const takeover = liveAttentionFor(snapshot, 'review_takeover')
      const bound = takeover || liveAttentionFor(snapshot, 'needs_input')
      const reason = bound ? null : attentionReason(snapshot)
      const review = snapshot.attention?.review_takeover
      const canReview =
        takeover &&
        snapshot.reviewAdmin &&
        review &&
        Number.isSafeInteger(review.pr_number) &&
        review.pr_number > 0 &&
        review.candidate_sha &&
        review.base_sha &&
        review.base_branch &&
        review.issue_digest &&
        task.pr_number === review.pr_number &&
        task.revision === snapshot.attention?.revision &&
        task.reviewed_base_sha === review.base_sha &&
        !task.reviewed_sha &&
        !task.pending_effect &&
        noActiveRuns &&
        (!task.effective_base_branch || task.effective_base_branch === review.base_branch)
      return [
        {
          id: 'reply',
          endpoint: 'reply',
          label: 'Send reply',
          hint: 'Send a message to the Lead about this task.',
          requiresText: true,
          binding: true,
          enabled: reason === null,
          disabledReason: reason,
        },
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Resolves the open request and cancels the task.',
          requiresText: false,
          binding: true,
          enabled: reason === null,
          disabledReason: reason,
        },
        ...(canReview
          ? [
              {
                id: 'review_takeover' as const,
                endpoint: 'review_takeover' as const,
                label: '提交独立审查结论',
                hint: '',
                requiresText: true,
                binding: true,
                enabled: true,
                disabledReason: null,
              },
            ]
          : []),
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
          label: 'Send reply',
          hint: 'Send a message to the Lead about this task.',
          requiresText: true,
          binding: true,
          enabled: reason === null,
          disabledReason: reason,
        },
        {
          id: 'approve_merge',
          endpoint: 'approve_merge',
          label: 'Approve merge',
          hint: 'Queues the merge at the reviewed commit.',
          requiresText: false,
          binding: true,
          enabled: approveReason === null,
          disabledReason: approveReason,
        },
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Closes the merge approval and cancels the task.',
          requiresText: false,
          binding: true,
          enabled: reason === null,
          disabledReason: reason,
        },
      ]
    }
    case 'running':
    case 'reviewing': {
      const plan: PlannedAction[] = [
        {
          id: 'reply',
          endpoint: 'reply',
          label: 'Send reply',
          hint: 'Send a message to the Lead about this task.',
          requiresText: true,
          binding: liveAttentionFor(snapshot, 'needs_input') || liveAttentionFor(snapshot, 'ready_to_merge'),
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
          binding: false,
          enabled: cancelReason === null,
          disabledReason: cancelReason,
        })
      }
      return plan
    }
    case 'queued':
    case 'waiting_deps': {
      // Ordinary queued cancel keeps the daemon's journal conflict (a pending
      // effect must be reconciled first). A genuine external wait lifts
      // exactly that guard — hitl.Apply's Cancel case accepts the cancel and
      // rides the journal to the terminal state as evidence — so suppressing
      // the control here would block a valid wait cancellation. The lift
      // mirrors hitl.externalWaitWaiting: the producer's overlay on the
      // queued row is the client-visible shape of a genuine wait (the due
      // instant itself is not projected). It never widens to waiting_deps or
      // to a row without the overlay, and a malformed overlay never reaches
      // the snapshot at all (readExternalWait drops it), so absent metadata
      // keeps the ordinary, more restrictive queued behavior.
      const waitingExternally = task.state === 'queued' && task.external_wait !== undefined
      const cancelReason = effect.kind === '' || waitingExternally ? null : PENDING
      const plan: PlannedAction[] = [
        {
          id: 'cancel',
          endpoint: 'cancel',
          label: 'Cancel task',
          hint: 'Cancels the queued task.',
          requiresText: false,
          binding: false,
          enabled: cancelReason === null,
          disabledReason: cancelReason,
        },
      ]
      if (
        task.state === 'queued' &&
        snapshot.leadConversation &&
        (liveAttentionFor(snapshot, 'needs_input') ||
          liveAttentionFor(snapshot, 'review_takeover') ||
          liveAttentionFor(snapshot, 'ready_to_merge'))
      ) {
        plan.unshift({
          id: 'reply',
          endpoint: 'reply',
          label: 'Send reply',
          hint: 'Send a message to the Lead about this task.',
          requiresText: true,
          binding: true,
          enabled: true,
          disabledReason: null,
        })
      }
      return plan
    }
    case 'reconcile': {
      const bound = liveAttentionFor(snapshot, 'reconcile_required')
      const bindReason = bound ? null : attentionReason(snapshot)
      const baseReason = bindReason ?? (noActiveRuns ? null : PRIOR_RUNS)
      const resumeReason =
        baseReason ?? (effectAllowsResume(effect) ? null : 'Unknown pending operation; only cancel is available')
      const plan: PlannedAction[] = [
        {
          id: 'resume',
          endpoint: 'resume',
          label: 'Resume',
          hint: resumeHint(effect),
          requiresText: false,
          binding: true,
          enabled: resumeReason === null,
          disabledReason: resumeReason,
        },
      ]
      // resolve_unmerged exists only for a recorded merge; other journal kinds
      // never render the control (no disabled placeholder, no hint).
      if (effectAllowsResolveUnmerged(effect)) {
        plan.push({
          id: 'resolve_unmerged',
          endpoint: 'resolve_unmerged',
          label: 'Resolve unmerged',
          hint: 'Retries the merge if the recorded merge did not land and the matching PR is still open.',
          requiresText: false,
          binding: true,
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
        binding: true,
        enabled: baseReason === null,
        disabledReason: baseReason,
      })
      return plan
    }
    case 'merged': {
      // Only a merged task carrying the current round's partial-delivery
      // record can start another round (hitl.Apply's Continue case); every
      // other merged task accepts no writes at all.
      if (task.partial_delivery === undefined) return []
      return [
        {
          id: 'continue',
          endpoint: 'continue',
          label: 'Start next round',
          hint: 'Opens the next round on the same Issue: a new branch and PR, with every declared evidence required again.',
          requiresText: false,
          binding: false,
          enabled: true,
          disabledReason: null,
        },
      ]
    }
    default:
      // merging, cancelled and unknown states accept no human writes.
      return []
  }
}

export function httpsReviewLink(value: string | undefined): string | undefined {
  if (!value) return undefined
  try {
    const url = new URL(value)
    if (url.protocol === 'https:' && !url.username && !url.password) return url.href
  } catch {
    return undefined
  }
}

export interface ReviewDraft {
  verdict: ReviewVerdict
  summary: string
  links: Record<string, string>
  commands?: Record<string, string>
}

const initialReviewDraft: ReviewDraft = { verdict: 'insufficient_evidence', summary: '', links: {} }

export function readReviewDraft(raw: string): ReviewDraft {
  try {
    return raw ? (JSON.parse(raw) as ReviewDraft) : initialReviewDraft
  } catch {
    return initialReviewDraft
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
  if (plan.id === 'review_takeover') {
    const { verdict, summary, links, commands } = readReviewDraft(value)
    if (!['pass', 'changes_requested', 'insufficient_evidence'].includes(verdict)) {
      return { ok: false, reason: '请选择审查结论' }
    }
    if (new TextEncoder().encode(summary).length > 2048) {
      return { ok: false, reason: '结论说明不能超过 2048 字节' }
    }
    if (
      Object.values(commands ?? {}).some(
        (command) => /[\r\n\0]/.test(command) || new TextEncoder().encode(command).length > 2048,
      )
    ) {
      return { ok: false, reason: '实际执行的命令必须为单行且不能超过 2048 字节' }
    }
    const urls = Object.values(links)
      .map((link) => link.trim())
      .filter(Boolean)
    if (
      urls.length > 32 ||
      urls.some(
        (url) =>
          !/^https:\/\/[^/?#@\\]+(?:[/?#]|$)/i.test(url) ||
          !httpsReviewLink(url) ||
          /[\r\n\0]/.test(url) ||
          new TextEncoder().encode(url).length > 2048,
      )
    ) {
      return { ok: false, reason: '请提供有效的 HTTPS 证据链接（最多 32 条）' }
    }
    return { ok: true, value }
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
  }
  const review = snapshot.attention?.review_takeover
  if (plan.id === 'review_takeover' && review) {
    const { verdict, summary, links, commands } = readReviewDraft(text)
    const { pr_number, candidate_sha, base_sha, base_branch, issue_digest } = review
    const manual_evidence = (review.requirements ?? []).flatMap((requirement, index) => {
      const { kind, name, command_from_evidence } = requirement
      const command = command_from_evidence ? commands?.[index] : requirement.command
      const evidence_url = links[index]?.trim()
      return kind === 'manual' && command?.trim() && evidence_url
        ? [{ name, candidate_sha, command, result: 'pass', evidence_url }]
        : []
    })
    body = { ...body, pr_number, candidate_sha, base_sha, base_branch, issue_digest, verdict }
    if (summary.trim()) body.summary = summary.trim()
    if (manual_evidence.length) body.manual_evidence = manual_evidence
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
    case 'task.lead_reply':
    case 'task.lead_action':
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
    case 'task.lead_reply':
    case 'task.lead_action':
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

/**
 * The newest run associated with one actor. Legacy actor turns carry the
 * actor id in `actor_id` inside the shared task.runs ID namespace, so the
 * association is by payload field and the newest turn is the numerically
 * highest run ID — never a list position. Task runs (actor_id empty) are
 * associated with the task itself, not with any actor.
 */
export function latestActorRunId(runs: readonly TaskRun[], actorId: string): number | null {
  if (actorId === '') return null
  let latest: number | null = null
  for (const run of runs) {
    if (run.actor_id !== actorId) continue
    if (latest === null || run.id > latest) latest = run.id
  }
  return latest
}

// ---------------------------------------------------------------------------
// Lead → Worker/Reviewer actor hierarchy (flat parent_run_id only)
// ---------------------------------------------------------------------------

/** One node of the actor forest: an actor, its turns and nested children. */
export interface ActorForestNode {
  actor: TaskActor
  /** The actor's own recorded turns (actor_id match), newest first. */
  turns: TaskRun[]
  /** Actorless runs whose parent resolves to this actor, newest first. */
  delegatedRuns: TaskRun[]
  /** Child actors nested under this one, in original actor order. */
  children: ActorForestNode[]
}

/** A run's parent evidence resolves only under the daemon's tree guards. */
function parentRunOf(run: TaskRun, byId: Map<number, TaskRun>): TaskRun | undefined {
  if (run.parent_run_id === undefined) return undefined
  const parent = byId.get(run.parent_run_id)
  // Exact store.BuildRunTree guards: same task, strictly earlier id.
  return parent !== undefined && parent.task_id === run.task_id && parent.id < run.id ? parent : undefined
}

/**
 * Build the Lead → Worker/Reviewer actor forest for the ActorPanel.
 *
 * Evidence comes ONLY from flat `task.runs` `parent_run_id` fields (the
 * daemon's run_tree projection is deliberately not consulted — the flat
 * fields are sufficient and avoid conflicting wire evidence), mirroring the
 * strict store.BuildRunTree guards:
 * - an actor's turns are grouped by `actor_id`, newest (highest run id)
 *   first;
 * - a child actor nests under a parent actor only when ALL of its resolved
 *   cross-actor parent evidence agrees on that one parent;
 * - missing parent ids, unresolved or ambiguous evidence, and cycles in the
 *   collapsed actor graph keep the involved actors as visible roots;
 * - actors are deduped by id (first occurrence wins, original order kept).
 *
 * Actorless delegated runs whose parent resolves to a known actor attach to
 * that actor (`delegatedRuns`) as selectable legacy run items — never by
 * guessing from `role`. Everything unresolved simply stays un-nested: every
 * run remains reachable through the existing run list and selector.
 */
export function buildActorForest(actors: readonly TaskActor[], runs: readonly TaskRun[]): ActorForestNode[] {
  const actorById = new Map<string, TaskActor>()
  const ordered: TaskActor[] = []
  for (const actor of actors) {
    if (actorById.has(actor.id)) continue
    actorById.set(actor.id, actor)
    ordered.push(actor)
  }
  const runById = new Map(runs.map((run) => [run.id, run]))
  const turnsOf = new Map<string, TaskRun[]>()
  for (const run of runs) {
    if (run.actor_id === undefined || run.actor_id === '') continue
    const list = turnsOf.get(run.actor_id)
    if (list === undefined) turnsOf.set(run.actor_id, [run])
    else list.push(run)
  }
  for (const list of turnsOf.values()) list.sort((a, b) => b.id - a.id)

  // Collapsed cross-actor parent evidence: an actor maps to at most one
  // parent actor, and only on unanimous resolved evidence.
  const parentOf = new Map<string, string>()
  for (const actor of ordered) {
    let parent: string | undefined
    let resolved = 0
    let ambiguous = false
    for (const run of turnsOf.get(actor.id) ?? []) {
      const parentRun = parentRunOf(run, runById)
      const owner = parentRun?.actor_id
      // Only resolved, known, CROSS-ACTOR parents count as evidence.
      if (parentRun === undefined || owner === undefined || owner === '' || !actorById.has(owner)) continue
      if (owner === actor.id) continue
      if (parent === undefined) parent = owner
      else if (parent !== owner) {
        ambiguous = true
        break
      }
      resolved += 1
    }
    if (!ambiguous && resolved > 0 && parent !== undefined) parentOf.set(actor.id, parent)
  }

  // Cycle detection over the collapsed parent graph; cycle members stay roots.
  const mark = new Map<string, 'visiting' | 'done'>()
  const cyclic = new Set<string>()
  const visit = (id: string, path: string[]): void => {
    const state = mark.get(id)
    if (state === 'done') return
    if (state === 'visiting') {
      for (const member of path.slice(path.indexOf(id))) cyclic.add(member)
      return
    }
    mark.set(id, 'visiting')
    const parent = parentOf.get(id)
    if (parent !== undefined) visit(parent, [...path, id])
    mark.set(id, 'done')
  }
  for (const actor of ordered) visit(actor.id, [])

  const childrenOf = new Map<string, TaskActor[]>()
  for (const actor of ordered) {
    if (cyclic.has(actor.id)) continue
    const parent = parentOf.get(actor.id)
    // Cycle members stay roots themselves, but still accept non-cycle children
    // (a child under a root-rendered parent cannot close a cycle).
    if (parent === undefined) continue
    const siblings = childrenOf.get(parent)
    if (siblings === undefined) childrenOf.set(parent, [actor])
    else siblings.push(actor)
  }

  // Actorless delegated runs attach under the actor that owns their parent.
  const delegatedOf = new Map<string, TaskRun[]>()
  for (const run of runs) {
    if (run.actor_id !== undefined && run.actor_id !== '') continue
    const parentRun = parentRunOf(run, runById)
    const owner = parentRun?.actor_id
    if (owner === undefined || owner === '' || !actorById.has(owner)) continue
    const list = delegatedOf.get(owner)
    if (list === undefined) delegatedOf.set(owner, [run])
    else list.push(run)
  }
  for (const list of delegatedOf.values()) list.sort((a, b) => b.id - a.id)

  const nodeOf = new Map<string, ActorForestNode>()
  for (const actor of ordered) {
    nodeOf.set(actor.id, {
      actor,
      turns: turnsOf.get(actor.id) ?? [],
      delegatedRuns: delegatedOf.get(actor.id) ?? [],
      children: [],
    })
  }
  for (const [parent, children] of childrenOf) {
    nodeOf.get(parent)!.children = children.map((child) => nodeOf.get(child.id)!)
  }
  return ordered
    .filter((actor) => !parentOf.has(actor.id) || cyclic.has(actor.id))
    .map((actor) => nodeOf.get(actor.id)!)
}

/** Runs count as active exactly when their store status is starting/running. */
export function runIsActive(run: Pick<TaskRun, 'status'>): boolean {
  return run.status === 'starting' || run.status === 'running'
}

/**
 * Honest per-run duration display: active runs have no duration yet,
 * finished runs show their recorded duration, and a run without a usable
 * recorded duration renders as unavailable instead of a fake zero.
 */
export function describeTurnDuration(run: Pick<TaskRun, 'status' | 'duration_ms' | 'finished_at'>): string {
  if (runIsActive(run)) return 'active'
  if (run.finished_at === undefined || run.duration_ms <= 0) return '—'
  return formatDuration(run.duration_ms)
}

export interface ActorTurnTotals {
  turns: number
  /** True while any of the actor's turns is starting/running. */
  active: boolean
  /** Summed finished durations; null while active, empty, or incomplete. */
  durationMs: number | null
  /** Summed token counts; null when the actor has no recorded turns. */
  tokensIn: number | null
  tokensOut: number | null
  /** Union of the actor's changed files, first-seen order, no duplicates. */
  changedFiles: string[]
}

/**
 * Aggregate one actor's recorded turns. Values stay honest: a running turn
 * makes the duration total unknown (it is still accruing), and a finished
 * turn without a recorded duration makes it incomplete, so both surface as
 * null rather than a silently partial sum.
 */
export function actorTurnTotals(turns: readonly TaskRun[]): ActorTurnTotals {
  const active = turns.some(runIsActive)
  // Totals stay honest: a running turn is still accruing, a finished turn
  // without a recorded duration leaves the duration sum incomplete, and a
  // turn without a usable token count leaves the token sum unknown — all
  // surface as null instead of a silently partial number.
  const completeDurations = turns.every((turn) => turn.finished_at !== undefined && turn.duration_ms > 0)
  const durationMs =
    turns.length === 0 || active || !completeDurations ? null : turns.reduce((sum, turn) => sum + turn.duration_ms, 0)
  const completeTokens = turns.every((turn) => Number.isFinite(turn.tokens_in) && Number.isFinite(turn.tokens_out))
  const tokensIn = turns.length === 0 || !completeTokens ? null : turns.reduce((sum, turn) => sum + turn.tokens_in, 0)
  const tokensOut = turns.length === 0 || !completeTokens ? null : turns.reduce((sum, turn) => sum + turn.tokens_out, 0)
  return {
    turns: turns.length,
    active,
    durationMs,
    tokensIn,
    tokensOut,
    changedFiles: [...new Set(turns.flatMap((turn) => turn.changed_files))],
  }
}

/** One-line honest totals for an actor card: turns, duration, tokens. */
export function describeActorTotals(totals: ActorTurnTotals): string {
  if (totals.turns === 0) return ''
  const parts = [`${totals.turns} turn${totals.turns === 1 ? '' : 's'}`]
  if (totals.active) parts.push('active')
  else if (totals.durationMs !== null) parts.push(formatDuration(totals.durationMs))
  else parts.push('—')
  if (totals.tokensIn !== null && totals.tokensOut !== null) {
    // Active usage is still accruing: the shown tokens are only what has
    // been recorded so far.
    parts.push(
      totals.active
        ? `${formatTokens(totals.tokensIn, totals.tokensOut)} (recorded so far)`
        : formatTokens(totals.tokensIn, totals.tokensOut),
    )
  }
  return parts.join(' · ')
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

/** Compact token count: 0, 999, 1.0k, 12.5k, 1.2m — missing or non-finite as —. */
export function formatTokenCount(count: number): string {
  if (!Number.isFinite(count)) return '—'
  if (count <= 0) return '0'
  if (count < 1000) return String(count)
  if (count < 1_000_000) return `${(count / 1000).toFixed(count < 10_000 ? 1 : 0)}k`
  return `${(count / 1_000_000).toFixed(1)}m`
}

/** Per-direction token display; a missing side renders as —, never a fake 0. */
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
  state: string
  revision: number
  attentionId: number | null
  attentionRevision: number | null
  attentionKind: string | null
  attentionStatus: string | null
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
    state: snapshot.task.state,
    revision: snapshot.task.revision,
    attentionId: snapshot.attention?.id ?? null,
    attentionRevision: snapshot.attention?.revision ?? null,
    attentionKind: snapshot.attention?.kind ?? null,
    attentionStatus: snapshot.attention?.status ?? null,
    pendingEffect: snapshot.task.pending_effect ?? '',
  }
}

/**
 * A held retry applies only when the user repeats the exact same intent and
 * the snapshot is unchanged in every guarded field (task state + revision,
 * attention id + revision + kind + status, pending effect). Otherwise a
 * fresh key must be generated.
 */
export function heldRetryMatches(held: HeldActionRetry, endpoint: ActionEndpoint, snapshot: ControlSnapshot): boolean {
  if (held.endpoint !== endpoint) return false
  const guard = retryGuardFromSnapshot(snapshot)
  return (
    held.guard.taskId === guard.taskId &&
    held.guard.state === guard.state &&
    held.guard.revision === guard.revision &&
    held.guard.attentionId === guard.attentionId &&
    held.guard.attentionRevision === guard.attentionRevision &&
    held.guard.attentionKind === guard.attentionKind &&
    held.guard.attentionStatus === guard.attentionStatus &&
    held.guard.pendingEffect === guard.pendingEffect
  )
}

/**
 * Bounded, single-line, action-scoped failure text. The ApiFailure message /
 * cause was already secret-redacted at parse time; here it is composed with
 * the failing action and state-appropriate guidance, then re-bounded.
 *
 * An ambiguous failure (transport, unreadable response, 5xx) is ALWAYS
 * phrased as an unknown outcome: a network failure never claims the daemon
 * did not receive the write.
 */
export function describeActionFailure(actionLabel: string, failure: ApiFailure): string {
  switch (failure.kind) {
    case 'unauthorized':
      return clip(`${actionLabel} was not applied: your session has expired. Sign in again.`)
    case 'server': {
      const code = failure.code || 'error'
      if (failure.status === 409) {
        return clip(
          `${actionLabel} conflicts with the current task state (HTTP 409 ${code}): ${failure.message} — refresh the task and review the new state.`,
        )
      }
      if (failure.status >= 500) {
        return clip(`${actionLabel} outcome is unknown (HTTP ${failure.status} ${code}): ${failure.message}`)
      }
      return clip(`${actionLabel} was rejected (HTTP ${failure.status} ${code}): ${failure.message}`)
    }
    case 'malformed':
      if (failure.status >= 400 && failure.status < 500) {
        return clip(`${actionLabel} was rejected (HTTP ${failure.status}). ${failure.message}`)
      }
      return clip(
        `${actionLabel} outcome is unknown. The response was unreadable (HTTP ${failure.status}): ${failure.message}`,
      )
    case 'network':
      return clip(`${actionLabel} could not be confirmed. The outcome is unknown: ${failure.cause}`)
  }
}

/**
 * Recovery guidance after an ambiguous failure, described from the CURRENT
 * fresh snapshot under the exact submit policy: the held intent may replay
 * only when the plan still offers the enabled action, every guarded field
 * (revision, attention id + revision, pending effect) is unchanged, and the
 * rebuilt request body is byte-exact. Kept separate from the original
 * diagnostic so truncation cannot hide either part.
 */
export function describeActionRecovery(actionLabel: string, held: HeldActionRetry, snapshot: ControlSnapshot): string {
  const action = planTaskActions(snapshot).find((candidate) => candidate.id === held.endpoint)
  if (action === undefined) {
    return clip(
      `${actionLabel} is no longer available while the task is ${humanizeTaskState(snapshot.task.state).toLowerCase()}; review the refreshed task before acting.`,
    )
  }
  if (!action.enabled) {
    const reason = action.disabledReason ?? ''
    return clip(
      `${actionLabel} is paused: ${reason !== '' ? `${reason} ` : ''}Review the refreshed task before acting.`,
    )
  }
  const resolution = resolveAttempt(held, action, snapshot, held.text)
  if (resolution.kind === 'reuse') {
    return clip(
      `${actionLabel} outcome is unknown. The refreshed task is unchanged (rev ${snapshot.task.revision}, ${humanizeTaskState(snapshot.task.state)}); an explicit retry reuses the same Idempotency-Key.`,
    )
  }
  if (resolution.kind === 'blocked') return resolution.reason
  return clip(`${actionLabel} outcome is unknown; review the refreshed task before acting.`)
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
  // The strict state/effect plan gates every resolution: a disabled action is
  // blocked outright with the daemon-mirrored reason, held intent or not.
  if (!plan.enabled) {
    return {
      kind: 'blocked',
      reason: plan.disabledReason ?? `${plan.label} is not available in the current task state.`,
    }
  }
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

/**
 * Exact suffixes older daemons appended to reconcile reasons and raw
 * attention prompts (reconcile.Diagnostic). Applied to both the displayed
 * reason and the raw attention prompt so stale command guidance disappears
 * while actual user questions and any other meaningful text are kept.
 */
const LEGACY_DIAGNOSTIC_SUFFIXES = [
  ' If the merge did not land, use resolve_unmerged.',
  ' If the remote write did not happen, use resume.',
] as const

/**
 * Strip the exact legacy reconcile diagnostic suffixes for display, in the
 * same order as the daemon's `reconcile.Diagnostic`; any other text —
 * including actual user questions — is kept untouched.
 */
export function stripLegacyDiagnostic(text: string): string {
  let out = text
  for (const suffix of LEGACY_DIAGNOSTIC_SUFFIXES) {
    if (out.endsWith(suffix)) out = out.slice(0, out.length - suffix.length)
  }
  return out
}
