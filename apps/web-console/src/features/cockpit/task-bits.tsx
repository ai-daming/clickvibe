import { TriangleAlert } from 'lucide-react'
import type { KeyboardEvent as ReactKeyboardEvent } from 'react'
import { Link } from 'react-router'
import { ATTENTION_STATES, type AttentionRecord, isTerminalTaskState, type TaskRecord } from '@/api/tasks'
import { Button } from '@/components/ui/button'
import { type AttentionRecoveryFailure, attentionForTask } from '@/features/cockpit/event-cache'
import { type ApiFailure, describeSessionFailure } from '@/lib/api-error'
import { adjacentTaskIndex, resolveListKeyAction } from '@/lib/keyboard'
import { cn } from '@/lib/utils'

/** Display labels; unknown future states fall back to their raw value. */
export const STATE_LABELS: Record<string, string> = {
  waiting_deps: 'Waiting for deps',
  queued: 'Queued',
  running: 'Running',
  needs_input: 'Needs input',
  reviewing: 'Reviewing',
  ready_to_merge: 'Ready to merge',
  merging: 'Merging',
  merged: 'Merged',
  reconcile: 'Reconcile',
  cancelled: 'Cancelled',
}

export const ATTENTION_KIND_LABELS: Record<string, string> = {
  needs_input: 'Needs input',
  ready_to_merge: 'Ready to merge',
  reconcile_required: 'Reconcile',
}

const ATTENTION_BADGE_CLASS =
  'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300'
const CLOSED_BADGE_CLASS = 'border-border bg-muted text-muted-foreground'
const ACTIVE_BADGE_CLASS =
  'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300'

export function stateBadgeClass(state: string): string {
  if (ATTENTION_STATES.includes(state)) return ATTENTION_BADGE_CLASS
  if (isTerminalTaskState(state)) return CLOSED_BADGE_CLASS
  return ACTIVE_BADGE_CLASS
}

export function TaskStateBadge({ state }: { state: string }) {
  return (
    <span
      data-testid="task-state-badge"
      data-state={state}
      className={cn(
        'inline-flex min-w-0 max-w-full wrap-anywhere items-center rounded-full border px-1.5 py-px text-xs font-medium',
        stateBadgeClass(state),
      )}
    >
      {Object.hasOwn(STATE_LABELS, state) ? STATE_LABELS[state] : state}
    </span>
  )
}

/** Deterministic "YYYY-MM-DD HH:MM" (UTC) rendering for tests and compactness. */
export function shortTimestamp(iso: string): string {
  const ms = Date.parse(iso)
  return Number.isFinite(ms) ? new Date(ms).toISOString().replace('T', ' ').slice(0, 16) : iso
}

export function byRecentUpdate(a: TaskRecord, b: TaskRecord): number {
  const left = Date.parse(a.updated_at)
  const right = Date.parse(b.updated_at)
  if (Number.isFinite(left) && Number.isFinite(right) && left !== right) return right - left
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

// Scope single-key shortcuts to a focused task link in this list.
function handleTaskListKeyDown(event: ReactKeyboardEvent<HTMLUListElement>) {
  if (!(event.target instanceof HTMLAnchorElement)) return
  const action = resolveListKeyAction({
    key: event.key,
    ctrlKey: event.ctrlKey,
    metaKey: event.metaKey,
    altKey: event.altKey,
    shiftKey: event.shiftKey,
    isComposing: event.nativeEvent.isComposing,
    keyCode: event.nativeEvent.keyCode,
    defaultPrevented: event.defaultPrevented,
    target: event.target,
  })
  if (action === null) return
  const links = Array.from(event.currentTarget.querySelectorAll<HTMLAnchorElement>(':scope > li > a'))
  const current = links.indexOf(event.target)
  const next = adjacentTaskIndex(current, links.length, action)
  const target = links[next]
  if (!target || next === current) return
  event.preventDefault()
  target.focus()
}

function TaskListItem({ task, attention }: { task: TaskRecord; attention: AttentionRecord | undefined }) {
  const target = task.effective_base_branch || task.base_branch
  return (
    <li>
      <Link
        to={`/tasks/${encodeURIComponent(task.id)}`}
        data-testid={`task-item-${task.id}`}
        className="block min-h-10 rounded-lg border bg-card p-3 shadow-sm transition-colors hover:bg-accent/40"
      >
        <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
          <TaskStateBadge state={task.state} />
          <span className="min-w-0 flex-1 truncate text-sm font-medium">{task.title || task.issue_key}</span>
        </div>
        <p className="mt-1 truncate text-xs text-muted-foreground">
          {task.repo} · #{task.issue_number} · updated {shortTimestamp(task.updated_at)}
        </p>
        {task.base_branch && target ? (
          <span
            className={cn(
              'mt-1 inline-flex max-w-full wrap-anywhere rounded-full border px-1.5 py-px text-xs',
              ATTENTION_BADGE_CLASS,
            )}
          >
            Explicit target {target}
          </span>
        ) : (
          target && <p className="mt-1 wrap-anywhere font-mono text-xs text-muted-foreground">{target}</p>
        )}
        {attention?.status === 'open' && (
          <p
            className="mt-1 truncate text-xs text-amber-800 dark:text-amber-300"
            data-testid={`task-attention-prompt-${task.id}`}
          >
            {ATTENTION_KIND_LABELS[attention.kind] ?? attention.kind}: {attention.prompt_text}
          </p>
        )}
      </Link>
    </li>
  )
}

export function TaskList({
  tasks,
  attentions,
  hint = true,
}: {
  tasks: TaskRecord[]
  attentions: Record<string, AttentionRecord> | undefined
  /** Show the j/k shortcut hint (single-column lists); the board renders one shared hint instead. */
  hint?: boolean
}) {
  return (
    <div>
      <ul className="space-y-2" onKeyDown={handleTaskListKeyDown} data-testid="task-list">
        {tasks.map((task) => (
          <TaskListItem key={task.id} task={task} attention={attentionForTask(attentions, task)} />
        ))}
      </ul>
      {hint && tasks.length > 0 && (
        <p className="mt-1 text-xs text-muted-foreground" data-testid="task-list-shortcut-hint">
          <kbd className="font-mono">j</kbd>/<kbd className="font-mono">k</kbd> move ·{' '}
          <kbd className="font-mono">↵</kbd> open
        </p>
      )}
    </div>
  )
}

/** Safe, bounded failure copy with an explicit retry. */
export function TasksErrorCard({
  message,
  onRetry,
  testId = 'tasks-error',
}: {
  message: string
  onRetry: () => void
  testId?: string
}) {
  return (
    <div
      role="alert"
      data-testid={testId}
      className="mb-4 rounded-xl border border-red-300 bg-red-50 p-4 text-sm text-red-900 shadow-sm dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
    >
      <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
        <div className="flex min-w-0 items-start gap-2">
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
          <p className="min-w-0 wrap-anywhere" data-testid={`${testId}-message`}>
            {message}
          </p>
        </div>
        <Button
          variant="outline"
          size="sm"
          className="min-h-10 shrink-0"
          onClick={onRetry}
          data-testid={`${testId}-retry`}
        >
          Retry
        </Button>
      </div>
    </div>
  )
}

export function failureMessage(error: ApiFailure): string {
  return describeSessionFailure(error)
}

/**
 * Shared failure notice for the missing-prompt detail reads, rendered in
 * place inside the attention queue on both Tasks and Attention. Shows the
 * bounded, single-line, redacted cause per failed task; while a retry pass
 * runs the action is disabled and announces the active attempt. A terminal
 * (non-retryable) failure shows its cause without a retry action — those
 * re-read automatically with the next task snapshot instead.
 */
export function AttentionRecoveryNotice({
  failures,
  busy,
  onRetry,
}: {
  failures: ReadonlyArray<AttentionRecoveryFailure>
  busy: boolean
  onRetry: () => void
}) {
  if (failures.length === 0) return null
  const retryable = failures.some((failure) => failure.retryable)
  return (
    <div
      role="alert"
      data-testid="attention-recovery"
      className="mt-2 rounded-xl border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 shadow-sm dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
    >
      <div className="flex min-w-0 items-start gap-2">
        <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        <div className="min-w-0 flex-1 space-y-1">
          {failures.map((failure) => (
            <p key={failure.taskId} data-testid="attention-recovery-message" className="min-w-0 wrap-anywhere">
              {failure.message}
            </p>
          ))}
        </div>
      </div>
      {/* Terminal-only notices never get a retry action, not even while an
          automatic attempt is busy — they re-read with the next snapshot. */}
      {retryable ? (
        <Button
          variant="outline"
          size="sm"
          className="mt-2 min-h-10"
          onClick={onRetry}
          disabled={busy}
          aria-busy={busy}
          data-testid="attention-recovery-retry"
        >
          {busy ? 'Retrying missing prompts…' : 'Retry missing prompts'}
        </Button>
      ) : null}
    </div>
  )
}
