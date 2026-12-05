import { skipToken, useQuery } from '@tanstack/react-query'
import { asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { fetchNodeInfo, NODE_INFO_KEY } from './node'

export function useNodeInfo() {
  const token = useSessionStore((state) => state.token)
  const sessionId = useSessionStore((state) => state.sessionId)
  return useQuery({
    queryKey: NODE_INFO_KEY,
    queryFn:
      token === null
        ? skipToken
        : async ({ signal }) => {
            try {
              return await fetchNodeInfo(token, undefined, signal)
            } catch (cause) {
              const session = useSessionStore.getState()
              const failure = asApiFailure(cause, token)
              if (!signal.aborted && failure.kind === 'unauthorized' && session.sessionId === sessionId) {
                session.expire(describeSessionFailure(failure))
              }
              throw cause
            }
          },
  })
}
