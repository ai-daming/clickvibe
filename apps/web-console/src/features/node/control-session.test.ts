import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY } from '@/api/node'
import { useSessionStore } from '@/session/store'
import { controlFailure, refreshNodeInfo } from './control-session'

const original = useSessionStore.getState()
const session = { sessionId: 4, token: 'fixture-token' }

describe('session-scoped control settlement', () => {
  afterEach(() => useSessionStore.setState(original, true))

  it('does not expire a replacement session if a delayed write returns 401', () => {
    const expire = vi.fn()
    useSessionStore.setState({ phase: 'ready', token: session.token, sessionId: 5, expire })
    controlFailure({ kind: 'unauthorized', message: 'token rejected' }, session)
    expect(expire).not.toHaveBeenCalled()

    controlFailure({ kind: 'unauthorized', message: 'token rejected' }, { ...session, sessionId: 5 })
    expect(expire).toHaveBeenCalledWith(expect.stringContaining('token rejected'))
  })

  it('leaves the new session cache alone after a previous session settles', async () => {
    useSessionStore.setState({ phase: 'ready', token: session.token, sessionId: 5 })
    const cache = new QueryClient()
    cache.setQueryData(NODE_INFO_KEY, { node_id: 'new-node' })
    const invalidate = vi.spyOn(cache, 'invalidateQueries')
    await refreshNodeInfo(cache, session)
    expect(invalidate).not.toHaveBeenCalled()
    expect(cache.getQueryData(NODE_INFO_KEY)).toEqual({ node_id: 'new-node' })
    cache.clear()
  })

  it('lets an active recovery read finish without cancellation, then reads post-write state', async () => {
    useSessionStore.setState({ phase: 'ready', ...session })
    const cache = new QueryClient()
    let settle: (value: string) => void = () => {}
    let pendingSignal: AbortSignal | undefined
    const queryFn = vi
      .fn()
      .mockImplementationOnce(({ signal }: { signal: AbortSignal }) => {
        pendingSignal = signal
        return new Promise<string>((resolve) => {
          settle = resolve
        })
      })
      .mockResolvedValueOnce('post-write')
    const observer = new QueryObserver(cache, { queryKey: NODE_INFO_KEY, queryFn, retry: false })
    const unsubscribe = observer.subscribe(() => {})
    try {
      const refreshing = refreshNodeInfo(cache, session)
      expect(pendingSignal?.aborted).toBe(false)
      expect(queryFn).toHaveBeenCalledTimes(1)
      settle('from-recovery')
      await refreshing
      expect(queryFn).toHaveBeenCalledTimes(2)
      expect(cache.getQueryData(NODE_INFO_KEY)).toBe('post-write')
    } finally {
      unsubscribe()
      cache.clear()
    }
  })
})
