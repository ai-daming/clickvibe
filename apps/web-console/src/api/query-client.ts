import { QueryClient } from '@tanstack/react-query'

import { asApiFailure, isRetryable } from '@/lib/api-error'

export const DEFAULT_QUERY_RETRIES = 2

export function baselineRetryDelay(attempt: number): number {
  return Math.min(1000 * 2 ** attempt, 4000)
}

/**
 * App-wide TanStack Query client.
 *
 * Only idempotent reads are issued here, so bounded retries are allowed for
 * 5xx/network failures; 4xx results (e.g. 401) are final and surface
 * immediately. The cache is cleared whenever the session ends (logout or
 * stream 401) so no snapshot outlives its credential.
 */
export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      retry: (failureCount, error) => isRetryable(asApiFailure(error)) && failureCount < DEFAULT_QUERY_RETRIES,
      retryDelay: baselineRetryDelay,
      refetchOnWindowFocus: false,
      staleTime: 15_000,
    },
  },
})
