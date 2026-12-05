import { BarChart3, RotateCw, TriangleAlert } from 'lucide-react'
import { type KeyboardEvent, type MouseEvent, useRef, useState } from 'react'
import { STATS_RANGES, type StatsMetrics, type StatsRange } from '@/api/stats'
import { Button } from '@/components/ui/button'
import { type ApiFailure, asApiFailure, describeSessionFailure, isRetryable } from '@/lib/api-error'
import { cn } from '@/lib/utils'
import { formatWindowFrom } from './format'
import { DeliveryCard, TokenCard } from './stats-cards'
import { useStats } from './use-stats'

/**
 * Rolling-window stats page (`/stats`). Switches between the daemon's two
 * supported windows, keeps one cached snapshot per window, and renders
 * delivery and token metric cards with safe failure / empty / loading
 * states. Metrics that the window cannot answer render as explicitly
 * unavailable instead of misleading zeros.
 */
export function StatsPage() {
  const [range, setRange] = useState<StatsRange>('7d')
  const { data, error, isPending, isFetching, refetch } = useStats(range)

  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6" data-testid="stats-page">
      <div className="mb-4 flex items-center gap-2">
        <BarChart3 aria-hidden className="size-5 text-primary" />
        <h1 className="text-lg font-semibold">Stats</h1>
      </div>

      <RangeTabs range={range} onChange={setRange} />

      <div id="stats-panel" role="tabpanel" aria-labelledby={`stats-tab-${range}`} className="mt-4">
        {isPending ? (
          <LoadingPanel />
        ) : error !== null && data === undefined ? (
          <FailurePanel error={error} onRetry={() => void refetch()} />
        ) : data === undefined ? null : (
          <StatsPanel
            range={range}
            stats={data.stats}
            refreshing={isFetching}
            error={error}
            onRetry={() => void refetch()}
          />
        )}
      </div>
    </div>
  )
}

/** Accessible two-window tablist with roving tabindex and arrow-key support. */
function RangeTabs({ range, onChange }: { range: StatsRange; onChange: (range: StatsRange) => void }) {
  const tabRefs = useRef(new Map<StatsRange, HTMLButtonElement | null>())

  const select = (next: StatsRange) => {
    onChange(next)
    tabRefs.current.get(next)?.focus()
  }

  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    const activeIndex = STATS_RANGES.indexOf(range)
    let nextIndex: number
    if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') {
      nextIndex = activeIndex <= 0 ? STATS_RANGES.length - 1 : activeIndex - 1
    } else if (event.key === 'ArrowRight' || event.key === 'ArrowDown') {
      nextIndex = (activeIndex + 1) % STATS_RANGES.length
    } else if (event.key === 'Home') {
      nextIndex = 0
    } else if (event.key === 'End') {
      nextIndex = STATS_RANGES.length - 1
    } else {
      return
    }
    event.preventDefault()
    const next = STATS_RANGES[nextIndex]
    if (next !== undefined) select(next)
  }

  const onTabClick = (event: MouseEvent<HTMLButtonElement>, value: StatsRange) => {
    event.preventDefault()
    select(value)
  }

  return (
    <div
      role="tablist"
      aria-label="Stats window"
      data-testid="stats-range-tabs"
      className="inline-flex max-w-full gap-1 rounded-lg border bg-card p-1"
      onKeyDown={onKeyDown}
    >
      {STATS_RANGES.map((value) => {
        const active = value === range
        return (
          <button
            key={value}
            ref={(node) => {
              tabRefs.current.set(value, node)
            }}
            type="button"
            role="tab"
            id={`stats-tab-${value}`}
            aria-selected={active}
            aria-controls="stats-panel"
            aria-label={value === '7d' ? 'Last 7 days' : 'Last 30 days'}
            tabIndex={active ? 0 : -1}
            onClick={(event) => onTabClick(event, value)}
            data-testid={`stats-range-${value}`}
            className={cn(
              'min-h-10 min-w-16 rounded-md px-3 text-sm font-medium transition-colors',
              active
                ? 'bg-primary text-primary-foreground'
                : 'text-muted-foreground hover:bg-accent hover:text-accent-foreground',
            )}
          >
            {value}
          </button>
        )
      })}
    </div>
  )
}

function LoadingPanel() {
  return (
    <div
      role="status"
      data-testid="stats-loading"
      className="motion-safe:animate-pulse rounded-xl border bg-card p-4 text-sm text-muted-foreground shadow-sm"
    >
      Loading stats…
    </div>
  )
}

/**
 * Bounded, redacted failure diagnostic with a manual retry for the failure
 * kinds where retrying is actually applicable (transient network / 5xx).
 */
function FailurePanel({ error, onRetry }: { error: Error; onRetry: () => void }) {
  const failure = asApiFailure(error)
  return (
    <div
      role="alert"
      data-testid="stats-error"
      className="rounded-xl border border-red-300 bg-red-50 p-4 text-sm text-red-900 shadow-sm dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
    >
      <div className="flex items-start gap-2">
        <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        <p className="min-w-0 wrap-anywhere" data-testid="stats-error-message">
          {describeSessionFailure(failure)}
        </p>
      </div>
      {isRetryable(failure) && (
        <Button variant="outline" size="sm" className="mt-3 min-h-10" onClick={onRetry} data-testid="stats-retry">
          <RotateCw aria-hidden className="size-4" />
          Retry
        </Button>
      )}
    </div>
  )
}

/** Range-specific empty-window copy (tested directly for the 30d variant). */
export function emptyWindowText(range: StatsRange): string {
  return range === '7d'
    ? 'No merged tasks or agent runs in the last 7 days.'
    : 'No merged tasks or agent runs in the last 30 days.'
}

/**
 * Stale banner for a failed refresh over a still-visible snapshot. It names
 * the safe, bounded cause (the same diagnostic as the fetch-error panel)
 * and disables the manual retry while a refresh is already in flight.
 */
export function StaleBanner({
  failure,
  refreshing,
  onRetry,
}: {
  failure: ApiFailure
  refreshing: boolean
  onRetry: () => void
}) {
  return (
    <div
      role="status"
      data-testid="stats-stale"
      className="mb-4 rounded-xl border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 shadow-sm dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
    >
      <div className="flex items-start gap-2">
        <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
        <p className="min-w-0 flex-1 wrap-anywhere" data-testid="stats-stale-message">
          Showing the last successful stats after the refresh failed. {describeSessionFailure(failure)}
        </p>
      </div>
      {isRetryable(failure) && (
        <Button
          variant="outline"
          size="sm"
          className="mt-2 min-h-10"
          onClick={onRetry}
          disabled={refreshing}
          data-testid="stats-stale-retry"
        >
          <RotateCw aria-hidden className="size-4" />
          Retry refresh
        </Button>
      )}
    </div>
  )
}

function StatsPanel({
  range,
  stats,
  refreshing,
  error,
  onRetry,
}: {
  range: StatsRange
  stats: StatsMetrics
  refreshing: boolean
  error: Error | null
  onRetry: () => void
}) {
  const failure = error !== null ? asApiFailure(error) : null
  // A wait-only window (resolved attention alone) still counts as content:
  // the daemon can report human_wait_ms while throughput and usage are zero.
  const windowEmpty = stats.throughput === 0 && stats.usage.length === 0 && stats.human_wait_ms === 0
  const windowFrom = formatWindowFrom(stats.from)
  return (
    <>
      {failure !== null && <StaleBanner failure={failure} refreshing={refreshing} onRetry={onRetry} />}
      {refreshing && failure === null && (
        <p role="status" data-testid="stats-refreshing" className="mb-2 text-xs text-muted-foreground">
          Refreshing…
        </p>
      )}
      <p className="mb-3 text-xs text-muted-foreground" data-testid="stats-window-from">
        {range} window{windowFrom ? ` since ${windowFrom}` : ''}
      </p>
      {windowEmpty ? (
        <div
          role="status"
          data-testid="stats-empty"
          className="rounded-xl border bg-card p-4 text-sm text-muted-foreground shadow-sm"
        >
          {emptyWindowText(range)}
        </div>
      ) : (
        <div className="grid gap-4 sm:grid-cols-2">
          <DeliveryCard stats={stats} />
          <TokenCard stats={stats} />
        </div>
      )}
    </>
  )
}
