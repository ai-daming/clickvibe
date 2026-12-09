/**
 * Actors + mailbox panel for the task detail page.
 *
 * Renders the daemon's public actor view and mailbox metadata ONLY — these
 * fields are the server-side redacted display projection, and the raw message
 * payload never travels over the wire. Read failures are panel-local: the
 * rest of the page keeps working, and recovery is a manual retry button
 * (the actors query never auto-retries).
 *
 * Actors render as the Lead → Worker/Reviewer forest built by
 * `buildActorForest` from flat `parent_run_id` evidence: child actor li nodes
 * nest inside their resolved parent actor's li, and actorless delegated runs
 * render as selectable legacy run items under the parent actor. Unresolved
 * or ambiguous evidence stays at the roots.
 */

import type { ApiFailure } from '@/lib/api-error'
import { describeSessionFailure } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import {
  type ActorForestNode,
  actorTurnTotals,
  describeActorTotals,
  describeTurnDuration,
  formatTimestamp,
  formatTokens,
  type MailboxMessage,
  type TaskActor,
} from './task-detail-model'

export interface ActorPanelProps {
  actors: TaskActor[]
  mailbox: MailboxMessage[]
  isLoading: boolean
  error: ApiFailure | null
  onRetry: () => void
  /** Present when the actor card must select the actor's LATEST associated run. */
  onSelectActor?: ((actorId: string) => void) | undefined
  /** Present when the actor's individual turns must be selectable by run ID. */
  onSelectActorRun?: ((runId: number) => void) | undefined
  /** The run currently selected in the shared task.runs namespace. */
  selectedRunId?: number | null | undefined
  /** The Lead → Worker/Reviewer actor forest (flat parent_run_id evidence). */
  forest?: readonly ActorForestNode[] | undefined
  /** When present, the panel header offers the task's talk-log audit download. */
  taskId?: string | undefined
}

const ACTOR_STATES = new Set(['running', 'idle', 'failed', 'closed'])

function actorStateTone(state: string): string {
  switch (state) {
    case 'running':
      return 'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300'
    case 'idle':
      return 'border-border bg-muted text-muted-foreground'
    case 'failed':
      return 'border-red-300 bg-red-50 text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
    case 'closed':
      return 'border-border bg-muted text-muted-foreground'
    default:
      return 'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300'
  }
}

function mailboxStatusTone(status: string): string {
  switch (status) {
    case 'pending':
      return 'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300'
    case 'delivered':
      return 'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300'
    case 'dropped':
      return 'border-red-300 bg-red-50 text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
    default:
      return 'border-border bg-muted text-muted-foreground'
  }
}

/**
 * Actors and recent mailbox messages. Stable testids: `panel-actors`,
 * `actor-list`, `actor-item`, `actor-children`, `actor-delegated`,
 * `actor-latest`, `actor-turn`, `actor-turns`, `actor-totals`,
 * `mailbox-list`, `mailbox-item`, `actors-error`, `actors-retry`,
 * `talk-log-download`.
 *
 * When selection handlers are provided each actor li carries one button per
 * association over the shared task.runs ID namespace: the latest-actor
 * button (newest turn by run ID), a distinct button for every individual
 * turn, and one legacy run item per actorless delegated run — each showing
 * honest duration/token counts. Child actor li nodes nest inside their
 * resolved parent's li (`actor-children`). The card aggregates its turns
 * (active turns surface as `active`, missing durations as `—`). Buttons
 * contain only phrasing elements and are never nested. Actors without
 * recorded turns render disabled.
 */
export function ActorPanel({
  actors,
  mailbox,
  isLoading,
  error,
  onRetry,
  onSelectActor,
  onSelectActorRun,
  selectedRunId,
  forest,
  taskId,
}: ActorPanelProps) {
  const selectable = typeof onSelectActor === 'function'
  // Without a forest the panel renders plain, flat actor cards.
  const displayForest: readonly ActorForestNode[] =
    forest ?? actors.map((actor) => ({ actor, turns: [], delegatedRuns: [], children: [] }))

  const renderActorNode = (node: ActorForestNode, depth: number) => {
    const { actor } = node
    const actorRuns = node.turns
    const turnCount = actorRuns.length
    const latestRun = actorRuns[0]
    const totals = actorTurnTotals(actorRuns)
    const body = (
      <>
        <span className="flex min-w-0 items-center gap-2">
          <span className="rounded-full border border-border bg-muted px-2 py-0.5 text-xs font-medium capitalize">
            {actor.role}
          </span>
          <span className="truncate text-sm font-medium" title={actor.label}>
            {actor.label || actor.id}
          </span>
          {selectable && turnCount > 0 && (
            <span
              data-testid="actor-turns"
              className="shrink-0 rounded-full border border-border bg-muted px-1.5 py-px text-xs font-medium tabular-nums"
            >
              {turnCount} turn{turnCount === 1 ? '' : 's'}
            </span>
          )}
          <span
            className={cn(
              'ml-auto shrink-0 rounded-full border px-2 py-0.5 text-xs font-medium',
              ACTOR_STATES.has(actor.state) ? actorStateTone(actor.state) : actorStateTone('unknown'),
            )}
          >
            {actor.state}
          </span>
        </span>
        <span
          className="mt-1 block truncate text-xs text-muted-foreground"
          title={`${actor.backend} ${actor.model}`.trim()}
        >
          {[actor.backend, actor.model].filter((value) => value !== '').join(' · ') || '—'}
        </span>
        {actor.worktree_path !== '' && (
          <span className="mt-1 block truncate font-mono text-xs text-muted-foreground" title={actor.worktree_path}>
            {actor.worktree_path}
          </span>
        )}
        {actor.changed_files.length > 0 && (
          <span className="mt-1 block truncate text-xs text-muted-foreground" title={actor.changed_files.join(', ')}>
            Changed: {actor.changed_files.join(', ')}
          </span>
        )}
        {totals.turns > 0 && (
          <span className="mt-1 block text-xs text-muted-foreground" data-testid="actor-totals">
            {describeActorTotals(totals)}
            {totals.changedFiles.length > 0
              ? ` · ${totals.changedFiles.length} file${totals.changedFiles.length === 1 ? '' : 's'} changed`
              : ''}
          </span>
        )}
        {actor.last_summary !== '' && (
          <span className="mt-1 block wrap-anywhere text-xs text-muted-foreground" data-testid="actor-summary">
            {actor.last_summary}
          </span>
        )}
        <span className="mt-1 block text-xs text-muted-foreground">
          {actor.last_action !== '' ? `${actor.last_action} · ` : ''}
          updated {formatTimestamp(actor.updated_at)}
          {actor.base_sha !== '' ? ` · base ${actor.base_sha.slice(0, 8)}` : ''}
        </span>
      </>
    )
    if (!selectable) {
      return (
        <li key={actor.id} data-testid="actor-item" data-actor-id={actor.id} className="rounded-lg border bg-card p-3">
          {body}
        </li>
      )
    }
    const noTurns = turnCount === 0
    const latestSelected = latestRun !== undefined && selectedRunId === latestRun.id
    return (
      <li key={actor.id} data-testid="actor-item" data-actor-id={actor.id} data-depth={depth} className="min-w-0">
        <button
          type="button"
          onClick={() => onSelectActor?.(actor.id)}
          aria-pressed={latestSelected}
          disabled={noTurns}
          data-testid="actor-latest"
          data-run-id={latestRun?.id ?? ''}
          data-selected={latestSelected}
          data-turns={turnCount}
          title={
            noTurns ? 'No recorded turns for this actor yet' : `Open the latest turn of ${actor.label || actor.id}`
          }
          className={cn(
            'w-full min-w-0 rounded-lg border p-3 text-left transition-colors',
            latestSelected ? 'border-primary bg-accent' : 'border-border bg-card hover:bg-accent/60',
            noTurns && 'cursor-not-allowed opacity-60',
          )}
        >
          {body}
        </button>
        {node.delegatedRuns.length > 0 && (
          <ul
            aria-label={`Runs delegated to ${actor.label || actor.id}`}
            data-testid="actor-delegated-list"
            className="mt-1.5 flex min-w-0 flex-col gap-1"
          >
            {node.delegatedRuns.map((run) => {
              const runSelected = selectedRunId === run.id
              return (
                <li key={run.id} data-testid="actor-delegated-item" data-run-id={run.id}>
                  <button
                    type="button"
                    onClick={() => onSelectActorRun?.(run.id)}
                    aria-pressed={runSelected}
                    data-testid="actor-delegated"
                    data-run-id={run.id}
                    title={`Open delegated run #${run.id} (${run.role || run.stage || 'run'})`}
                    className={cn(
                      'flex min-h-8 w-full min-w-0 items-center gap-2 rounded-md border px-2 py-1 text-left text-xs transition-colors',
                      runSelected ? 'border-primary bg-accent' : 'border-border bg-background hover:bg-accent/60',
                    )}
                  >
                    <span className="min-w-0 truncate font-semibold tabular-nums">Run #{run.id}</span>
                    <span className="min-w-0 truncate capitalize">{run.role || run.stage || 'run'}</span>
                    <span className="ml-auto shrink-0 text-muted-foreground">
                      {describeTurnDuration(run)} · {formatTokens(run.tokens_in, run.tokens_out)}
                    </span>
                  </button>
                </li>
              )
            })}
          </ul>
        )}
        {actorRuns.length > 1 && (
          <ul
            aria-label={`Individual turns of ${actor.label || actor.id}`}
            data-testid="actor-turns-list"
            className="mt-1.5 flex min-w-0 flex-col gap-1"
          >
            {actorRuns.map((run) => {
              const turnSelected = selectedRunId === run.id
              return (
                <li key={run.id} data-testid="actor-turn-item" data-run-id={run.id}>
                  <button
                    type="button"
                    onClick={() => onSelectActorRun?.(run.id)}
                    aria-pressed={turnSelected}
                    data-testid="actor-turn"
                    data-run-id={run.id}
                    title={`Open turn #${run.id} of ${actor.label || actor.id}`}
                    className={cn(
                      'flex min-h-8 w-full min-w-0 flex-col gap-0.5 rounded-md border px-2 py-1 text-left text-xs transition-colors',
                      turnSelected ? 'border-primary bg-accent' : 'border-border bg-background hover:bg-accent/60',
                    )}
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <span className="min-w-0 truncate font-semibold tabular-nums">Turn #{run.id}</span>
                      <span
                        className="ml-auto shrink-0 rounded-full border border-border bg-muted px-1.5 py-px font-medium"
                        data-status={run.status}
                      >
                        {run.status}
                      </span>
                    </span>
                    <span className="wrap-anywhere block text-muted-foreground">
                      {describeTurnDuration(run)} · {formatTokens(run.tokens_in, run.tokens_out)}
                      {run.changed_files.length > 0
                        ? ` · ${run.changed_files.length} file${run.changed_files.length === 1 ? '' : 's'}`
                        : ''}
                    </span>
                  </button>
                </li>
              )
            })}
          </ul>
        )}
        {node.children.length > 0 && (
          <ul
            aria-label={`Actors delegated by ${actor.label || actor.id}`}
            data-testid="actor-children"
            className="ml-1 mt-1.5 flex min-w-0 flex-col gap-2 border-l border-border pl-2.5"
          >
            {node.children.map((child) => renderActorNode(child, depth + 1))}
          </ul>
        )}
      </li>
    )
  }

  return (
    <section aria-label="Actors and mailbox" data-testid="panel-actors" className="flex min-h-0 min-w-0 flex-col gap-3">
      <header className="flex shrink-0 items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">Actors</h2>
        <span className="ml-auto text-xs text-muted-foreground" data-testid="actors-count">
          {actors.length} actor{actors.length === 1 ? '' : 's'} · {mailbox.length} message
          {mailbox.length === 1 ? '' : 's'}
        </span>
        {taskId !== undefined && taskId !== '' && (
          <a
            href={`/api/v1/tasks/${encodeURIComponent(taskId)}/talk-log`}
            download=""
            data-testid="talk-log-download"
            className="min-h-8 shrink-0 rounded-md border border-border bg-background px-2 py-1 text-xs font-medium text-foreground transition-colors hover:bg-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
          >
            Download talk log
          </a>
        )}
      </header>

      {error !== null && (
        <div
          role="status"
          data-testid="actors-error"
          className="wrap-anywhere rounded-lg border border-red-300 bg-red-50 p-3 text-xs text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
        >
          <p className="font-medium">The actor panel could not be loaded.</p>
          <p className="mt-1">{describeSessionFailure(error)}</p>
          <button
            type="button"
            onClick={onRetry}
            data-testid="actors-retry"
            className="mt-2 min-h-8 rounded-md border border-red-300 bg-white px-2 py-1 text-xs font-medium text-red-800 hover:bg-red-100 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300 dark:bg-red-500/10 dark:hover:bg-red-500/20"
          >
            Retry
          </button>
        </div>
      )}

      {error === null && isLoading && (
        <p className="text-xs text-muted-foreground" data-testid="actors-loading">
          Loading actors…
        </p>
      )}

      {error === null && !isLoading && actors.length === 0 && (
        <p className="text-xs text-muted-foreground" data-testid="actors-empty">
          No actors have joined this task yet.
        </p>
      )}

      {error === null && !isLoading && actors.length > 0 && (
        <ul className="flex min-h-0 flex-col gap-2 overflow-y-auto" data-testid="actor-list">
          {displayForest.map((node) => renderActorNode(node, 0))}
        </ul>
      )}

      {error === null && !isLoading && mailbox.length > 0 && (
        <>
          <h3 className="shrink-0 text-sm font-semibold">Mailbox</h3>
          <ul className="flex min-h-0 flex-col gap-1.5 overflow-y-auto" data-testid="mailbox-list">
            {mailbox.map((message) => (
              <li
                key={message.id}
                data-testid="mailbox-item"
                data-status={message.status}
                className="rounded-lg border bg-card px-3 py-2"
              >
                <div className="flex min-w-0 items-center gap-2 text-xs">
                  <span className="min-w-0 truncate font-medium">{message.kind}</span>
                  {message.interrupt && (
                    <span className="shrink-0 rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px font-medium text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300">
                      interrupt
                    </span>
                  )}
                  <span
                    className={cn(
                      'ml-auto shrink-0 rounded-full border px-1.5 py-px font-medium',
                      mailboxStatusTone(message.status),
                    )}
                  >
                    {message.status}
                  </span>
                </div>
                <p className="mt-0.5 truncate text-xs text-muted-foreground">
                  {message.from_actor_id !== '' ? `${message.from_actor_id} → ` : ''}
                  {message.to_actor_id} · {formatTimestamp(message.created_at)}
                  {message.delivered_at !== '0001-01-01T00:00:00Z'
                    ? ` · delivered ${formatTimestamp(message.delivered_at)}`
                    : ''}
                </p>
              </li>
            ))}
          </ul>
        </>
      )}

      {error === null && !isLoading && mailbox.length === 0 && (
        <p className="text-xs text-muted-foreground" data-testid="mailbox-empty">
          No mailbox messages yet.
        </p>
      )}
    </section>
  )
}
