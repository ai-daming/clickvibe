import { QueryObserver } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { useSessionStore } from '@/session/store'
import { NODE_INFO_KEY } from './node'
import { baselineRetryDelay, DEFAULT_QUERY_RETRIES, queryClient } from './query-client'
import {
  createNodeInfoQueryFn,
  nodeInfoRetry,
  nodeInfoRetryDelay,
  RESYNC_RECOVERY_EXTRA_BASE_MS,
  RESYNC_RECOVERY_MAX_DELAY_MS,
} from './use-node-info'

/**
 * The node-info helpers read the app-wide session store (the same way the
 * runtime hook does). Tests drive that store directly: a ready session is
 * simulated with explicit state, never by age or timing.
 */
const SESSION_ID = 7

function readySession() {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: SESSION_ID,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
}

const SERVER_ERROR = { kind: 'server', status: 500, code: 'internal_error', message: 'internal error' }

describe('node info retry rule', () => {
  beforeEach(() => {
    readySession()
  })

  it('keeps the normal initial+2 transient budget outside a recovery', () => {
    expect(DEFAULT_QUERY_RETRIES).toBe(2)
    expect(nodeInfoRetry(0, SERVER_ERROR, SESSION_ID)).toBe(true)
    expect(nodeInfoRetry(1, SERVER_ERROR, SESSION_ID)).toBe(true)
    expect(nodeInfoRetry(2, SERVER_ERROR, SESSION_ID)).toBe(false)
    // 401 and other non-transient failures never retry outside a recovery.
    expect(nodeInfoRetry(0, { kind: 'unauthorized' }, SESSION_ID)).toBe(false)
    expect(nodeInfoRetry(0, { kind: 'server', status: 403, code: 'c', message: 'm' }, SESSION_ID)).toBe(false)
    expect(useSessionStore.getState().resync).toBeNull()
  })

  it('keeps recovering on every transient failure until a success or session end', () => {
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    // No finite exhaustion: a long run of synthetic 500s keeps recovering.
    for (const failureCount of [0, 1, 2, 3, 5, 9, 20]) {
      expect(nodeInfoRetry(failureCount, SERVER_ERROR, SESSION_ID)).toBe(true)
    }
    expect(useSessionStore.getState().resync?.status).toBe('recovering')
    // The live cause carries the safe, bounded HTTP 500 diagnostic.
    const cause = useSessionStore.getState().resync?.cause ?? ''
    expect(cause).toContain('HTTP 500')
    expect(cause).toContain('internal_error')
    expect(cause.length).toBeLessThanOrEqual(280)
    expect(/\r|\n/.test(cause)).toBe(false)
  })

  it('stops a non-transient non-401 failure and marks the recovery stale with its cause', () => {
    readySession()
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    expect(nodeInfoRetry(0, { kind: 'server', status: 403, code: 'forbidden', message: 'denied' }, SESSION_ID)).toBe(
      false,
    )
    const recovery = useSessionStore.getState().resync
    if (recovery?.status !== 'failed') return expect.fail()
    expect(recovery.cause).toContain('HTTP 403')
    expect(recovery.cause).toContain('Check the daemon')
    expect(recovery.cause.length).toBeLessThanOrEqual(280)
    // Once failed, further retry decisions use the normal budget again.
    expect(nodeInfoRetry(0, SERVER_ERROR, SESSION_ID)).toBe(true)
    expect(nodeInfoRetry(DEFAULT_QUERY_RETRIES, SERVER_ERROR, SESSION_ID)).toBe(false)
  })

  it('never retries a 401 during recovery and leaves expiry to the query function', () => {
    readySession()
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    expect(nodeInfoRetry(0, { kind: 'unauthorized' }, SESSION_ID)).toBe(false)
    expect(useSessionStore.getState().resync?.status).toBe('recovering')
  })

  it('ignores recovery mutations captured from a superseded session', () => {
    readySession()
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    expect(useSessionStore.getState().beginResync(999)).toBe(false)
    useSessionStore.getState().noteRecoveryFailure('stale cause', 999)
    useSessionStore.getState().failResync('stale stop', 999)
    const recovery = useSessionStore.getState().resync
    expect(recovery?.status).toBe('recovering')
    expect(recovery?.cause).not.toBe('stale cause')
  })

  it('uses the shared baseline delays, then the capped extra ladder while recovering', () => {
    readySession()
    // Shared baseline policy is the single source for both paths.
    expect(baselineRetryDelay(0)).toBe(1000)
    expect(baselineRetryDelay(1)).toBe(2000)
    expect(baselineRetryDelay(2)).toBe(4000)
    expect(nodeInfoRetryDelay(0, SESSION_ID)).toBe(1000)
    expect(nodeInfoRetryDelay(1, SESSION_ID)).toBe(2000)
    expect(nodeInfoRetryDelay(5, SESSION_ID)).toBe(4000)
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    // First two recovery retries keep the shared baseline; extras start at
    // 4s and grow to the cap without ever exhausting.
    expect(nodeInfoRetryDelay(0, SESSION_ID)).toBe(1000)
    expect(nodeInfoRetryDelay(1, SESSION_ID)).toBe(2000)
    expect(nodeInfoRetryDelay(2, SESSION_ID)).toBe(RESYNC_RECOVERY_EXTRA_BASE_MS)
    expect(nodeInfoRetryDelay(3, SESSION_ID)).toBe(RESYNC_RECOVERY_EXTRA_BASE_MS * 2)
    expect(nodeInfoRetryDelay(9, SESSION_ID)).toBe(RESYNC_RECOVERY_MAX_DELAY_MS)
    expect(nodeInfoRetryDelay(50, SESSION_ID)).toBe(RESYNC_RECOVERY_MAX_DELAY_MS)
  })
})

describe('node info query function session guards', () => {
  beforeEach(() => {
    readySession()
  })

  const unauthorizedFetch: typeof fetch = async () =>
    new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'missing or invalid web session' } }), {
      status: 401,
    })

  it('expires the session on a 401 and clears the recovery state', async () => {
    readySession()
    queryClient.setQueryData(['protected'], 'old result')
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    const queryFn = createNodeInfoQueryFn(SESSION_ID, unauthorizedFetch)
    const controller = new AbortController()
    await expect(queryFn({ signal: controller.signal })).rejects.toMatchObject({ kind: 'unauthorized' })
    const session = useSessionStore.getState()
    expect(queryClient.getQueryData(['protected'])).toBeUndefined()
    expect(session.notice?.kind).toBe('expired')
    expect(session.notice?.message).toContain('Sign in again')
    expect(session.resync).toBeNull()
    expect(session.phase).toBe('anonymous')
    expect(controller.signal.aborted).toBe(false)
  })

  it('ignores a late 401 callback from a superseded session', async () => {
    readySession()
    let resolve!: (response: Response) => void
    const response = new Promise<Response>((done) => {
      resolve = done
    })
    const stale = createNodeInfoQueryFn(SESSION_ID, () => response)
    const pending = stale({ signal: new AbortController().signal })
    useSessionStore.setState({ phase: 'ready', sessionId: SESSION_ID + 1, notice: null })
    queryClient.setQueryData(['protected'], 'new result')
    resolve(await unauthorizedFetch('/api/v1/node/info'))
    await expect(pending).rejects.toMatchObject({ kind: 'unauthorized' })
    expect(useSessionStore.getState()).toMatchObject({ phase: 'ready', sessionId: SESSION_ID + 1, notice: null })
    expect(queryClient.getQueryData(['protected'])).toBe('new result')
  })

  it('treats a caller abort as deliberate cancellation, not expiry', async () => {
    readySession()
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    const controller = new AbortController()
    controller.abort()
    const aborted = createNodeInfoQueryFn(SESSION_ID, unauthorizedFetch)
    await expect(aborted({ signal: controller.signal })).rejects.toMatchObject({ name: 'AbortError' })
    const session = useSessionStore.getState()
    expect(session.phase).toBe('ready')
    expect(session.resync?.status).toBe('recovering')
  })
})

it('coalesces resyncs during the Query retry delay and prevents another GET on logout', async () => {
  vi.useFakeTimers()
  readySession()
  queryClient.setQueryData(NODE_INFO_KEY, { node_id: 'old-node' })
  const request = vi.fn(async () => {
    throw SERVER_ERROR
  })
  const observer = new QueryObserver(queryClient, {
    queryKey: NODE_INFO_KEY,
    queryFn: request,
    retry: (count, error) => nodeInfoRetry(count, error, SESSION_ID),
    retryDelay: (attempt) => nodeInfoRetryDelay(attempt, SESSION_ID),
  })
  const unsubscribe = observer.subscribe(() => {})
  try {
    expect(request).not.toHaveBeenCalled()
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(true)
    await vi.advanceTimersByTimeAsync(500)
    expect(request).toHaveBeenCalledTimes(1)
    expect(useSessionStore.getState().beginResync(SESSION_ID)).toBe(false)
    await vi.advanceTimersByTimeAsync(500)
    expect(request).toHaveBeenCalledTimes(2)

    useSessionStore.getState().expire()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(request).toHaveBeenCalledTimes(2)
    expect(queryClient.getQueryData(NODE_INFO_KEY)).toBeUndefined()
    expect(useSessionStore.getState().resync).toBeNull()
  } finally {
    unsubscribe()
    queryClient.clear()
    vi.useRealTimers()
  }
})
