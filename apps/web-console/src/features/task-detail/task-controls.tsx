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

import type { PlannedAction, TaskActionId, TaskState } from './task-detail-model'
import { describePendingEffect, humanizeTaskState, parsePendingEffect, validateActionText } from './task-detail-model'

/** Controlled drafts keyed by action id; owned by the page. */
export type ActionDrafts = Readonly<Record<string, string>>

export interface ActionFailureView {
  actionId: TaskActionId
  actionLabel: string
  message: string
  /** True when the outcome is unknown (network/5xx/malformed). */
  ambiguous: boolean
}

export interface TaskControlsProps {
  state: TaskState
  /** Pending-effect journal record, shown for context in reconcile states. */
  pendingEffect: string
  plan: PlannedAction[]
  busyAction: TaskActionId | null
  failure: ActionFailureView | null
  /** Action id whose held ambiguous retry still matches this snapshot. */
  heldRetry: TaskActionId | null
  /** False while waiting for the first successful snapshot after a failure. */
  snapshotFresh: boolean
  drafts: ActionDrafts
  onDraftChange: (actionId: TaskActionId, value: string) => void
  onSubmit: (action: PlannedAction, text: string) => void
  onDismissFailure: () => void
}

/** Pure draft update so tests can assert preservation semantics directly. */
export function updateDraft(drafts: ActionDrafts, actionId: TaskActionId, value: string): ActionDrafts {
  return { ...drafts, [actionId]: value }
}

function globalDisabledReason(busyAction: TaskActionId | null, snapshotFresh: boolean): string | null {
  if (!snapshotFresh) return 'Waiting for a fresh task snapshot after the last failure'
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
  pendingEffect,
  plan,
  busyAction,
  failure,
  heldRetry,
  snapshotFresh,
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
            className="rounded-full border border-amber-300 bg-amber-50 px-2 py-0.5 text-xs font-medium text-amber-800"
            data-testid="controls-stale"
          >
            Refreshing…
          </span>
        )}
      </div>

      {effectSummary !== '' && (
        <p
          className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 px-2 py-1 text-xs text-amber-800"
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
          className="wrap-anywhere rounded-lg border border-red-300 bg-red-50 p-2.5 text-xs text-red-800"
        >
          <p>{failure.message}</p>
          <button
            type="button"
            className="mt-1.5 min-h-7 rounded-md border border-red-300 bg-white px-2 py-0.5 font-medium hover:bg-red-100"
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
            const disabled = !action.enabled || globalReason !== null
            const reason = action.disabledReason ?? globalReason ?? ''
            const draft = drafts[action.id] ?? ''
            const validation =
              action.requiresText || action.exactText !== null
                ? validateActionText(action, draft)
                : { ok: true as const, value: '' }
            const textBlocker = !disabled && !validation.ok ? validation.reason : null
            const finalDisabled = disabled || textBlocker !== null
            const title = finalDisabled ? reason || textBlocker || '' : action.hint
            return (
              <li key={action.id} className="flex min-w-0 flex-col gap-1" data-action-item={action.id}>
                {action.requiresText && (
                  <label
                    className="flex min-w-0 flex-col gap-1 text-xs text-muted-foreground"
                    htmlFor={`action-input-${action.id}`}
                  >
                    {action.exactText !== null ? `Confirmation command (${action.exactText})` : 'Message'}
                    <textarea
                      id={`action-input-${action.id}`}
                      data-testid={`action-text-${action.id}`}
                      value={draft}
                      onChange={(event) => onDraftChange(action.id, event.target.value)}
                      rows={action.exactText !== null ? 2 : 3}
                      disabled={busyAction !== null}
                      placeholder={action.exactText !== null ? action.exactText : 'Type your message for the task…'}
                      className="wrap-anywhere min-h-16 w-full resize-y rounded-md border border-input bg-background px-2 py-1.5 text-sm text-foreground outline-none focus:ring-2 focus:ring-primary/40 disabled:opacity-50"
                    />
                    {textBlocker !== null && (
                      <span className="text-red-700" data-testid={`action-text-hint-${action.id}`}>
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
                    {busyAction === action.id ? 'Working…' : action.label}
                  </button>
                  {heldRetry === action.id && !finalDisabled && (
                    <span className="text-xs text-amber-800" data-testid="action-retry-note" data-action={action.id}>
                      Last outcome unknown — retrying reuses the same Idempotency-Key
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
