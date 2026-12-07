import { skipToken, useQuery } from '@tanstack/react-query'
import { asApiFailure, describeSessionFailure, isRetryable } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { fetchNodeInfo, NODE_INFO_KEY, type NodeInfo } from './node'

import { baselineRetryDelay, DEFAULT_QUERY_RETRIES } from './query-client'

export const RESYNC_RECOVERY_EXTRA_BASE_MS = 4000
export const RESYNC_RECOVERY_MAX_DELAY_MS = 10_000

function isRecovering(sessionId: number): boolean {
  const session = useSessionStore.getState()
  return session.sessionId === sessionId && session.resync?.status === 'recovering'
}

/** Extend retries for transient failures during the current session's resync. */
export function nodeInfoRetry(failureCount: number, error: unknown, sessionId: number): boolean {
  const failure = asApiFailure(error)
  const retryable = isRetryable(failure)
  if (!isRecovering(sessionId)) return retryable && failureCount < DEFAULT_QUERY_RETRIES

  const session = useSessionStore.getState()
  if (retryable) session.noteRecoveryFailure(describeSessionFailure(failure), sessionId)
  else if (failure.kind !== 'unauthorized') session.failResync(describeSessionFailure(failure), sessionId)
  return retryable
}

export function nodeInfoRetryDelay(attempt: number, sessionId: number): number {
  if (attempt < DEFAULT_QUERY_RETRIES || !isRecovering(sessionId)) return baselineRetryDelay(attempt)
  return Math.min(RESYNC_RECOVERY_EXTRA_BASE_MS * 2 ** (attempt - DEFAULT_QUERY_RETRIES), RESYNC_RECOVERY_MAX_DELAY_MS)
}

/**
 * Query function for the node snapshot. A 401 that survives to the result
 * (and is not a late callback from an aborted or superseded session)
 * expires the session; other failures surface as bounded query errors.
 */
export function createNodeInfoQueryFn(sessionId: number, fetchImpl?: typeof fetch | undefined) {
  return async ({ signal }: { signal: AbortSignal }): Promise<NodeInfo> => {
    try {
      return await fetchNodeInfo(fetchImpl, signal)
    } catch (cause) {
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

export function useNodeInfo() {
  const ready = useSessionStore((state) => state.phase === 'ready')
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: NODE_INFO_KEY,
    queryFn: ready ? createNodeInfoQueryFn(sessionId) : skipToken,
    // Recovery lifecycle mutations carry the captured sessionId so late
    // retries from a superseded session can never touch the new session's
    // recovery. Completion is owned by the session store's Query cache
    // subscription (real successful update), not by observer effects.
    retry: (failureCount, error) => nodeInfoRetry(failureCount, error, sessionId),
    retryDelay: (attempt) => nodeInfoRetryDelay(attempt, sessionId),
  })
}
