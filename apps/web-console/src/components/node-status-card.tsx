import { Activity, TriangleAlert } from 'lucide-react'
import { type NodeInfo } from '@/api/node'
import { useNodeInfo } from '@/api/use-node-info'
import { ResyncRecoveryBadge } from '@/components/resync-recovery-badge'
import { asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { formatDaemonVersion } from '@/lib/format-daemon-version'
import { cn } from '@/lib/utils'
import { type ResyncRecovery, useSessionStore } from '@/session/store'

/**
 * Compact node snapshot used by the Tasks placeholder. This is also where
 * mobile users see node status (the desktop top bar hides below 640px).
 * Query failures render the bounded, actionable diagnostic — no blank cards.
 *
 * During a session resync recovery the cached snapshot stays visible with
 * the explicit stale/recovering marker and the safe failure cause, even
 * while the event stream is Live; a terminal recovery shows stale guidance
 * instead of a false "recovering" state.
 */
export function NodeStatusCard() {
  const recovery = useSessionStore((state) => state.resync)
  const { data, error, isPending } = useNodeInfo()

  if (isPending) {
    return (
      <div
        data-testid="node-card"
        className="mb-4 animate-pulse rounded-xl border bg-card p-4 text-sm text-muted-foreground shadow-sm"
      >
        Loading node status…
      </div>
    )
  }
  if (error !== null && (data === undefined || recovery === null)) {
    const message = describeSessionFailure(asApiFailure(error))
    return (
      <div
        data-testid="node-card"
        role="alert"
        className="mb-4 rounded-xl border border-red-300 bg-red-50 p-4 text-sm text-red-900 shadow-sm dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
      >
        <div className="flex items-start gap-2">
          <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
          <p className="min-w-0 break-words" data-testid="node-card-error">
            {message}
          </p>
        </div>
      </div>
    )
  }
  if (!data) return null
  // While recovering, the safe cause lives on the session recovery state
  // (seeded by the resync, updated with each transient failure); after a
  // terminal recovery it equals the query error's bounded diagnostic.
  const cause = recovery !== null ? recovery.cause : null
  return <SnapshotCard data={data} recovery={recovery} cause={cause} />
}

function SnapshotCard({
  data,
  recovery,
  cause,
}: {
  data: NodeInfo
  recovery: ResyncRecovery | null
  cause: string | null
}) {
  const slotPercent = data.slots.capacity > 0 ? Math.round((data.slots.used / data.slots.capacity) * 100) : 0
  return (
    <div data-testid="node-card" className="mb-4 rounded-xl border bg-card p-4 shadow-sm">
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
        <span className="flex min-w-0 items-center gap-1.5 text-sm font-semibold">
          <span
            aria-hidden
            className={cn('size-2 shrink-0 rounded-full', data.healthy ? 'bg-emerald-500' : 'bg-red-500')}
          />
          <span className="truncate" data-testid="node-id">
            {data.node_id}
          </span>
        </span>
        <span className="min-w-0 truncate text-xs text-muted-foreground" data-testid="node-version">
          {formatDaemonVersion(data.version)}
        </span>
        {data.draining && (
          <span className="rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px text-xs font-medium text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300">
            draining
          </span>
        )}
        <ResyncRecoveryBadge />
      </div>
      {recovery !== null && cause !== null && (
        <p
          className="mt-2 min-w-0 wrap-anywhere text-xs text-muted-foreground"
          role="status"
          aria-live="polite"
          data-testid="recovery-cause"
        >
          {cause}
        </p>
      )}
      <div className="mt-3 flex items-center gap-2 text-xs text-muted-foreground" data-testid="node-slots">
        <Activity aria-hidden className="size-3.5 shrink-0" />
        <span className="tabular-nums" data-testid="node-slots-usage">
          {data.slots.used}/{data.slots.capacity} task slots
        </span>
        <span
          role="meter"
          aria-label="Task slots in use"
          aria-valuenow={data.slots.used}
          aria-valuemin={0}
          aria-valuemax={data.slots.capacity}
          className="ml-auto h-1.5 w-24 shrink-0 overflow-hidden rounded-full bg-muted"
        >
          <span className="block h-full rounded-full bg-primary" style={{ width: `${slotPercent}%` }} />
        </span>
      </div>
      <div className="mt-3 flex min-w-0 flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <span className="truncate">runners active: {data.active_runners}</span>
        <span className="truncate">repos: {data.repos.length}</span>
        <span className="truncate">backends: {Object.keys(data.backends).length}</span>
      </div>
    </div>
  )
}
