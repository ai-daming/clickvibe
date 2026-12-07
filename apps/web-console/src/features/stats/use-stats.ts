import { skipToken, useQuery } from '@tanstack/react-query'
import { fetchStats, type StatsRange, type StatsSnapshot, statsQueryKey } from '@/api/stats'
import { asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'

/**
 * Query function for one rolling stats window. A 401 that survives to the
 * result (and is not a late callback from an aborted or superseded session)
 * expires the session; other failures surface as bounded query errors.
 * Retry/delay policy is intentionally not overridden here: the app-wide
 * defaults already give this idempotent GET bounded transient retries.
 */
export function createStatsQueryFn(range: StatsRange, sessionId: number, fetchImpl?: typeof fetch | undefined) {
  return async ({ signal }: { signal: AbortSignal }): Promise<StatsSnapshot> => {
    try {
      return await fetchStats(range, fetchImpl, signal)
    } catch (cause: unknown) {
      const session = useSessionStore.getState()
      const failure = asApiFailure(cause)
      if (
        !signal.aborted &&
        failure.kind === 'unauthorized' &&
        session.phase === 'ready' &&
        session.sessionId === sessionId
      ) {
        session.expire(describeSessionFailure(failure))
      }
      throw cause
    }
  }
}

export function useStats(range: StatsRange) {
  const ready = useSessionStore((state) => state.phase === 'ready')
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    // One cache entry per window: switching tabs keeps each snapshot warm
    // under its own key instead of clobbering the other window's data.
    queryKey: statsQueryKey(range),
    // Tokenless observers must never reach the network (the session gate
    // keeps this page mounted only while signed in; this is defense in depth).
    queryFn: ready ? createStatsQueryFn(range, sessionId) : skipToken,
  })
}
