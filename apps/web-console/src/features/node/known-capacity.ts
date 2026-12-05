import { skipToken, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect } from 'react'
import type { NodeInfo } from '@/api/node'
import { type ControlSession, isCurrentSession } from './control-session'

export function knownCapacityKey(sessionId: number) {
  return ['node', 'configured-capacity', sessionId] as const
}

export function useKnownCapacity(session: ControlSession, node: NodeInfo | undefined) {
  const cache = useQueryClient()
  const observed = node && !node.draining && node.slots.capacity > 0 ? node.slots.capacity : undefined
  const { sessionId, token } = session
  useEffect(() => {
    if (observed !== undefined && isCurrentSession({ sessionId, token })) {
      cache.setQueryData(knownCapacityKey(sessionId), observed)
    }
  }, [cache, observed, sessionId, token])

  const { data } = useQuery<number>({
    queryKey: knownCapacityKey(sessionId),
    queryFn: skipToken,
    gcTime: Infinity,
    staleTime: Infinity,
  })
  return data ?? observed
}
