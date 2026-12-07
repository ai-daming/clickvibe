import { afterEach, expect, it, vi } from 'vitest'
import { queryClient } from '@/api/query-client'
import { useSessionStore } from '@/session/store'
import { connectSessionEventStream, dispatchStreamEvent, subscribeToEvents } from './use-event-stream'

const original = useSessionStore.getState()
afterEach(() => {
  useSessionStore.setState(original, true)
  queryClient.clear()
  vi.unstubAllGlobals()
})

it('dispatches through the shared event and resync callbacks and removes unsubscribed listeners', () => {
  useSessionStore.setState({ phase: 'ready', sessionId: 7 })
  const first = vi.fn(() => {
    throw new Error('subscriber failure')
  })
  const second = vi.fn()
  const resync = vi.fn()
  const offFirst = subscribeToEvents(first)
  const offSecond = subscribeToEvents(second, resync)
  const frame = { id: '41', event: 'run.progress', data: '{"task_id":"task","run_id":6}' }
  dispatchStreamEvent(7, frame)
  dispatchStreamEvent(7)
  expect(first).toHaveBeenCalledWith(frame)
  expect(second).toHaveBeenCalledWith(frame)
  expect(resync).toHaveBeenCalledTimes(1)
  offSecond()
  dispatchStreamEvent(7, frame)
  dispatchStreamEvent(7)
  expect(second).toHaveBeenCalledTimes(1)
  expect(resync).toHaveBeenCalledTimes(1)
  offFirst()
})

it('blocks stale transport callbacks and drops subscriptions when the session changes', () => {
  useSessionStore.setState({ phase: 'ready', sessionId: 7 })
  const old = vi.fn()
  const oldResync = vi.fn()
  const offOld = subscribeToEvents(old, oldResync)
  useSessionStore.setState({ phase: 'ready', sessionId: 8 })
  const current = vi.fn()
  const offCurrent = subscribeToEvents(current)
  const frame = { id: '42', event: 'run.finished', data: '{"task_id":"task","run_id":6}' }
  dispatchStreamEvent(7, frame)
  dispatchStreamEvent(7)
  dispatchStreamEvent(8, frame)
  expect(old).not.toHaveBeenCalled()
  expect(oldResync).not.toHaveBeenCalled()
  expect(current).toHaveBeenCalledExactlyOnceWith(frame)
  offOld()
  offCurrent()
})

it('expires the active session on SSE 401 and clears cached queries', async () => {
  useSessionStore.setState({ phase: 'ready', sessionId: 7 })
  queryClient.setQueryData(['protected'], 'old result')
  const fetchImpl = vi.fn(async () => new Response(null, { status: 401 }))
  vi.stubGlobal('fetch', fetchImpl)
  const close = connectSessionEventStream(7, { value: '00042' }, vi.fn())
  try {
    await vi.waitFor(() => expect(useSessionStore.getState().phase).toBe('anonymous'))
    expect(useSessionStore.getState().notice?.message).toContain('Sign in again')
    expect(queryClient.getQueryData(['protected'])).toBeUndefined()
    expect(fetchImpl).toHaveBeenCalledExactlyOnceWith(
      '/api/v1/events/stream',
      expect.objectContaining({
        credentials: 'same-origin',
        headers: expect.objectContaining({ 'Last-Event-ID': '00042' }),
      }),
    )
  } finally {
    close?.()
  }
})

it('ignores a late SSE 401 from a previous session', async () => {
  useSessionStore.setState({ phase: 'ready', sessionId: 7 })
  let resolve!: (response: Response) => void
  const promise = new Promise<Response>((done) => {
    resolve = done
  })
  const fetchImpl = vi.fn(() => promise)
  vi.stubGlobal('fetch', fetchImpl)
  const onStatus = vi.fn()
  const close = connectSessionEventStream(7, { value: '' }, onStatus)
  try {
    expect(fetchImpl).toHaveBeenCalledTimes(1)
    useSessionStore.setState({ phase: 'ready', sessionId: 8, notice: null })
    queryClient.setQueryData(['protected'], 'new result')
    resolve(new Response(null, { status: 401 }))
    await new Promise<void>((done) => setTimeout(done, 0))
    expect(useSessionStore.getState()).toMatchObject({ phase: 'ready', sessionId: 8, notice: null })
    expect(queryClient.getQueryData(['protected'])).toBe('new result')
  } finally {
    close?.()
  }
})
