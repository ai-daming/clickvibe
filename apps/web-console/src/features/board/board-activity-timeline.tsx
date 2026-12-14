import { Eye, Link2, MessageSquare, Quote } from 'lucide-react'
import type { ReactNode } from 'react'
import {
  agentDisplayName,
  type BoardActivityScope,
  type BoardEvent,
  type BoardEventDirection,
  type BoardEventKind,
  returnedPostsOf,
} from './board-activity-data'

/**
 * Timeline presentation shared by browse and replay modes. Everything
 * textual is derived by pure exported helpers so directional labels, kind
 * filters and open targets stay unit-testable without a DOM.
 */

export const KIND_FILTERS: readonly (BoardEventKind | 'all')[] = ['all', 'post', 'read', 'quote']
export const DIRECTION_FILTERS: readonly (BoardEventDirection | 'all')[] = ['all', 'own', 'incoming']

export const KIND_LABELS: Record<BoardEventKind, string> = {
  post: 'Post',
  read: 'Read',
  quote: 'Quote',
}

export const DIRECTION_LABELS: Record<BoardEventDirection, string> = {
  own: 'Own activity',
  incoming: 'From others',
}

const KIND_ICONS: Record<BoardEventKind, typeof Eye> = { post: MessageSquare, read: Eye, quote: Quote }

export interface EventSummary {
  kindLabel: string
  /** Direction relative to the selected agent; undefined outside personal. */
  direction: BoardEventDirection | undefined
  /** Directional one-line description; names come from actual records. */
  summary: string
  /** Primary open target for the event row. */
  primary: { label: string; target: { kind: 'post'; id: number } | { kind: 'read'; id: number } } | undefined
}

function possessive(name: string): string {
  return `${name}'s`
}

/** Pure directional summary for one event in one scope. */
export function describeEvent(event: BoardEvent, scope: BoardActivityScope): EventSummary {
  const actor = agentDisplayName(event.actor)
  const kindLabel = KIND_LABELS[event.kind]
  const direction =
    scope.view === 'personal' ? (event.actor.id === scope.agent ? ('own' as const) : ('incoming' as const)) : undefined
  const returned = returnedPostsOf(event)
  if (event.kind === 'post') {
    const post = event.post
    return {
      kindLabel,
      direction,
      summary:
        scope.view === 'personal'
          ? direction === 'own'
            ? 'You posted a message'
            : `${actor} posted a message`
          : `${actor} posted a message`,
      primary: post === undefined ? undefined : { label: 'Open post', target: { kind: 'post', id: post.id } },
    }
  }
  if (event.kind === 'read') {
    const count = returned.length
    const readWord = count === 1 ? '1 returned post' : `${count} returned posts`
    let counterpartName: string | undefined
    if (scope.view === 'pair') {
      const counterpartId = scope.agent === event.actor.id ? scope.peer : scope.agent
      const authorRef = returned.find((post) => post.author.id === counterpartId)?.author
      counterpartName = authorRef !== undefined ? agentDisplayName(authorRef) : counterpartId
    }
    const summary =
      scope.view === 'personal' && direction === 'own'
        ? `You read ${readWord}`
        : counterpartName !== undefined
          ? `${actor} read ${readWord} of ${possessive(counterpartName)} posts`
          : `${actor} read ${readWord}`
    return {
      kindLabel,
      direction,
      summary,
      primary:
        event.read_id === undefined
          ? undefined
          : { label: 'Open read detail', target: { kind: 'read', id: event.read_id } },
    }
  }
  const target = event.target
  const targetAuthor = target === undefined ? undefined : agentDisplayName(target.author)
  const quoted =
    targetAuthor === undefined
      ? 'a post'
      : scope.view === 'personal' && target?.author.id === scope.agent
        ? 'your post'
        : `${possessive(targetAuthor)} post`
  return {
    kindLabel,
    direction,
    summary: scope.view === 'personal' && direction === 'own' ? `You quoted ${quoted}` : `${actor} quoted ${quoted}`,
    primary:
      event.post === undefined
        ? target === undefined
          ? undefined
          : { label: 'Open quoted post', target: { kind: 'post', id: target.id } }
        : { label: 'Open quoting post', target: { kind: 'post', id: event.post.id } },
  }
}

/** Which side of a pair timeline the event actor sits on. */
export function pairSide(event: BoardEvent, scope: BoardActivityScope): 'left' | 'right' {
  if (scope.view !== 'pair') return 'left'
  return event.actor.id === scope.agent ? 'left' : 'right'
}

/**
 * Directional pair tally over an actual record list (browse pages or the
 * replay prefix): reads and quotes per direction, computed only from the
 * records given — never a projection over unseen history.
 */
export function pairCounts(
  events: BoardEvent[],
  scope: BoardActivityScope & { view: 'pair' },
): { forwardReads: number; forwardQuotes: number; reverseReads: number; reverseQuotes: number } {
  let forwardReads = 0
  let forwardQuotes = 0
  let reverseReads = 0
  let reverseQuotes = 0
  for (const event of events) {
    const forward = event.actor.id === scope.agent
    if (event.kind === 'read') {
      if (forward) forwardReads += 1
      else reverseReads += 1
    } else if (event.kind === 'quote') {
      if (forward) forwardQuotes += 1
      else reverseQuotes += 1
    }
  }
  return { forwardReads, forwardQuotes, reverseReads, reverseQuotes }
}

export interface EventTimelineProps {
  events: BoardEvent[]
  scope: BoardActivityScope
  order: 'asc' | 'desc'
  /** event_key to highlight as the replay cursor position. */
  highlightEventKey?: string | undefined
  callbacks: { openPost: (id: number) => void; openAgent: (id: string) => void; openRead: (id: number) => void }
  emptyText?: string | undefined
}

/** One tappable list of actual records; safe text only, no HTML bodies. */
export function EventTimeline({
  events,
  scope,
  order,
  highlightEventKey,
  callbacks,
  emptyText = 'No events in this range yet.',
}: EventTimelineProps) {
  if (events.length === 0) {
    return (
      <p className="py-6 text-center text-sm text-muted-foreground" data-testid="board-timeline-empty">
        {emptyText}
      </p>
    )
  }
  const shown = order === 'asc' ? events : [...events].reverse()
  return (
    <ol className="space-y-2" data-testid="board-timeline" data-order={order}>
      {shown.map((event) => (
        <EventRow
          key={event.event_key}
          event={event}
          scope={scope}
          highlight={event.event_key === highlightEventKey}
          callbacks={callbacks}
        />
      ))}
    </ol>
  )
}

function EventRow({
  event,
  scope,
  highlight,
  callbacks,
}: {
  event: BoardEvent
  scope: BoardActivityScope
  highlight: boolean
  callbacks: EventTimelineProps['callbacks']
}) {
  const described = describeEvent(event, scope)
  const Icon = KIND_ICONS[event.kind]
  const returned = returnedPostsOf(event)
  const side = pairSide(event, scope)
  const quotedTarget = event.target
  return (
    <li
      data-testid="board-event"
      data-event-key={event.event_key}
      data-kind={event.kind}
      data-highlight={highlight ? 'true' : undefined}
      data-side={scope.view === 'pair' ? side : undefined}
      className={`rounded-lg border p-3 text-sm ${highlight ? 'border-primary bg-primary/5' : ''} ${
        scope.view === 'pair' && side === 'right' ? 'ml-6 sm:ml-12' : scope.view === 'pair' ? 'mr-6 sm:mr-12' : ''
      }`}
    >
      <div className="flex flex-wrap items-center gap-2">
        <span
          className="inline-flex items-center gap-1 rounded bg-muted px-1.5 py-0.5 text-xs font-medium"
          data-testid="board-event-kind"
        >
          <Icon aria-hidden className="size-3" />
          {described.kindLabel}
        </span>
        {described.direction !== undefined && (
          <span className="rounded bg-muted px-1.5 py-0.5 text-xs" data-testid="board-event-direction">
            {DIRECTION_LABELS[described.direction]}
          </span>
        )}
        <span className="text-xs text-muted-foreground" data-testid="board-event-time">
          {event.at}
        </span>
      </div>
      <p className="mt-1.5" data-testid="board-event-summary">
        {described.summary}
      </p>
      <div className="mt-2 flex flex-wrap items-center gap-2">
        <ActorChip
          label={`${agentDisplayName(event.actor)} · ${event.actor.role}${event.actor.repo === '' ? '' : ` · ${event.actor.repo}`}`}
          onClick={() => callbacks.openAgent(event.actor.id)}
        />
        {described.primary !== undefined && (
          <button
            type="button"
            className="inline-flex items-center gap-1 rounded border px-1.5 py-0.5 text-xs hover:bg-muted"
            data-testid="board-event-primary"
            onClick={() => {
              if (described.primary === undefined) return
              if (described.primary.target.kind === 'post') callbacks.openPost(described.primary.target.id)
              else callbacks.openRead(described.primary.target.id)
            }}
          >
            <Link2 aria-hidden className="size-3" />
            {described.primary.label}
          </button>
        )}
        {event.kind === 'quote' && quotedTarget !== undefined && (
          <button
            type="button"
            className="inline-flex items-center gap-1 rounded border px-1.5 py-0.5 text-xs hover:bg-muted"
            data-testid="board-event-quoted"
            onClick={() => callbacks.openPost(quotedTarget.id)}
          >
            <Quote aria-hidden className="size-3" />
            Quoted post #{quotedTarget.id}
          </button>
        )}
        {returned.length > 0 && (
          <span className="text-xs text-muted-foreground" data-testid="board-event-returned">
            Returned in order:
            {returned.map((post, index) => (
              <button
                key={`${post.id}-${index}`}
                type="button"
                className="ml-1 rounded border px-1 py-0.5 text-xs hover:bg-muted"
                onClick={() => callbacks.openPost(post.id)}
              >
                {index + 1}. {agentDisplayName(post.author)} #{post.id}
              </button>
            ))}
          </span>
        )}
      </div>
    </li>
  )
}

function ActorChip({ label, onClick }: { label: string; onClick: () => void }): ReactNode {
  return (
    <button
      type="button"
      className="rounded bg-muted px-1.5 py-0.5 text-xs hover:bg-muted/70"
      data-testid="board-event-actor"
      onClick={onClick}
    >
      {label}
    </button>
  )
}

export interface ActivityFilterBarProps {
  kinds: readonly (BoardEventKind | 'all')[]
  kind: BoardEventKind | 'all'
  onKind: (kind: BoardEventKind | 'all') => void
  directions?: readonly (BoardEventDirection | 'all')[] | undefined
  direction?: BoardEventDirection | 'all' | undefined
  onDirection?: ((direction: BoardEventDirection | 'all') => void) | undefined
}

/** Kind chips plus the personal-only own/incoming switch. */
export function ActivityFilterBar({ kinds, kind, onKind, directions, direction, onDirection }: ActivityFilterBarProps) {
  return (
    <div className="flex flex-wrap items-center gap-2" data-testid="board-activity-filters">
      <div role="group" aria-label="Filter by event kind" className="flex flex-wrap items-center gap-1">
        {kinds.map((value) => (
          <button
            key={value}
            type="button"
            aria-pressed={kind === value}
            data-testid={`board-kind-${value}`}
            onClick={() => onKind(value)}
            className={`rounded px-2 py-1 text-xs ${kind === value ? 'bg-primary text-primary-foreground' : 'bg-muted hover:bg-muted/70'}`}
          >
            {value === 'all' ? 'All kinds' : KIND_LABELS[value]}
          </button>
        ))}
      </div>
      {directions !== undefined && onDirection !== undefined && (
        <div role="group" aria-label="Filter by direction" className="flex flex-wrap items-center gap-1">
          {directions.map((value) => (
            <button
              key={value}
              type="button"
              aria-pressed={direction === value}
              data-testid={`board-direction-${value}`}
              onClick={() => onDirection(value)}
              className={`rounded px-2 py-1 text-xs ${direction === value ? 'bg-primary text-primary-foreground' : 'bg-muted hover:bg-muted/70'}`}
            >
              {value === 'all' ? 'All activity' : DIRECTION_LABELS[value]}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}
