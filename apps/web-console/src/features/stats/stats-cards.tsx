import { Coins, GitMerge } from 'lucide-react'
import type { ComponentType, ReactNode } from 'react'
import type { StatsMetrics } from '@/api/stats'
import { cn } from '@/lib/utils'
import { formatAverage, formatCount, formatDuration, formatPercent, formatRatio, sumTokenTotals } from './format'

type CardIcon = ComponentType<{ className?: string; 'aria-hidden'?: boolean | 'true' | 'false' }>

function MetricCard({
  headingId,
  icon: Icon,
  title,
  testId,
  children,
  footer,
}: {
  headingId: string
  icon: CardIcon
  title: string
  testId: string
  children: ReactNode
  footer?: ReactNode
}) {
  return (
    <section
      aria-labelledby={headingId}
      data-testid={testId}
      className="min-w-0 rounded-xl border bg-card p-4 shadow-sm"
    >
      <h2 id={headingId} className="flex items-center gap-1.5 text-sm font-semibold">
        <Icon aria-hidden className="size-4 shrink-0 text-primary" />
        {title}
      </h2>
      <dl className="mt-3 space-y-2">{children}</dl>
      {footer}
    </section>
  )
}

/**
 * One labeled metric. `unavailable` marks a metric the window cannot answer
 * (null ratio, zero denominator) — it renders as "—" instead of a misleading
 * bare number; a measured zero still renders as a real value (0, 0%, 0.0×).
 */
function MetricRow({
  label,
  value,
  testId,
  unavailable = false,
  hint,
}: {
  label: string
  value: string
  testId: string
  unavailable?: boolean
  hint?: string | undefined
}) {
  return (
    <div className="flex min-w-0 items-baseline justify-between gap-3">
      <dt className="min-w-0 wrap-anywhere text-xs text-muted-foreground">{label}</dt>
      <dd
        className={cn(
          'min-w-0 wrap-anywhere text-right text-sm font-medium tabular-nums',
          unavailable && 'text-muted-foreground',
        )}
        data-testid={testId}
        data-unavailable={unavailable ? 'true' : undefined}
        title={hint}
      >
        {unavailable ? '—' : value}
        {unavailable && <span className="sr-only"> (unavailable)</span>}
      </dd>
    </div>
  )
}

/** Delivery metrics. `throughput === 0` zeroes the two rate denominators. */
export function DeliveryCard({ stats }: { stats: StatsMetrics }) {
  const hasDeliveries = stats.throughput > 0
  const noDeliveriesHint = hasDeliveries ? undefined : 'No merged tasks in this window'
  return (
    <MetricCard headingId="stats-delivery-heading" icon={GitMerge} title="Delivery" testId="stats-delivery-card">
      <MetricRow label="Merged tasks" value={formatCount(stats.throughput)} testId="stats-throughput" />
      <MetricRow
        label="No-intervention rate"
        value={formatPercent(stats.no_intervention_rate)}
        testId="stats-no-intervention"
        unavailable={!hasDeliveries}
        hint={noDeliveriesHint}
      />
      <MetricRow
        label="Avg review rounds"
        value={formatAverage(stats.average_review_rounds)}
        testId="stats-review-rounds"
        unavailable={!hasDeliveries}
        hint={noDeliveriesHint}
      />
      <MetricRow
        label="Human wait vs agent"
        value={stats.human_wait_to_agent_ratio === null ? '' : formatRatio(stats.human_wait_to_agent_ratio)}
        testId="stats-ratio"
        unavailable={stats.human_wait_to_agent_ratio === null}
        hint={stats.human_wait_to_agent_ratio === null ? 'No agent runs in this window' : undefined}
      />
      <MetricRow label="Human wait time" value={formatDuration(stats.human_wait_ms)} testId="stats-human-wait" />
      <MetricRow label="Agent time" value={formatDuration(stats.agent_duration_ms)} testId="stats-agent-time" />
    </MetricCard>
  )
}

/**
 * Token totals summed across the window's usage rows plus the measured
 * worker share. An empty usage array is stated explicitly, while rows that
 * recorded zero tokens still render plain zeros.
 */
export function TokenCard({ stats }: { stats: StatsMetrics }) {
  const totals = sumTokenTotals(stats.usage)
  const share = stats.worker_token_share
  const noRuns = stats.usage.length === 0
  return (
    <MetricCard
      headingId="stats-token-heading"
      icon={Coins}
      title="Tokens"
      testId="stats-token-card"
      footer={
        // A p is not valid dl content, so the empty note renders outside it.
        noRuns ? (
          <p className="wrap-anywhere pt-1 text-xs text-muted-foreground" data-testid="stats-usage-empty">
            No recorded agent runs in this window.
          </p>
        ) : undefined
      }
    >
      <MetricRow label="Input" value={formatCount(totals.input)} testId="stats-tokens-in" />
      <MetricRow label="Output" value={formatCount(totals.output)} testId="stats-tokens-out" />
      <MetricRow label="Overall" value={formatCount(totals.overall)} testId="stats-tokens-total" />
      <MetricRow
        label="Worker share"
        value={share === null ? '' : formatPercent(share)}
        testId="stats-worker-share"
        unavailable={share === null}
        hint={
          share === null
            ? noRuns
              ? 'No recorded agent runs in this window'
              : 'No token usage on the recorded runs'
            : undefined
        }
      />
    </MetricCard>
  )
}
