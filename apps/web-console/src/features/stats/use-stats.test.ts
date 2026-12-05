import { QueryObserver } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { DEFAULT_QUERY_RETRIES, queryClient } from '@/api/query-client'
import { statsQueryKey } from '@/api/stats'
import { useSessionStore } from '@/session/store'
import { createStatsQueryFn } from './use-stats'

/**
 * The stats helpers read the app-wide session store (the same way the
 * runtime hook does). Tests drive that store directly: a ready session is
 * simulated with explicit state, never by age or timing.
 */
const SESSION_ID = 7

function readySession() {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: SESSION_ID,
    token: 'tok',
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
}

const SERVER_ERROR = { kind: 'server', status: 500, code: 'internal_error', message: 'internal error' }

function unauthorizedFetch(): typeof fetch {
  return async () =>
    new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'missing or invalid bearer token' } }), {
      status: 401,
    })
}

describe('stats query function session guards', () => {
  beforeEach(() => {
    readySession()
    queryClient.clear()
  })

  it('expires only the current session on a 401', async () => {
    const queryFn = createStatsQueryFn('7d', 'tok', SESSION_ID, unauthorizedFetch())
    const controller = new AbortController()
    await expect(queryFn({ signal: controller.signal })).rejects.toMatchObject({ kind: 'unauthorized' })
    const session = useSessionStore.getState()
    expect(session.phase).toBe('anonymous')
    expect(session.notice?.kind).toBe('expired')
    expect(session.notice?.message).toContain('Sign in again')
    expect(session.token).toBeNull()
    expect(session.resync).toBeNull()
    // Expiry clears the whole query cache, so no stats snapshot outlives it.
    expect(queryClient.getQueryData(statsQueryKey('7d'))).toBeUndefined()
    expect(controller.signal.aborted).toBe(false)
  })

  it('ignores a late 401 callback from a superseded session', async () => {
    const stale = createStatsQueryFn('30d', 'tok', SESSION_ID - 1, unauthorizedFetch())
    const controller = new AbortController()
    await expect(stale({ signal: controller.signal })).rejects.toMatchObject({ kind: 'unauthorized' })
    expect(useSessionStore.getState().phase).toBe('ready')
    expect(useSessionStore.getState().token).toBe('tok')
  })

  it('treats a caller abort as deliberate cancellation, not expiry', async () => {
    const controller = new AbortController()
    controller.abort()
    const aborted = createStatsQueryFn('7d', 'tok', SESSION_ID, unauthorizedFetch())
    await expect(aborted({ signal: controller.signal })).rejects.toMatchObject({ name: 'AbortError' })
    const session = useSessionStore.getState()
    expect(session.phase).toBe('ready')
    expect(session.token).toBe('tok')
  })

  it('leaves the session intact on non-401 failures', async () => {
    const failing: typeof fetch = async () => {
      throw SERVER_ERROR
    }
    const queryFn = createStatsQueryFn('7d', 'tok', SESSION_ID, failing)
    // getJson bounds every transport failure as a network failure.
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toMatchObject({ kind: 'network' })
    const session = useSessionStore.getState()
    expect(session.phase).toBe('ready')
    expect(session.notice).toBeNull()
  })
})

describe('stats retry boundaries (shared app-wide policy)', () => {
  beforeEach(() => {
    readySession()
  })

  it('retries a transient 500 only within the shared bounded budget', async () => {
    vi.useFakeTimers()
    const request = vi.fn(async () => {
      throw SERVER_ERROR
    })
    // No explicit retry options: the shared QueryClient defaults must apply.
    const observer = new QueryObserver(queryClient, {
      queryKey: statsQueryKey('7d'),
      queryFn: request,
    })
    const unsubscribe = observer.subscribe(() => {})
    try {
      await vi.advanceTimersByTimeAsync(30_000)
      // Initial attempt + exactly DEFAULT_QUERY_RETRIES retries, then a
      // bounded terminal error for the failure UI.
      expect(request).toHaveBeenCalledTimes(1 + DEFAULT_QUERY_RETRIES)
      expect(observer.getCurrentResult().status).toBe('error')
      expect(useSessionStore.getState().phase).toBe('ready')
    } finally {
      unsubscribe()
      queryClient.clear()
      vi.useRealTimers()
    }
  })

  it('never retries a 401 and expires the session after the single attempt', async () => {
    vi.useFakeTimers()
    const request = vi.fn(unauthorizedFetch())
    const observer = new QueryObserver(queryClient, {
      queryKey: statsQueryKey('7d'),
      queryFn: createStatsQueryFn('7d', 'tok', SESSION_ID, request),
    })
    const unsubscribe = observer.subscribe(() => {})
    try {
      await vi.advanceTimersByTimeAsync(30_000)
      expect(request).toHaveBeenCalledTimes(1)
      // The 401 expiry took over: the session is gone, so no retry ladder
      // could ever run against the dead credential.
      expect(useSessionStore.getState().phase).toBe('anonymous')
    } finally {
      unsubscribe()
      queryClient.clear()
      vi.useRealTimers()
    }
  })
})
