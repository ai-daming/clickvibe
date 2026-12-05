import { CircleDashed } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'

/**
 * Explicit post-resync recovery marker, shared by the desktop sidebar, the
 * desktop top bar and the Tasks node card. Amber "Recovering" while the
 * session's recovery refetch is still running (the cached snapshot stays
 * visible even when the stream is Live); red "Stale" once recovery ended
 * without a fresh snapshot, so failing surfaces never claim to recover.
 * Renders nothing in a healthy session.
 */
export function ResyncRecoveryBadge() {
  const recovery = useSessionStore((state) => state.resync)
  if (recovery === null) return null
  const failed = recovery.status === 'failed'
  return (
    <span
      role="status"
      aria-live="polite"
      title={recovery.cause}
      data-testid="recovery-badge"
      data-state={recovery.status}
      className={cn(
        'inline-flex min-w-0 max-w-full items-center gap-1 rounded-full border px-1.5 py-px text-xs font-medium',
        failed
          ? 'border-red-300 bg-red-50 text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300'
          : 'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300',
      )}
    >
      {!failed && <CircleDashed aria-hidden className="size-3 shrink-0 animate-spin" />}
      <span className="truncate">{failed ? 'Stale' : 'Recovering'}</span>
    </span>
  )
}
