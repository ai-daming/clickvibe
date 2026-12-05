import { afterEach, expect, it, vi } from 'vitest'
import { useSessionStore } from '@/session/store'
import { dispatchStreamEvent, subscribeToEvents } from './use-event-stream'

const original = useSessionStore.getState()
afterEach(() => useSessionStore.setState(original, true))

it('dispatches through the shared event and resync callbacks and removes unsubscribed listeners', () => {
  useSessionStore.setState({ sessionId: 7 })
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
  useSessionStore.setState({ sessionId: 7 })
  const old = vi.fn()
  const oldResync = vi.fn()
  const offOld = subscribeToEvents(old, oldResync)
  useSessionStore.setState({ sessionId: 8 })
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
