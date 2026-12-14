import { useInfiniteQuery } from '@tanstack/react-query'
import { Pause, Play, RotateCw, SkipBack, SkipForward } from 'lucide-react'
import { useEffect, useState } from 'react'
import type { ApiFailure } from '@/lib/api-error'
import { asApiFailure, toSingleLine } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import {
  type BoardActivityCallbacks,
  type BoardActivityScope,
  type BoardDataSource,
  type BoardEvent,
  type BoardEventDirection,
  type BoardEventKind,
  formatEventTime,
  formatTotal,
  scopeFor,
  scopeKeyFor,
} from './board-activity-data'
import {
  REPLAY_SPEEDS,
  type ReplaySpeed,
  type ReplayState,
  replayFailureText,
  useReplayEngine,
} from './board-activity-replay'
import {
  ActivityFilterBar,
  DIRECTION_FILTERS,
  EventTimeline,
  KIND_FILTERS,
  pairCounts,
} from './board-activity-timeline'

/**
 * Scoped board activity: global timeline, personal own/incoming footprint,
 * or the two-sided pair record — plus replay over the same scope.
 *
 * Scope is derived from the opaque ids the page passes: `peer` set → pair,
 `agent` only → personal, otherwise global. All reads go through the
 * injected `dataSource` adapter (no direct imports of another module's
 * fetcher), and every navigation goes through `callbacks`.
 */
export interface BoardActivityProps {
  repo?: string | undefined
  agent?: string | undefined
  peer?: string | undefined
  dataSource: BoardDataSource
  callbacks: BoardActivityCallbacks
  /**
   * Replay cutoff bridge for the network prefix comparison: `undefined`
   * while browsing (live), `null` before the first event (zero events and
   * zero counts), otherwise the current event_key.
   */
  onCutoffChange?: ((cutoff: string | null | undefined) => void) | undefined
}

export const BOARD_EVENT_PAGE_LIMIT = 30

type ActivityMode = 'timeline' | 'replay'

export function BoardActivity({ repo, agent, peer, dataSource, callbacks, onCutoffChange }: BoardActivityProps) {
  const scope = scopeFor(agent, peer)
  const [mode, setMode] = useState<ActivityMode>('timeline')
  const [kind, setKind] = useState<BoardEventKind | 'all'>('all')
  const [direction, setDirection] = useState<BoardEventDirection | 'all'>('all')
  const scopeKey = scopeKeyFor(scope, { repo, kind, direction })

  const browse = useInfiniteQuery({
    queryKey: ['board-events', scopeKey, 'browse'],
    enabled: mode === 'timeline',
    queryFn: ({ signal, pageParam }) =>
      dataSource.fetchEvents(
        {
          ...eventQuery(scope, { repo, kind, direction }),
          sort: 'desc',
          cursor: pageParam,
          limit: BOARD_EVENT_PAGE_LIMIT,
        },
        signal,
      ),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next_cursor,
  })

  const engineOptions = {
    scopeKey,
    scope,
    repo,
    kind: kind === 'all' ? undefined : kind,
    direction: direction === 'all' ? undefined : direction,
    limit: BOARD_EVENT_PAGE_LIMIT,
    fetchEvents: dataSource.fetchEvents,
  }
  const replay = useReplayEngine(engineOptions)

  useEffect(() => {
    onCutoffChange?.(mode === 'replay' ? replay.cutoff : undefined)
  }, [mode, replay.cutoff, onCutoffChange])

  return (
    <section className="space-y-3" data-testid="board-activity" data-scope={scope.view}>
      <header className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">
          {scope.view === 'global'
            ? 'Global timeline'
            : scope.view === 'personal'
              ? 'Personal footprint'
              : 'Pair record'}
        </h2>
        <ModeTabs mode={mode} onChange={setMode} />
      </header>

      <ActivityFilterBar
        kinds={KIND_FILTERS}
        kind={kind}
        onKind={setKind}
        directions={scope.view === 'personal' ? DIRECTION_FILTERS : undefined}
        direction={scope.view === 'personal' ? direction : undefined}
        onDirection={scope.view === 'personal' ? setDirection : undefined}
      />

      {mode === 'timeline' ? (
        <BrowseTimeline
          scope={scope}
          kind={kind}
          browse={browse}
          callbacks={callbacks}
          total={browse.data?.pages.at(-1)?.total}
        />
      ) : (
        <ReplayPanel scope={scope} kind={kind} replay={replay} callbacks={callbacks} />
      )}
    </section>
  )
}

function eventQuery(
  scope: BoardActivityScope,
  options: {
    repo?: string | undefined
    kind: BoardEventKind | 'all'
    direction: BoardEventDirection | 'all'
  },
) {
  return {
    repo: options.repo,
    agent: scope.view === 'global' ? undefined : scope.agent,
    peer: scope.view === 'pair' ? scope.peer : undefined,
    kind: options.kind === 'all' ? undefined : options.kind,
    direction: scope.view === 'personal' && options.direction !== 'all' ? options.direction : undefined,
  }
}

function ModeTabs({ mode, onChange }: { mode: ActivityMode; onChange: (mode: ActivityMode) => void }) {
  const tabs: { value: ActivityMode; label: string }[] = [
    { value: 'timeline', label: 'Timeline' },
    { value: 'replay', label: 'Replay' },
  ]
  return (
    <div role="tablist" aria-label="Activity mode" className="flex items-center gap-1" data-testid="board-mode-tabs">
      {tabs.map((tab) => (
        <button
          key={tab.value}
          type="button"
          role="tab"
          aria-selected={mode === tab.value}
          data-testid={`board-mode-${tab.value}`}
          onClick={() => onChange(tab.value)}
          className={cn(
            'rounded px-2 py-1 text-xs',
            mode === tab.value ? 'bg-primary text-primary-foreground' : 'bg-muted hover:bg-muted/70',
          )}
        >
          {tab.label}
        </button>
      ))}
    </div>
  )
}

function singleLineFailure(failure: ApiFailure, phase: string): string {
  const detail =
    failure.kind === 'network'
      ? failure.cause
      : (failure.message ?? (failure.kind === 'server' ? failure.code : 'unexpected response'))
  return toSingleLine(`${phase} failed: ${detail}`)
}

function FailureNotice({ text, retryLabel, onRetry }: { text: string; retryLabel: string; onRetry: () => void }) {
  return (
    <div
      role="alert"
      data-testid="board-activity-error"
      className="flex flex-wrap items-center gap-2 rounded border border-destructive/40 bg-destructive/5 p-3 text-sm"
    >
      <span className="min-w-0 break-all">{text}</span>
      <button
        type="button"
        className="inline-flex items-center gap-1 rounded border px-2 py-1 text-xs hover:bg-muted"
        onClick={onRetry}
      >
        <RotateCw aria-hidden className="size-3" />
        {retryLabel}
      </button>
    </div>
  )
}

function BrowseTimeline({
  scope,
  kind,
  browse,
  callbacks,
  total,
}: {
  scope: BoardActivityScope
  kind: BoardEventKind | 'all'
  browse: {
    data: { pages: { items: BoardEvent[]; total: number }[] } | undefined
    isPending: boolean
    error: unknown
    hasNextPage: boolean
    isFetchingNextPage: boolean
    fetchNextPage: () => void
    refetch: () => void
  }
  callbacks: BoardActivityCallbacks
  total: number | undefined
}) {
  if (browse.isPending) {
    return (
      <p role="status" className="py-6 text-center text-sm text-muted-foreground" data-testid="board-browse-loading">
        Loading timeline…
      </p>
    )
  }
  if (browse.error !== null && browse.error !== undefined && browse.data === undefined) {
    return (
      <FailureNotice
        text={singleLineFailure(asApiFailure(browse.error), 'Timeline load')}
        retryLabel="Retry"
        onRetry={() => void browse.refetch()}
      />
    )
  }
  const items = browse.data?.pages.flatMap((page) => page.items) ?? []
  return (
    <div className="space-y-2">
      <p className="text-xs text-muted-foreground" data-testid="board-browse-total">
        {items.length} loaded · {formatTotal(total)} total
      </p>
      <EventTimeline
        events={items}
        scope={scope}
        order="desc"
        callbacks={callbacks}
        emptyText={
          kind === 'all'
            ? scope.view === 'pair'
              ? 'No direct contact between these two agents yet.'
              : 'No board events in this scope yet.'
            : `No ${kind} events in this scope yet.`
        }
      />
      {browse.hasNextPage && (
        <button
          type="button"
          className="rounded border px-3 py-1.5 text-xs hover:bg-muted"
          data-testid="board-browse-more"
          disabled={browse.isFetchingNextPage}
          onClick={() => void browse.fetchNextPage()}
        >
          {browse.isFetchingNextPage ? 'Loading…' : 'Load older events'}
        </button>
      )}
    </div>
  )
}

/** Play/pause, step, drag-seek and speed for the replay engine. */
export function ReplayControls({
  state,
  position,
  sliderMax,
  currentTime,
  onTogglePlay,
  onPrev,
  onNext,
  onSeek,
  onSpeed,
}: {
  state: ReplayState
  position: number
  sliderMax: number
  currentTime: string | undefined
  onTogglePlay: () => void
  onPrev: () => void
  onNext: () => void
  onSeek: (index: number) => void
  onSpeed: (speed: ReplaySpeed) => void
}) {
  return (
    <div className="space-y-2 rounded border p-3" data-testid="board-replay-controls">
      <div className="flex flex-wrap items-center gap-2">
        <button
          type="button"
          aria-label="Previous event"
          data-testid="board-replay-prev"
          onClick={onPrev}
          disabled={position === 0}
          className="rounded border px-2 py-1 hover:bg-muted disabled:opacity-50"
        >
          <SkipBack aria-hidden className="size-4" />
        </button>
        <button
          type="button"
          aria-label={state.playing ? 'Pause replay' : 'Play replay'}
          data-testid="board-replay-toggle"
          onClick={onTogglePlay}
          className="rounded border px-2 py-1 hover:bg-muted"
        >
          {state.playing ? <Pause aria-hidden className="size-4" /> : <Play aria-hidden className="size-4" />}
        </button>
        <button
          type="button"
          aria-label="Next event"
          data-testid="board-replay-next"
          onClick={onNext}
          className="rounded border px-2 py-1 hover:bg-muted"
        >
          <SkipForward aria-hidden className="size-4" />
        </button>
        <span className="text-xs text-muted-foreground" data-testid="board-replay-position">
          {position} / {formatTotal(sliderMax)}
        </span>
        <span className="text-xs text-muted-foreground" data-testid="board-replay-time">
          {currentTime === undefined ? '–' : formatEventTime(currentTime)}
        </span>
        <span role="group" aria-label="Replay speed" className="flex items-center gap-1">
          {REPLAY_SPEEDS.map((speed) => (
            <button
              key={speed}
              type="button"
              aria-pressed={state.speed === speed}
              data-testid={`board-replay-speed-${speed}`}
              onClick={() => onSpeed(speed)}
              className={cn(
                'rounded px-1.5 py-0.5 text-xs',
                state.speed === speed ? 'bg-primary text-primary-foreground' : 'bg-muted hover:bg-muted/70',
              )}
            >
              {speed}×
            </button>
          ))}
        </span>
      </div>
      <input
        type="range"
        min={0}
        max={Math.max(sliderMax, 0)}
        step={1}
        value={Math.min(position, Math.max(sliderMax, 0))}
        aria-label="Replay position"
        data-testid="board-replay-seek"
        onChange={(change) => onSeek(Number(change.target.value) - 1)}
        className="w-full"
      />
      {state.loading && (
        <p role="status" className="text-xs text-muted-foreground" data-testid="board-replay-loading">
          {state.seekTarget !== undefined ? 'Seeking…' : 'Loading events…'}
        </p>
      )}
    </div>
  )
}

function ReplayPanel({
  scope,
  kind,
  replay,
  callbacks,
}: {
  scope: BoardActivityScope
  kind: BoardEventKind | 'all'
  replay: ReturnType<typeof useReplayEngine>
  callbacks: BoardActivityCallbacks
}) {
  const { state, engine, visible, position, sliderMax } = replay
  const current = state.index >= 0 ? state.events[state.index] : undefined
  return (
    <div className="space-y-2">
      {state.failure !== undefined && (
        <FailureNotice text={replayFailureText(state.failure)} retryLabel="Retry page" onRetry={() => engine.retry()} />
      )}
      <ReplayControls
        state={state}
        position={position}
        sliderMax={sliderMax}
        currentTime={current?.at}
        onTogglePlay={() => engine.togglePlay()}
        onPrev={() => engine.prev()}
        onNext={() => engine.next()}
        onSeek={(index) => engine.seek(index)}
        onSpeed={(speed) => engine.setSpeed(speed)}
      />
      {state.events.length === 0 && !state.loading ? (
        <p className="py-4 text-center text-sm text-muted-foreground" data-testid="board-replay-empty">
          {state.total === 0 || (state.exhausted && state.events.length === 0)
            ? kind === 'all'
              ? 'No events in this scope yet.'
              : `No ${kind} events in this scope yet.`
            : `No events loaded${state.failure !== undefined ? ' — retry to continue' : ''}.`}
        </p>
      ) : (
        <PairCountsNote scope={scope} visible={visible} />
      )}
      <EventTimeline
        events={visible}
        scope={scope}
        order="asc"
        highlightEventKey={current?.event_key}
        callbacks={callbacks}
      />
    </div>
  )
}

/** Pair scope tally strictly over the played prefix — no unrelated edges. */
function PairCountsNote({ scope, visible }: { scope: BoardActivityScope; visible: BoardEvent[] }) {
  if (scope.view !== 'pair') return null
  const counts = pairCounts(visible, scope)
  return (
    <p className="text-xs text-muted-foreground" data-testid="board-pair-counts">
      Played so far — reads {counts.forwardReads} → / {counts.reverseReads} ← · quotes {counts.forwardQuotes} → /{' '}
      {counts.reverseQuotes} ←
    </p>
  )
}
