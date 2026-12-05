import { CircleDashed } from 'lucide-react'
import type { StreamStatus } from '@/lib/sse'
import { cn } from '@/lib/utils'

const LABELS: Record<StreamStatus['state'], string> = {
  connecting: 'Connecting',
  live: 'Live',
  reconnecting: 'Reconnecting',
  disconnected: 'Disconnected',
  unauthorized: 'Signed out',
}

const STYLES: Record<StreamStatus['state'], string> = {
  connecting:
    'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300',
  live: 'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300',
  reconnecting:
    'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300',
  disconnected: 'border-red-300 bg-red-50 text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300',
  unauthorized: 'border-border bg-muted text-muted-foreground',
}

export function StreamStatusPill({ status }: { status: StreamStatus }) {
  const reason = 'reason' in status ? status.reason : undefined
  const label = status.state === 'reconnecting' ? `${LABELS.reconnecting} (${status.attempt})` : LABELS[status.state]

  return (
    <span
      role="status"
      aria-live="polite"
      title={reason}
      data-testid="stream-status"
      data-state={status.state}
      className={cn(
        'inline-flex min-w-0 items-center gap-1.5 rounded-full border px-2 py-0.5 text-xs font-medium',
        STYLES[status.state],
      )}
    >
      {status.state === 'reconnecting' ? (
        <CircleDashed aria-hidden className="size-3 shrink-0 animate-spin" />
      ) : (
        <span
          aria-hidden
          className={cn(
            'size-1.5 shrink-0 rounded-full',
            status.state === 'live' && 'bg-emerald-500',
            status.state === 'connecting' && 'animate-pulse bg-amber-500',
            status.state === 'disconnected' && 'bg-red-500',
            status.state === 'unauthorized' && 'bg-muted-foreground',
          )}
        />
      )}
      <span className="truncate">{label}</span>
    </span>
  )
}
