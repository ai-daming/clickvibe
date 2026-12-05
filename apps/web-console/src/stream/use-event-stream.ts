import { useEffect, useRef, useState } from 'react'
import { NODE_INFO_KEY } from '@/api/node'
import { queryClient } from '@/api/query-client'
import { connectEventStream, type StreamStatus } from '@/lib/sse'
import { useSessionStore } from '@/session/store'

export function useEventStream() {
  const sessionId = useSessionStore((state) => state.sessionId)
  const token = useSessionStore((state) => state.token)
  const cursor = useRef({ sessionId, value: '' })
  const [status, setStatus] = useState<StreamStatus>({ state: 'connecting' })
  const [attempt, setAttempt] = useState(0)

  useEffect(() => {
    if (token === null) return
    if (cursor.current.sessionId !== sessionId) cursor.current = { sessionId, value: '' }
    const resume = cursor.current
    const current = () => useSessionStore.getState().sessionId === sessionId
    if (!current()) return

    const stream = connectEventStream({
      token: () => token,
      lastEventId: () => resume.value,
      setLastEventId: (id) => {
        resume.value = id
      },
      onEvent: () => {},
      onResync: () => {
        if (current()) void queryClient.invalidateQueries({ queryKey: NODE_INFO_KEY, exact: true })
      },
      onStatus: (next) => {
        if (current()) setStatus(next)
      },
      onUnauthorized: (reason) => {
        if (current()) useSessionStore.getState().expire(reason)
      },
    })
    const unsubscribe = useSessionStore.subscribe(() => {
      if (!current()) stream.close()
    })
    return () => {
      unsubscribe()
      stream.close()
    }
  }, [sessionId, token, attempt])

  return { status, reconnect: () => setAttempt((previous) => previous + 1) }
}
