/**
 * State-aware human controls for the task detail page.
 *
 * The control set is derived from the pure `planTaskActions` snapshot policy,
 * so every disabled control names the exact reason the daemon would reject
 * the action. Drafts are controlled by the page (which stays mounted across
 * mobile tab switches), so text survives failures and tab toggles.
 *
 * Invariants mirrored here:
 * - One write in flight at a time; every control is disabled while an action
 *   is busy (no duplicate clicks).
 * - After a failure that requires a fresh snapshot (conflict, 5xx, network),
 *   controls stay unavailable until the page reports a fresh snapshot.
 * - When a prior ambiguous attempt is held, the note says the explicit retry
 *   reuses the same Idempotency-Key; the key/body choice stays in the page.
 */

import type { HeldActionRetry, PlannedAction, ReviewTakeover, TaskActionId, TaskState } from './task-detail-model'
import {
  describePendingEffect,
  humanizeTaskState,
  parsePendingEffect,
  readReviewDraft,
  validateActionText,
} from './task-detail-model'

/** Controlled drafts keyed by action id; owned by the page. */
export type ActionDrafts = Readonly<Record<string, string>>

export interface ActionFailureView {
  actionId: TaskActionId
  actionLabel: string
  message: string
  /** Separate recovery guidance from the CURRENT fresh snapshot (or null while pending/failed). */
  recovery: string | null
  /** True when the outcome is unknown (network/5xx/malformed). */
  ambiguous: boolean
  /** The persisted hold for the failed ambiguous intent, kept for recovery derivation. */
  hold: HeldActionRetry | null
}

/** How a held ambiguous attempt resolves against the current snapshot. */
export type HeldResolutionView = { kind: 'reuse' } | { kind: 'blocked'; reason: string }

export interface TaskControlsProps {
  state: TaskState
  reviewTakeover?: ReviewTakeover | undefined
  /** Pending-effect journal record, shown for context in reconcile states. */
  pendingEffect: string
  plan: PlannedAction[]
  busyAction: TaskActionId | null
  failure: ActionFailureView | null
  /**
   * Held ambiguous-attempt resolution per action id (only present on a fresh
   * snapshot): 'reuse' offers the same-key retry note; 'blocked' disables the
   * button for the identical draft with the reason. An edited draft has no
   * entry and stays submittable.
   */
  heldResolutions?: Partial<Record<TaskActionId, HeldResolutionView>> | undefined
  /** False while waiting for the first successful snapshot after a failure. */
  snapshotFresh: boolean
  approvalTarget?: string | undefined
  drafts: ActionDrafts
  onDraftChange: (actionId: TaskActionId, value: string) => void
  onSubmit: (action: PlannedAction, text: string) => void
  onDismissFailure: () => void
}

/** Pure draft update so tests can assert preservation semantics directly. */
export function updateDraft(drafts: ActionDrafts, actionId: TaskActionId, value: string): ActionDrafts {
  return { ...drafts, [actionId]: value }
}

/**
 * The failed action's preserved draft, rendered read-only inside the alert
 * once the action (and with it its live textarea) has disappeared from the
 * refreshed plan; null while the draft is still editable in place.
 */
function preservedDraftOf(failure: ActionFailureView, plan: PlannedAction[], drafts: ActionDrafts): string | null {
  const draft = drafts[failure.actionId] ?? ''
  if (draft === '' || failure.actionId === 'review_takeover') return null
  const action = plan.find((candidate) => candidate.id === failure.actionId)
  if (action !== undefined && action.requiresText) return null
  return draft
}

function globalDisabledReason(busyAction: TaskActionId | null, snapshotFresh: boolean): string | null {
  if (!snapshotFresh) return 'Waiting for a fresh task snapshot'
  if (busyAction !== null) return 'Another action is in flight'
  return null
}

/**
 * The available human controls for the current task state, with stable
 * testids `action-<id>`, `action-text-<id>`, `action-error`,
 * `action-retry-note` and `controls-stale`.
 */
export function TaskControls({
  state,
  reviewTakeover,
  pendingEffect,
  plan,
  busyAction,
  failure,
  heldResolutions,
  snapshotFresh,
  approvalTarget,
  drafts,
  onDraftChange,
  onSubmit,
  onDismissFailure,
}: TaskControlsProps) {
  const globalReason = globalDisabledReason(busyAction, snapshotFresh)
  const effect = parsePendingEffect(pendingEffect)
  const effectSummary = describePendingEffect(effect)

  return (
    <section aria-label="Task actions" data-testid="panel-controls" className="flex min-w-0 flex-col gap-3">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <h2 className="text-sm font-semibold">Actions</h2>
        <span
          className="rounded-full border border-border bg-muted px-2 py-0.5 text-xs text-muted-foreground"
          data-testid="controls-state"
        >
          {humanizeTaskState(state)}
        </span>
        {!snapshotFresh && (
          <span
            className="rounded-full border border-amber-300 bg-amber-50 px-2 py-0.5 text-xs font-medium text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
            data-testid="controls-stale"
          >
            Snapshot stale
          </span>
        )}
      </div>

      {effectSummary !== '' && (
        <p
          className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 px-2 py-1 text-xs text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
          data-testid="controls-pending-effect"
        >
          {effectSummary}
        </p>
      )}

      {failure !== null && (
        <div
          role="alert"
          data-testid="action-error"
          data-action={failure.actionId}
          className="wrap-anywhere rounded-lg border border-red-300 bg-red-50 p-2.5 text-xs text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
        >
          <p data-testid="action-error-message">{failure.message}</p>
          {failure.recovery !== null && failure.recovery !== '' && (
            <p className="mt-1" data-testid="action-recovery">
              {failure.recovery}
            </p>
          )}
          {preservedDraftOf(failure, plan, drafts) !== null && (
            <p className="mt-1" data-testid="action-error-draft">
              Preserved draft: <span className="wrap-anywhere">{preservedDraftOf(failure, plan, drafts)}</span>
            </p>
          )}
          <button
            type="button"
            className="mt-1.5 min-h-7 rounded-md border border-red-300 bg-white px-2 py-0.5 font-medium hover:bg-red-100 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300 dark:bg-red-500/10 dark:hover:bg-red-500/20"
            onClick={onDismissFailure}
            data-testid="action-error-dismiss"
          >
            Dismiss
          </button>
        </div>
      )}

      {plan.length === 0 ? (
        <p className="text-xs text-muted-foreground" data-testid="controls-none">
          No human actions are available while the task is {humanizeTaskState(state).toLowerCase()}.
        </p>
      ) : (
        <ul className="flex min-w-0 flex-col gap-3" data-testid="controls-list">
          {plan.map((action) => {
            const held = heldResolutions?.[action.id]
            const heldBlocked = held?.kind === 'blocked'
            const disabled = !action.enabled || globalReason !== null
            const reason = heldBlocked ? held.reason : (action.disabledReason ?? globalReason ?? '')
            const draft = drafts[action.id] ?? ''
            const validation = action.requiresText
              ? validateActionText(action, draft)
              : { ok: true as const, value: '' }
            const textBlocker = !disabled && !validation.ok ? validation.reason : null
            const finalDisabled = disabled || textBlocker !== null || heldBlocked
            const title = heldBlocked ? reason : finalDisabled ? reason || textBlocker || '' : action.hint
            return (
              <li key={action.id} className="flex min-w-0 flex-col gap-1" data-action-item={action.id}>
                {action.id === 'review_takeover' && reviewTakeover && (
                  <>
                    <ReviewVerdictFields
                      takeover={reviewTakeover}
                      draft={draft}
                      disabled={disabled}
                      onChange={(value) => onDraftChange(action.id, value)}
                    />
                    {textBlocker && (
                      <p role="status" className="text-xs text-red-700 dark:text-red-400">
                        {textBlocker}
                      </p>
                    )}
                  </>
                )}
                {action.requiresText && action.id !== 'review_takeover' && (
                  <label
                    className="flex min-w-0 flex-col gap-1 text-xs text-muted-foreground"
                    htmlFor={`action-input-${action.id}`}
                  >
                    Message
                    <textarea
                      id={`action-input-${action.id}`}
                      data-testid={`action-text-${action.id}`}
                      value={draft}
                      onChange={(event) => onDraftChange(action.id, event.target.value)}
                      rows={3}
                      disabled={busyAction !== null}
                      placeholder="Type your message for the task…"
                      className="wrap-anywhere min-h-16 w-full resize-y rounded-md border border-input bg-background px-2 py-1.5 text-sm text-foreground outline-none focus:ring-2 focus:ring-primary/40 disabled:opacity-50"
                    />
                    {textBlocker !== null && (
                      <span className="text-red-700 dark:text-red-400" data-testid={`action-text-hint-${action.id}`}>
                        {textBlocker}
                      </span>
                    )}
                  </label>
                )}
                <div className="flex min-w-0 items-center gap-2">
                  <button
                    type="button"
                    data-testid={`action-${action.id}`}
                    title={title}
                    disabled={finalDisabled}
                    onClick={() => onSubmit(action, draft)}
                    className="min-h-9 rounded-md border border-border bg-secondary px-3 text-sm font-medium text-secondary-foreground hover:bg-secondary/80 disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    {busyAction === action.id
                      ? 'Working…'
                      : action.id === 'approve_merge' && approvalTarget
                        ? `Approve merge into ${approvalTarget}`
                        : action.label}
                  </button>
                  {held?.kind === 'reuse' && !finalDisabled && (
                    <span
                      className="text-xs text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
                      data-testid="action-retry-note"
                      data-action={action.id}
                    >
                      Last outcome unknown — retrying reuses the same Idempotency-Key
                    </span>
                  )}
                  {heldBlocked && (
                    <span
                      className="text-xs text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
                      data-testid="action-retry-blocked"
                      data-action={action.id}
                    >
                      {held.reason}
                    </span>
                  )}
                </div>
                {(action.disabledReason !== null || action.hint !== '') && (
                  <p className="wrap-anywhere text-xs text-muted-foreground">{action.disabledReason ?? action.hint}</p>
                )}
              </li>
            )
          })}
        </ul>
      )}
    </section>
  )
}

function ReviewVerdictFields({
  takeover,
  draft,
  disabled,
  onChange,
}: {
  takeover: ReviewTakeover
  draft: string
  disabled: boolean
  onChange: (value: string) => void
}) {
  const value = readReviewDraft(draft)
  const inputClass = 'w-full rounded-md border border-input bg-background px-2 py-1.5 text-foreground'
  return (
    <fieldset disabled={disabled} className="space-y-2 rounded-md border border-border p-2 text-xs">
      <legend className="px-1 font-medium">独立审查结论</legend>
      <label className="block space-y-1">
        结论
        <select
          className={inputClass}
          value={value.verdict}
          data-testid="review-verdict"
          onChange={(event) => onChange(JSON.stringify({ ...value, verdict: event.target.value }))}
        >
          <option value="insufficient_evidence">证据不足，继续等待</option>
          <option value="pass">通过</option>
          <option value="changes_requested">要求修改</option>
        </select>
      </label>
      <label className="block space-y-1">
        说明（可选）
        <textarea
          className={inputClass}
          rows={2}
          maxLength={2048}
          value={value.summary}
          onChange={(event) => onChange(JSON.stringify({ ...value, summary: event.target.value }))}
        />
      </label>
      {(takeover.requirements ?? []).map(({ kind, name, command, command_from_evidence }, index) =>
        kind === 'manual' && (command_from_evidence || command) ? (
          <fieldset key={JSON.stringify([kind, name, command])} className="space-y-1 wrap-anywhere">
            <legend>{name}</legend>
            <label className="block space-y-1">
              {command_from_evidence ? '实际执行的命令' : '指定命令'}
              <input
                type="text"
                className={inputClass}
                maxLength={2048}
                data-testid={`review-evidence-command-${index}`}
                value={command_from_evidence ? (value.commands?.[index] ?? '') : command}
                readOnly={!command_from_evidence}
                onChange={(event) =>
                  onChange(JSON.stringify({ ...value, commands: { ...value.commands, [index]: event.target.value } }))
                }
              />
            </label>
            <label className="block space-y-1">
              通过证据（HTTPS）
              <input
                type="url"
                className={inputClass}
                maxLength={2048}
                placeholder="https://"
                data-testid={`review-evidence-url-${index}`}
                value={value.links[index] ?? ''}
                onChange={(event) =>
                  onChange(JSON.stringify({ ...value, links: { ...value.links, [index]: event.target.value } }))
                }
              />
            </label>
          </fieldset>
        ) : null,
      )}
    </fieldset>
  )
}
