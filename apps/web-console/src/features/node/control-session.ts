import { type QueryClient, useIsMutating, useMutation, useQueryClient } from '@tanstack/react-query'
import { NODE_INFO_KEY } from '@/api/node'
import { asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'

export interface ControlSession {
  sessionId: number
  token: string | null
}

export function isCurrentSession({ sessionId, token }: ControlSession): boolean {
  const current = useSessionStore.getState()
  return current.phase === 'ready' && token !== null && current.sessionId === sessionId && current.token === token
}

export function controlFailure(cause: unknown, session: ControlSession) {
  const failure = asApiFailure(cause, session.token ?? '')
  if (failure.kind === 'unauthorized' && isCurrentSession(session)) {
    useSessionStore.getState().expire(describeSessionFailure(failure))
  }
  return failure
}

export function useControlMutation<Input, Result>(
  session: ControlSession,
  operation: readonly string[],
  request: (token: string, input: Input) => Promise<Result>,
) {
  const cache = useQueryClient()
  const mutationKey = ['control', session.sessionId, ...operation]
  const filter = { mutationKey, exact: true }
  const busy = useIsMutating(filter) > 0
  const mutation = useMutation({
    mutationKey,
    retry: false,
    networkMode: 'always',
    mutationFn: async (input: Input) => {
      if (session.token === null || !isCurrentSession(session)) throw new Error('Sign in again to continue.')
      try {
        return await request(session.token, input)
      } catch (cause) {
        throw controlFailure(cause, session)
      }
    },
  })
  return {
    busy,
    // Read the cache synchronously. A second click can precede the next render.
    start: (input: Input) =>
      isCurrentSession(session) && cache.isMutating(filter) === 0 ? mutation.mutateAsync(input) : undefined,
  }
}

export async function refreshNodeInfo(cache: QueryClient, session: ControlSession) {
  if (!isCurrentSession(session)) return
  const filter = { queryKey: NODE_INFO_KEY, exact: true }
  const wasFetching = cache.getQueryState(NODE_INFO_KEY)?.fetchStatus === 'fetching'
  // Let an in-flight M1 recovery retain its retry schedule and real success event.
  await cache.invalidateQueries(filter, { cancelRefetch: false })
  if (wasFetching && isCurrentSession(session)) {
    // The existing read could have started before the write committed.
    await cache.invalidateQueries(filter, { cancelRefetch: false })
  }
}
