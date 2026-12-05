/**
 * Actors + mailbox panel for the task detail page.
 *
 * Renders the daemon's public actor view and mailbox metadata ONLY — these
 * fields are the server-side redacted display projection, and the raw message
 * payload never travels over the wire. Read failures are panel-local: the
 * rest of the page keeps working, and recovery is a manual retry button
 * (the actors query never auto-retries).
 */

import type { ApiFailure } from '@/lib/api-error'
import { describeSessionFailure } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import type { MailboxMessage, TaskActor } from './task-detail-model'
import { formatTimestamp } from './task-detail-model'

export interface ActorPanelProps {
  actors: TaskActor[]
  mailbox: MailboxMessage[]
  isLoading: boolean
  error: ApiFailure | null
  onRetry: () => void
}

const ACTOR_STATES = new Set(['running', 'idle', 'failed', 'closed'])

function actorStateTone(state: string): string {
  switch (state) {
    case 'running':
      return 'border-emerald-300 bg-emerald-50 text-emerald-800'
    case 'idle':
      return 'border-border bg-muted text-muted-foreground'
    case 'failed':
      return 'border-red-300 bg-red-50 text-red-800'
    case 'closed':
      return 'border-border bg-muted text-muted-foreground'
    default:
      return 'border-amber-300 bg-amber-50 text-amber-800'
  }
}

function mailboxStatusTone(status: string): string {
  switch (status) {
    case 'pending':
      return 'border-amber-300 bg-amber-50 text-amber-800'
    case 'delivered':
      return 'border-emerald-300 bg-emerald-50 text-emerald-800'
    case 'dropped':
      return 'border-red-300 bg-red-50 text-red-800'
    default:
      return 'border-border bg-muted text-muted-foreground'
  }
}

/**
 * Actors and recent mailbox messages. Stable testids: `panel-actors`,
 * `actor-list`, `actor-item`, `mailbox-list`, `mailbox-item`,
 * `actors-error`, `actors-retry`.
 */
export function ActorPanel({ actors, mailbox, isLoading, error, onRetry }: ActorPanelProps) {
  return (
    <section aria-label="Actors and mailbox" data-testid="panel-actors" className="flex min-h-0 min-w-0 flex-col gap-3">
      <header className="flex shrink-0 items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">Actors</h2>
        <span className="text-xs text-muted-foreground" data-testid="actors-count">
          {actors.length} actor{actors.length === 1 ? '' : 's'} · {mailbox.length} message
          {mailbox.length === 1 ? '' : 's'}
        </span>
      </header>

      {error !== null && (
        <div
          role="status"
          data-testid="actors-error"
          className="wrap-anywhere rounded-lg border border-red-300 bg-red-50 p-3 text-xs text-red-800"
        >
          <p className="font-medium">The actor panel could not be loaded.</p>
          <p className="mt-1">{describeSessionFailure(error)}</p>
          <button
            type="button"
            onClick={onRetry}
            data-testid="actors-retry"
            className="mt-2 min-h-8 rounded-md border border-red-300 bg-white px-2 py-1 text-xs font-medium text-red-800 hover:bg-red-100"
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
          {actors.map((actor) => (
            <li
              key={actor.id}
              data-testid="actor-item"
              data-actor-id={actor.id}
              className="rounded-lg border bg-card p-3"
            >
              <div className="flex min-w-0 items-center gap-2">
                <span className="rounded-full border border-border bg-muted px-2 py-0.5 text-xs font-medium capitalize">
                  {actor.role}
                </span>
                <span className="truncate text-sm font-medium" title={actor.label}>
                  {actor.label || actor.id}
                </span>
                <span
                  className={cn(
                    'ml-auto shrink-0 rounded-full border px-2 py-0.5 text-xs font-medium',
                    ACTOR_STATES.has(actor.state) ? actorStateTone(actor.state) : actorStateTone('unknown'),
                  )}
                >
                  {actor.state}
                </span>
              </div>
              <p
                className="mt-1 truncate text-xs text-muted-foreground"
                title={`${actor.backend} ${actor.model}`.trim()}
              >
                {[actor.backend, actor.model].filter((value) => value !== '').join(' · ') || '—'}
              </p>
              {actor.worktree_path !== '' && (
                <p className="mt-1 truncate font-mono text-xs text-muted-foreground" title={actor.worktree_path}>
                  {actor.worktree_path}
                </p>
              )}
              {actor.changed_files.length > 0 && (
                <p className="mt-1 truncate text-xs text-muted-foreground" title={actor.changed_files.join(', ')}>
                  Changed: {actor.changed_files.join(', ')}
                </p>
              )}
              {actor.last_summary !== '' && (
                <p className="mt-1 wrap-anywhere text-xs text-muted-foreground" data-testid="actor-summary">
                  {actor.last_summary}
                </p>
              )}
              <p className="mt-1 text-xs text-muted-foreground">
                {actor.last_action !== '' ? `${actor.last_action} · ` : ''}
                updated {formatTimestamp(actor.updated_at)}
                {actor.base_sha !== '' ? ` · base ${actor.base_sha.slice(0, 8)}` : ''}
              </p>
            </li>
          ))}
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
                    <span className="shrink-0 rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px font-medium text-amber-800">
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
