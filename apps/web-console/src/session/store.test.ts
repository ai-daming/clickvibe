import { QueryClient } from '@tanstack/react-query'
import { beforeEach, describe, expect, it } from 'vitest'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { createSessionStore, type StorageLike, TOKEN_STORAGE_KEY } from './store'

const NODE_INFO: NodeInfo = {
  node_id: 'qa-node',
  version: '1.2.3',
  healthy: true,
  slots: { used: 1, capacity: 3 },
  draining: false,
  drain_mode: '',
  active_runners: 1,
  unattached_runners: 0,
  repos: ['ai-daming/clickvibe'],
  backends: { codex: true },
}

function memoryStorage(): StorageLike & { dump(): string | null } {
  const map = new Map<string, string>()
  return {
    getItem: (key) => map.get(key) ?? null,
    setItem: (key, value) => void map.set(key, value),
    removeItem: (key) => void map.delete(key),
    dump: () => map.get(TOKEN_STORAGE_KEY) ?? null,
  }
}

function okFetch(status = 200, body: unknown = NODE_INFO): typeof fetch {
  return async () => new Response(JSON.stringify(body), { status })
}

describe('session store', () => {
  let storage: ReturnType<typeof memoryStorage>

  beforeEach(() => {
    storage = memoryStorage()
  })

  it('persists the token only after the daemon verified it', async () => {
    let fetchCount = 0
    const fetchImpl: typeof fetch = async (input, init) => {
      fetchCount += 1
      expect(String(input)).toBe('/api/v1/node/info')
      expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer verified-token')
      return new Response(JSON.stringify(NODE_INFO), { status: 200 })
    }
    const store = createSessionStore({ storage, fetchImpl })
    expect(store.getState().phase).toBe('boot')
    expect(storage.dump()).toBeNull()

    const ok = await store.getState().login('verified-token')
    expect(ok).toBe(true)
    expect(fetchCount).toBe(1)
    expect(store.getState().phase).toBe('ready')
    expect(store.getState().token).toBe('verified-token')
    // Persisted exactly once, after verification succeeded.
    expect(storage.dump()).toBe('verified-token')
  })

  it('seeds a verified snapshot and empties the Query cache on logout and expiry', async () => {
    const cache = new QueryClient()
    const store = createSessionStore({ storage, fetchImpl: okFetch(), cache })
    for (const end of ['logout', 'expire'] as const) {
      await store.getState().login('verified-token')
      expect(cache.getQueryData(NODE_INFO_KEY)).toEqual(NODE_INFO)
      store.getState()[end]()
      expect(cache.getQueryData(NODE_INFO_KEY)).toBeUndefined()
      expect(storage.dump()).toBeNull()
    }
  })

  it('keeps actionable and sanitized details from Daemon 401 and 500 responses', async () => {
    const token = 'fixture-credential'
    for (const status of [401, 500]) {
      const response = {
        error: {
          code: 'verifier_fault',
          message: `Read failed\npassword="several words" ${token} ${'x'.repeat(1000)}`,
        },
      }
      const store = createSessionStore({ storage, fetchImpl: okFetch(status, response) })
      expect(await store.getState().login(token)).toBe(false)
      const message = store.getState().notice?.message || ''
      expect(message).toContain(`HTTP ${status} verifier_fault`)
      expect(message).toContain('Read failed')
      expect(message).toMatch(/try again|Retry/)
      expect(message).not.toMatch(/several words|fixture-credential|\n/)
      expect(message.length).toBeLessThanOrEqual(280)
      expect(storage.dump()).toBeNull()
    }
  })

  it('keeps storage clean when the token is rejected (401)', async () => {
    const store = createSessionStore({ storage, fetchImpl: okFetch(401) })
    const ok = await store.getState().login('bad-token')
    expect(ok).toBe(false)
    expect(store.getState().phase).toBe('anonymous')
    expect(storage.dump()).toBeNull()
    const notice = store.getState().notice
    expect(notice?.kind).toBe('error')
    expect(notice?.message).toContain('401')
    expect(notice?.message).toContain('token')
  })

  it('renders an actionable message on network failures', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new TypeError('Failed to fetch')
    }
    const store = createSessionStore({ storage, fetchImpl })
    await store.getState().login('any-token')
    const notice = store.getState().notice
    expect(notice?.kind).toBe('error')
    expect(notice?.message).toContain('Cannot reach the daemon')
    expect(storage.dump()).toBeNull()
  })

  it('re-verifies a stored token on reload (bootstrap)', async () => {
    storage.setItem(TOKEN_STORAGE_KEY, 'stored-token')
    const store = createSessionStore({ storage, fetchImpl: okFetch() })
    await store.getState().bootstrap()
    expect(store.getState().phase).toBe('ready')
    expect(store.getState().token).toBe('stored-token')
  })

  it('clears an expired stored token and asks to sign in again', async () => {
    storage.setItem(TOKEN_STORAGE_KEY, 'stale-token')
    const store = createSessionStore({ storage, fetchImpl: okFetch(401) })
    await store.getState().bootstrap()
    expect(store.getState().phase).toBe('anonymous')
    expect(storage.dump()).toBeNull()
    const notice = store.getState().notice
    expect(notice?.kind).toBe('expired')
    expect(notice?.message).toContain('Sign in again')
  })

  it('keeps the stored token and offers a retry on transport failures', async () => {
    storage.setItem(TOKEN_STORAGE_KEY, 'kept-token')
    let healthy = false
    const fetchImpl: typeof fetch = async () => {
      if (!healthy) throw new TypeError('Failed to fetch')
      return new Response(JSON.stringify(NODE_INFO), { status: 200 })
    }
    const store = createSessionStore({ storage, fetchImpl })
    await store.getState().bootstrap()
    expect(store.getState().phase).toBe('anonymous')
    expect(store.getState().bootError).toContain('Lost contact')
    // The credential survives so one retry restores the session.
    expect(storage.dump()).toBe('kept-token')
    healthy = true
    await store.getState().bootstrap()
    expect(store.getState().phase).toBe('ready')
    expect(store.getState().bootError).toBeNull()
  })

  it('logout clears the credential and session state', async () => {
    const store = createSessionStore({ storage, fetchImpl: okFetch() })
    await store.getState().login('tok')
    expect(storage.dump()).toBe('tok')
    store.getState().logout()
    expect(store.getState().phase).toBe('anonymous')
    expect(store.getState().token).toBeNull()
    expect(store.getState().notice).toBeNull()
    expect(storage.dump()).toBeNull()
  })

  it('expire() shows an explicit sign-in-again notice', async () => {
    const store = createSessionStore({ storage, fetchImpl: okFetch() })
    await store.getState().login('tok')
    store.getState().expire()
    expect(store.getState().phase).toBe('anonymous')
    expect(storage.dump()).toBeNull()
    expect(store.getState().notice?.kind).toBe('expired')
  })

  it('a logout during an in-flight login wins the race', async () => {
    let releaseFetch: ((response: Response) => void) | undefined
    let oldSignal: AbortSignal | null | undefined
    const fetchImpl: typeof fetch = (_, init) => {
      if (new Headers(init?.headers).get('Authorization') === 'Bearer new-token') {
        return Promise.resolve(new Response(JSON.stringify({ ...NODE_INFO, node_id: 'new-node' })))
      }
      oldSignal = init?.signal
      return new Promise<Response>((resolve) => {
        releaseFetch = resolve
      })
    }
    const cache = new QueryClient()
    const store = createSessionStore({ storage, fetchImpl, cache })
    const oldLogin = store.getState().login('slow-token')
    store.getState().logout()
    expect(oldSignal?.aborted).toBe(true)
    expect(await store.getState().login('new-token')).toBe(true)
    releaseFetch?.(new Response(JSON.stringify(NODE_INFO)))
    expect(await oldLogin).toBe(false)
    expect(store.getState().token).toBe('new-token')
    expect(storage.dump()).toBe('new-token')
    expect(cache.getQueryData(NODE_INFO_KEY)).toMatchObject({ node_id: 'new-node' })
  })

  it('a stream 401 expiry during an in-flight login wins the race', async () => {
    let releaseFetch: ((response: Response) => void) | undefined
    const fetchImpl: typeof fetch = () =>
      new Promise<Response>((resolve) => {
        releaseFetch = resolve
      })
    const store = createSessionStore({ storage, fetchImpl })
    const loginPromise = store.getState().login('slow-token')
    store.getState().expire('Your session has expired (HTTP 401 unauthorized). Sign in again to continue.')
    releaseFetch?.(new Response(JSON.stringify(NODE_INFO), { status: 200 }))
    const ok = await loginPromise
    expect(ok).toBe(false)
    expect(store.getState().phase).toBe('anonymous')
    expect(store.getState().notice?.kind).toBe('expired')
    expect(storage.dump()).toBeNull()
  })

  it('rejects empty tokens without touching the daemon', async () => {
    let fetchCount = 0
    const fetchImpl: typeof fetch = async () => {
      fetchCount += 1
      return new Response(JSON.stringify(NODE_INFO), { status: 200 })
    }
    const store = createSessionStore({ storage, fetchImpl })
    const ok = await store.getState().login('   ')
    expect(ok).toBe(false)
    expect(fetchCount).toBe(0)
    expect(store.getState().notice?.message).toContain('Enter the daemon control token')
  })

  it('begins a session-scoped recovery and coalesces repeated resync frames', async () => {
    const store = createSessionStore({ storage, fetchImpl: okFetch() })
    // Anonymous or superseded sessions never recover: late resync frames are
    // dropped by the captured-sessionId guard.
    expect(store.getState().beginResync(999)).toBe(false)
    await store.getState().login('tok')
    const sessionId = store.getState().sessionId
    expect(store.getState().beginResync(sessionId)).toBe(true)
    const recovery = store.getState().resync
    expect(recovery).toMatchObject({ status: 'recovering' })
    expect(recovery?.cause.length).toBeLessThanOrEqual(280)
    // A repeated resync frame while the recovery runs coalesces: the state
    // object is untouched, so no in-flight retry schedule is reset, cancelled
    // or postponed.
    expect(store.getState().beginResync(sessionId)).toBe(false)
    expect(store.getState().resync).toBe(recovery)
  })

  it('records transient recovery failures and marks a non-transient stop stale', async () => {
    const cache = new QueryClient()
    const store = createSessionStore({ storage, fetchImpl: okFetch(), cache })
    await store.getState().login('tok')
    const sessionId = store.getState().sessionId
    store.getState().beginResync(sessionId)
    const transient =
      'Lost contact with the daemon (HTTP 500 internal_error) internal error. Check the daemon if the problem persists.'
    store.getState().noteRecoveryFailure(transient, sessionId)
    expect(store.getState().resync).toMatchObject({ status: 'recovering', cause: transient })
    store.getState().failResync(transient, sessionId)
    expect(store.getState().resync).toMatchObject({ status: 'failed', cause: transient })
    // A terminal recovery stays failed; guidance is bounded and single line.
    store.getState().failResync('late ignored', sessionId)
    expect(store.getState().resync?.cause).toBe(transient)
    expect(store.getState().resync?.cause.length).toBeLessThanOrEqual(280)
    await cache.fetchQuery({ queryKey: ['other'], queryFn: async () => 'unrelated' })
    cache.setQueryData(NODE_INFO_KEY, NODE_INFO)
    expect(store.getState().resync?.status).toBe('failed')
    await cache.fetchQuery({ queryKey: NODE_INFO_KEY, queryFn: async () => NODE_INFO })
    expect(store.getState().resync).toBeNull()
    // Mutations without an active recovery are no-ops.
    store.getState().noteRecoveryFailure(transient, sessionId)
    store.getState().failResync(transient, sessionId)
    expect(store.getState().resync).toBeNull()
  })

  it('logout and expiry clear the recovery state and cancel in-flight queries', async () => {
    for (const end of ['logout', 'expire'] as const) {
      const cache = new QueryClient()
      const store = createSessionStore({ storage, fetchImpl: okFetch(), cache })
      await store.getState().login('tok')
      const sessionId = store.getState().sessionId
      expect(store.getState().beginResync(sessionId)).toBe(true)
      let aborted: AbortSignal | undefined
      void cache.prefetchQuery({
        queryKey: ['probe'],
        queryFn: ({ signal }) =>
          new Promise<void>((_resolve, reject) => {
            aborted = signal
            signal.addEventListener('abort', () => reject(signal.reason))
          }),
      })
      await Promise.resolve()
      store.getState()[end]()
      // cache.clear() destroys the cached query, aborting its in-flight fetch.
      expect(aborted?.aborted).toBe(true)
      expect(store.getState().resync).toBeNull()
      expect(cache.getQueryData(NODE_INFO_KEY)).toBeUndefined()
      // Recovery mutations after the session died are no-ops.
      store.getState().failResync('late', sessionId)
      store.getState().beginResync(sessionId)
      expect(store.getState().resync).toBeNull()
    }
  })
})
