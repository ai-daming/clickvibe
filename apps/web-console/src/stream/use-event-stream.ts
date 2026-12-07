import { useEffect, useRef, useState } from 'react'
import { beginTasksResync, ingestStreamEvent } from '@/features/cockpit/event-cache'
import { connectEventStream, type SSEMessage, type StreamStatus } from '@/lib/sse'
import { useSessionStore } from '@/session/store'

type Subscription = {
  sessionId: number
  listener: (message: SSEMessage) => void
  onResync?: (() => void) | undefined
}

const subscriptions = new Set<Subscription>()

export function subscribeToEvents(listener: (message: SSEMessage) => void, onResync?: () => void): () => void {
  const { sessionId } = useSessionStore.getState()
  const subscription = { sessionId, listener, onResync }
  subscriptions.add(subscription)
  const unsubscribeSession = useSessionStore.subscribe((state) => {
    if (state.sessionId !== sessionId) unsubscribe()
  })
  function unsubscribe() {
    subscriptions.delete(subscription)
    unsubscribeSession()
  }
  return unsubscribe
}

export function dispatchStreamEvent(sessionId: number, message?: SSEMessage) {
  for (const subscription of [...subscriptions]) {
    const state = useSessionStore.getState()
    if (state.phase !== 'ready' || state.sessionId !== sessionId) return
    if (subscription.sessionId !== sessionId || !subscriptions.has(subscription)) continue
    try {
      if (message) subscription.listener(message)
      else subscription.onResync?.()
    } catch {
      // Subscriber failures must not interrupt cursor advancement or other listeners.
    }
  }
}

export function connectSessionEventStream(
  sessionId: number,
  resume: { value: string },
  setStatus: (status: StreamStatus) => void,
) {
  let active = true
  const current = () => {
    const state = useSessionStore.getState()
    return active && state.phase === 'ready' && state.sessionId === sessionId
  }
  if (!current()) return

  const stream = connectEventStream({
    lastEventId: () => resume.value,
    setLastEventId: (id) => {
      if (current()) resume.value = id
    },
    onEvent: (message) => {
      if (!current()) return
      ingestStreamEvent(message)
      dispatchStreamEvent(sessionId, message)
    },
    onResync: (resync) => {
      if (!current()) return
      // The task snapshot recovers on its own timeline: reset the
      // event-cache epoch, cancel the stale-era tasks GET and invalidate
      // the active query (equal resync cursors coalesce while a recovery
      // runs). Node info keeps its session-owned recovery below (M1).
      beginTasksResync(resync.streamCursor)
      // One session-scoped recovery per resync, owned by the session
      // store: it starts the one exact refetch invalidation and clears on
      // the real successful cache update. Repeated frames coalesce while a
      // recovery runs, so the in-flight retry schedule is never reset,
      // cancelled or postponed.
      useSessionStore.getState().beginResync(sessionId)
      dispatchStreamEvent(sessionId)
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
    active = false
    unsubscribe()
    stream.close()
  }
}

export function useEventStream() {
  const sessionId = useSessionStore((state) => state.sessionId)
  const ready = useSessionStore((state) => state.phase === 'ready')
  const cursor = useRef({ sessionId, value: '' })
  const [status, setStatus] = useState<StreamStatus>({ state: 'connecting' })
  const [attempt, setAttempt] = useState(0)

  useEffect(() => {
    if (!ready) return
    if (cursor.current.sessionId !== sessionId) cursor.current = { sessionId, value: '' }
    const resume = cursor.current
    return connectSessionEventStream(sessionId, resume, setStatus)
  }, [sessionId, ready, attempt])

  return { status, reconnect: () => setAttempt((previous) => previous + 1) }
}
