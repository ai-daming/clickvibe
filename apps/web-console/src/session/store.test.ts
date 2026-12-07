import { QueryClient } from '@tanstack/react-query'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AUTH_LOGIN_PATH, AUTH_LOGOUT_PATH, AUTH_PASSWORD_PATH, AUTH_SETUP_PATH, AUTH_STATUS_PATH } from '@/api/auth'
import { NODE_INFO_KEY } from '@/api/node'
import { SESSION_REF_HEADER } from '@/lib/http'
import { PASSWORD_PENDING_STORAGE_KEY } from './password-pending'
import { createSessionStore } from './store'

const USER = { id: 1, username: 'admin', role: 'admin' }
const PASSWORD = '  correct horse battery  '
const NEXT = 'replacement staple secret'
const SETUP = { initialized: false, authenticated: false }
const ANONYMOUS = { initialized: true, authenticated: false }
const READY = { initialized: true, authenticated: true, user: USER }

function serverError(status: number, code: string, message: string, headers?: HeadersInit) {
  return Response.json({ error: { code, message } }, { status, ...(headers && { headers }) })
}

function brokenPasswordResponse() {
  return new Response(
    new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('{"error":'))
      },
      pull(controller) {
        controller.error(new Error(`proxy cut the body for ${PASSWORD} and ${NEXT}\n${'x'.repeat(400)}`))
      },
    }),
    { status: 401 },
  )
}

function fixture() {
  const fetchImpl = vi.fn<typeof fetch>()
  const cache = new QueryClient()
  let now = 1000
  const store = createSessionStore({ fetchImpl, cache, now: () => now })
  return {
    store,
    state: store.getState,
    fetchImpl,
    cache,
    advance: (ms: number) => {
      now += ms
    },
    paths: () => fetchImpl.mock.calls.map(([path]) => path),
    async boot(status: typeof SETUP | typeof READY) {
      fetchImpl.mockResolvedValueOnce(Response.json(status))
      await store.getState().bootstrap()
    },
  }
}

describe('auth status', () => {
  it.each([
    [SETUP, 'setup'],
    [ANONYMOUS, 'anonymous'],
    [READY, 'ready'],
  ] as const)('maps %o to %s', async (status, phase) => {
    const f = fixture()
    await f.boot(status)
    expect(f.state()).toMatchObject({ phase, user: phase === 'ready' ? USER : null, bootError: null })
    expect(f.paths()).toEqual([AUTH_STATUS_PATH])
  })

  it.each(['network', '503'])('reports a %s boot error and recovers on an explicit retry', async (failure) => {
    const f = fixture()
    if (failure === 'network') f.fetchImpl.mockRejectedValueOnce(new TypeError('Socket reset\nupstream'))
    else f.fetchImpl.mockResolvedValueOnce(serverError(503, 'unavailable', 'Gateway offline'))
    await f.state().bootstrap()
    expect(f.state().phase).toBe('boot')
    expect(f.state().bootError).toContain(failure === 'network' ? 'Socket reset upstream' : 'Gateway offline')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH])
    await f.boot(ANONYMOUS)
    expect(f.state()).toMatchObject({ phase: 'anonymous', bootError: null })
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_STATUS_PATH])
  })

  it('waits for status before accepting credentials and coalesces duplicate probes', async () => {
    const f = fixture()
    let finish!: (response: Response) => void
    f.fetchImpl.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        finish = resolve
      }),
    )
    const boot = f.state().bootstrap()
    await f.state().bootstrap()
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    expect(await f.state().setup('admin', PASSWORD)).toBe(false)
    finish(Response.json(ANONYMOUS))
    await boot
    expect(f.state().phase).toBe('anonymous')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH])
  })
})

describe('setup and login', () => {
  it('sets up the first administrator and gets the public user directly', async () => {
    const f = fixture()
    await f.boot(SETUP)
    f.fetchImpl.mockResolvedValueOnce(Response.json(USER, { status: 201 }))
    expect(await f.state().setup('  Admin ', PASSWORD)).toBe(true)
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER })
    expect(f.fetchImpl.mock.calls[1]?.[1]?.body).toBe(JSON.stringify({ username: '  Admin ', password: PASSWORD }))
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_SETUP_PATH])
  })

  it.each(['switch', 'check'])('preserves setup 409 until the user chooses to %s', async (action) => {
    const f = fixture()
    await f.boot(SETUP)
    f.fetchImpl.mockResolvedValueOnce(serverError(409, 'already_initialized', 'An admin account already exists'))
    expect(await f.state().setup('admin', PASSWORD)).toBe(false)
    const notice = f.state().notice
    expect(f.state().phase).toBe('setup')
    expect(notice).toMatchObject({
      kind: 'conflict',
      message: expect.stringContaining('An admin account already exists'),
    })
    expect(await f.state().setup('admin', PASSWORD)).toBe(false)
    expect(f.state().notice).toBe(notice)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_SETUP_PATH])
    if (action === 'switch') f.state().switchToLogin()
    else await f.boot(ANONYMOUS)
    expect(f.state()).toMatchObject({ phase: 'anonymous', notice: null })
  })

  it('validates setup fields without requesting a write', async () => {
    const f = fixture()
    await f.boot(SETUP)
    expect(await f.state().setup('_admin', PASSWORD)).toBe(false)
    expect(f.state().notice?.message).toContain('start with a letter or digit')
    expect(await f.state().setup('admin', '😀😀')).toBe(false)
    expect(f.state().notice?.message).toContain('UTF-8 bytes')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH])
  })

  it('keeps login 401 anonymous with actionable, password-redacted feedback', async () => {
    const f = fixture()
    await f.boot(ANONYMOUS)
    f.fetchImpl.mockResolvedValueOnce(serverError(401, 'invalid_credentials', `Rejected ${PASSWORD}`))
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    expect(f.state().phase).toBe('anonymous')
    expect(f.state().notice?.message).toContain('Check the username and password')
    expect(f.state().notice?.message).not.toContain(PASSWORD.trim())
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGIN_PATH])
  })

  it('honors Retry-After and requires a new user submission after it expires', async () => {
    const f = fixture()
    await f.boot(ANONYMOUS)
    f.fetchImpl.mockResolvedValueOnce(serverError(429, 'rate_limited', 'Too many attempts', { 'Retry-After': '30' }))
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    expect(f.state().retryAt).toBe(31_000)
    expect(f.state().notice?.message).toContain('Wait 30s')
    f.advance(29_999)
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    f.advance(1)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGIN_PATH])
    f.fetchImpl.mockResolvedValueOnce(Response.json(USER))
    expect(await f.state().login('admin', PASSWORD)).toBe(true)
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, retryAt: null })
  })

  it('blocks duplicate login submissions and clears the old cache on success', async () => {
    const f = fixture()
    await f.boot(ANONYMOUS)
    f.cache.setQueryData(['old'], 'snapshot')
    let finish!: (response: Response) => void
    f.fetchImpl.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        finish = resolve
      }),
    )
    const first = f.state().login('admin', PASSWORD)
    expect(f.state().loginBusy).toBe(true)
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    expect(await f.state().logout()).toBe(false)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGIN_PATH])
    finish(Response.json(USER))
    expect(await first).toBe(true)
    expect(f.state().loginBusy).toBe(false)
    expect(f.cache.getQueryData(['old'])).toBeUndefined()
  })

  it('surfaces CSRF rejection without leaking the submitted password or retrying', async () => {
    const f = fixture()
    await f.boot(ANONYMOUS)
    f.fetchImpl.mockResolvedValueOnce(
      serverError(403, 'csrf_rejected', `Rejected ${PASSWORD}\nOrigin mismatch ${'x'.repeat(400)}`),
    )
    expect(await f.state().login('admin', PASSWORD)).toBe(false)
    const message = f.state().notice?.message ?? ''
    expect(message).toContain('HTTP 403')
    expect(message).toContain('Origin mismatch')
    expect(message).toContain('Reload the page')
    expect(message).not.toContain(PASSWORD.trim())
    expect(message).not.toMatch(/[\r\n]/)
    expect(message.length).toBeLessThanOrEqual(280)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGIN_PATH])
  })
})

describe('account writes', () => {
  it('keeps the current session and cached data after password change', async () => {
    const f = fixture()
    await f.boot(READY)
    const { sessionId } = f.state()
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(true)
    expect(f.state()).toMatchObject({ phase: 'ready', sessionId, user: USER, accountNotice: { kind: 'success' } })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])
  })

  it.each([
    ['invalid_credentials', 'ready'],
    ['unauthorized', 'anonymous'],
  ] as const)('handles a password-change 401 %s as %s', async (code, phase) => {
    const f = fixture()
    await f.boot(READY)
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    f.fetchImpl.mockResolvedValueOnce(serverError(401, code, 'Daemon diagnostic'))
    expect(await f.state().changePassword(code, NEXT)).toBe(false)
    expect(f.state().phase).toBe(phase)
    if (phase === 'ready') {
      expect(f.state().accountNotice?.message).toContain('current password')
      expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    } else {
      expect(f.state().notice?.message).toContain('Sign in again')
      expect(f.cache.getQueryData(NODE_INFO_KEY)).toBeUndefined()
    }
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])
  })

  it.each([
    [READY, 'ready'],
    [ANONYMOUS, 'anonymous'],
    [{ ...READY, user: { ...USER, id: 2 } }, 'anonymous'],
  ] as const)('checks session status after a broken password 401 and moves to %s', async (status, phase) => {
    const f = fixture()
    await f.boot(READY)
    const { sessionId } = f.state()
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    f.fetchImpl.mockResolvedValueOnce(brokenPasswordResponse()).mockResolvedValueOnce(Response.json(status))

    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)

    expect(f.state()).toMatchObject({ phase, accountBusy: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe(phase === 'ready' ? 'snapshot' : undefined)
    const message = (phase === 'ready' ? f.state().accountNotice?.message : f.state().notice?.message) ?? ''
    expect(message).toContain('proxy cut the body')
    expect(message).not.toContain(PASSWORD.trim())
    expect(message).not.toContain(NEXT)
    expect(message).not.toMatch(/[\r\n]/)
    expect(message.length).toBeLessThanOrEqual(280)
    if (phase === 'ready') {
      expect(f.state().sessionId).toBe(sessionId)
      expect(message).not.toMatch(/rejected the current password|sign in again/i)
    } else {
      expect(message).toMatch(/sign in again/i)
    }
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_STATUS_PATH])
    expect(f.fetchImpl.mock.calls[2]?.[1]).toMatchObject({ method: 'GET', credentials: 'same-origin' })
  })

  it('keeps the session when the one status probe after a broken password 401 fails', async () => {
    const f = fixture()
    await f.boot(READY)
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    f.fetchImpl.mockResolvedValueOnce(brokenPasswordResponse())
    f.fetchImpl.mockRejectedValueOnce(new Error(`status connection reset for ${NEXT}`))

    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)

    const message = f.state().accountNotice?.message ?? ''
    expect(message).toContain('proxy cut the body')
    expect(message).toContain('status connection reset')
    expect(message).not.toContain(NEXT)
    expect(message.length).toBeLessThanOrEqual(280)
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, accountBusy: null, notice: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_STATUS_PATH])
  })

  it.each([
    ['proxy envelope', () => new Response('<html>gateway</html>', { status: 401 })],
    ['unrecognized code', () => serverError(401, ' unauthorized ', 'Unexpected daemon error')],
  ] as const)('checks status after a password 401 with a %s', async (_kind, response) => {
    const f = fixture()
    await f.boot(READY)
    f.fetchImpl.mockResolvedValueOnce(response()).mockResolvedValueOnce(Response.json(READY))

    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state().phase).toBe('ready')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_STATUS_PATH])
  })

  it('aborts a superseded status probe and ignores a stale unauthenticated response', async () => {
    const f = fixture()
    await f.boot(READY)
    f.fetchImpl.mockResolvedValueOnce(brokenPasswordResponse())
    let finish!: (response: Response) => void
    let start!: (signal: AbortSignal | null | undefined) => void
    const called = new Promise<AbortSignal | null | undefined>((resolve) => {
      start = resolve
    })
    f.fetchImpl.mockImplementationOnce((_path, options) => {
      start(options?.signal)
      return new Promise((resolve) => {
        finish = resolve
      })
    })
    const writing = f.state().changePassword(PASSWORD, NEXT)
    const signal = await called
    f.state().expire()
    expect(signal?.aborted).toBe(true)

    const newUser = { ...USER, id: 2 }
    f.fetchImpl.mockResolvedValueOnce(Response.json(newUser))
    expect(await f.state().login('admin', PASSWORD)).toBe(true)
    const { sessionId } = f.state()
    f.cache.setQueryData(NODE_INFO_KEY, 'new snapshot')
    finish(Response.json(ANONYMOUS))
    expect(await writing).toBe(false)
    expect(f.state()).toMatchObject({ phase: 'ready', user: newUser, sessionId, accountNotice: null, notice: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('new snapshot')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_STATUS_PATH, AUTH_LOGIN_PATH])
  })

  it.each(['network', '503', 'malformed success'])(
    'keeps the session on a password-write %s without retrying',
    async (failure) => {
      const f = fixture()
      await f.boot(READY)
      const detail = `upstream reset ${PASSWORD} and ${NEXT}\n${'x'.repeat(400)}`
      if (failure === 'network') f.fetchImpl.mockRejectedValueOnce(new TypeError(detail))
      else if (failure === '503') f.fetchImpl.mockResolvedValueOnce(serverError(503, 'unavailable', detail))
      else f.fetchImpl.mockResolvedValueOnce(Response.json({ unexpected: true }))
      expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
      expect(f.state()).toMatchObject({ phase: 'ready', accountBusy: null, accountNotice: { kind: 'error' } })
      const message = f.state().passwordChangePending ?? ''
      expect(message).toMatch(/pending confirmation/i)
      expect(message).toContain(failure === 'malformed success' ? 'HTTP 204' : 'upstream reset')
      expect(message).not.toContain(PASSWORD.trim())
      expect(message).not.toContain(NEXT)
      expect(message).not.toMatch(/[\r\n]/)
      expect(message).not.toMatch(/retry/i)
      expect(message.length).toBeLessThanOrEqual(280)
      expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
      expect(f.state().passwordChangePending).toBe(message)
      expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])
    },
  )

  it('blocks another write after the daemon applies the password change but loses its acknowledgement', async () => {
    const f = fixture()
    await f.boot(READY)
    const { sessionId } = f.state()
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    let daemonPassword = PASSWORD
    f.fetchImpl.mockImplementationOnce(async (_path, options) => {
      const { current_password, new_password } = JSON.parse(String(options?.body))
      expect(current_password).toBe(daemonPassword)
      daemonPassword = new_password
      throw new TypeError(`acknowledgement lost after applying ${new_password}`)
    })

    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state().passwordChangePending).toContain('acknowledgement lost')
    expect(f.state().passwordChangePending).not.toContain(NEXT)
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(daemonPassword).toBe(NEXT)
    expect(f.state().reconcilePasswordChange('new')).toBe(true)
    expect(f.state().reconcilePasswordChange('new')).toBe(false)
    expect(f.state()).toMatchObject({
      phase: 'ready',
      sessionId,
      passwordChangePending: null,
      accountNotice: { kind: 'success' },
    })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])
  })

  it('allows a fresh change only after the operator confirms the previous password still works', async () => {
    const f = fixture()
    await f.boot(READY)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('connection reset'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(await f.state().changePassword('', NEXT)).toBe(false)
    expect(f.state().reconcilePasswordChange('previous')).toBe(true)
    expect(f.state()).toMatchObject({ passwordChangePending: null, accountNotice: null })
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])

    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(true)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_PASSWORD_PATH])
  })

  it('reports a password-write deadline as pending and clears it on sign-out', async () => {
    vi.useFakeTimers()
    try {
      const f = fixture()
      await f.boot(READY)
      f.fetchImpl.mockReturnValueOnce(new Promise(() => {}))
      const change = f.state().changePassword(PASSWORD, NEXT)
      await vi.advanceTimersByTimeAsync(10_000)
      expect(await change).toBe(false)
      expect(f.state().passwordChangePending).toContain('timed out after 10s')
      expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
      f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
      expect(await f.state().logout()).toBe(true)
      expect(f.state()).toMatchObject({ phase: 'anonymous', passwordChangePending: null })
      expect(f.state().reconcilePasswordChange('previous')).toBe(false)
      expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_LOGOUT_PATH])
    } finally {
      vi.useRealTimers()
    }
  })

  it.each(['network', '503'])('keeps the session on a logout %s without retrying', async (failure) => {
    const f = fixture()
    await f.boot(READY)
    if (failure === 'network') f.fetchImpl.mockRejectedValueOnce(new TypeError('upstream reset'))
    else f.fetchImpl.mockResolvedValueOnce(serverError(503, 'unavailable', 'upstream reset'))
    expect(await f.state().logout()).toBe(false)
    expect(f.state()).toMatchObject({ phase: 'ready', accountBusy: null, accountNotice: { kind: 'error' } })
    expect(f.state().accountNotice?.message).toContain('upstream reset')
    expect(f.state().accountNotice?.message).toContain('retry sign-out')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGOUT_PATH])
  })

  it('ignores a late logout response after expiry and a new sign-in', async () => {
    const f = fixture()
    await f.boot(READY)
    let finish!: (response: Response) => void
    f.fetchImpl.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        finish = resolve
      }),
    )
    const logout = f.state().logout()
    expect(await f.state().logout()).toBe(false)
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    f.state().expire()
    f.fetchImpl.mockResolvedValueOnce(Response.json(USER))
    expect(await f.state().login('admin', PASSWORD)).toBe(true)
    const { sessionId } = f.state()
    f.cache.setQueryData(NODE_INFO_KEY, 'new snapshot')
    finish(new Response(null, { status: 204 }))
    expect(await logout).toBe(false)
    expect(f.state()).toMatchObject({ phase: 'ready', sessionId, accountNotice: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('new snapshot')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_LOGOUT_PATH, AUTH_LOGIN_PATH])
  })
})

describe('resync recovery', () => {
  it('coalesces repeats, keeps a safe failure, and clears on the real node read', async () => {
    const f = fixture()
    await f.boot(READY)
    const { sessionId } = f.state()
    expect(f.state().beginResync(sessionId + 1)).toBe(false)
    expect(f.state().beginResync(sessionId)).toBe(true)
    const recovery = f.state().resync
    expect(f.state().beginResync(sessionId)).toBe(false)
    expect(f.state().resync).toBe(recovery)
    f.state().noteRecoveryFailure('Gateway offline', sessionId)
    expect(f.state().resync).toEqual({ status: 'recovering', cause: 'Gateway offline' })
    f.state().failResync('Bad gateway', sessionId)
    f.state().failResync('Late failure', sessionId)
    expect(f.state().resync).toEqual({ status: 'failed', cause: 'Bad gateway' })
    await f.cache.fetchQuery({ queryKey: ['unrelated'], queryFn: async () => 'other data' })
    f.cache.setQueryData(NODE_INFO_KEY, 'manual snapshot')
    expect(f.state().resync?.status).toBe('failed')
    await f.cache.fetchQuery({ queryKey: NODE_INFO_KEY, queryFn: async () => 'real snapshot' })
    expect(f.state().resync).toBeNull()
    f.state().noteRecoveryFailure('Late failure', sessionId)
    expect(f.state().resync).toBeNull()
  })

  it.each(['logout', 'expire'] as const)('%s clears cached data and cancels further recovery', async (operation) => {
    const f = fixture()
    await f.boot(READY)
    const { sessionId } = f.state()
    expect(f.state().beginResync(sessionId)).toBe(true)
    f.cache.setQueryData(['protected'], 'snapshot')
    let observed: AbortSignal | undefined
    void f.cache.prefetchQuery({
      queryKey: ['in flight'],
      queryFn: ({ signal }) =>
        new Promise<void>((_resolve, reject) => {
          observed = signal
          signal.addEventListener('abort', () => reject(signal.reason))
        }),
    })
    if (operation === 'logout') f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    await f.state()[operation]()
    expect(f.state()).toMatchObject({ phase: 'anonymous', user: null, resync: null })
    expect(f.state().sessionId).not.toBe(sessionId)
    expect(observed?.aborted).toBe(true)
    expect(f.cache.getQueryData(['protected'])).toBeUndefined()
    expect(f.state().beginResync(sessionId)).toBe(false)
    f.state().failResync('Late failure', sessionId)
    expect(f.state().resync).toBeNull()
  })
})

describe('session-ref pending marker (F2)', () => {
  const R1 = 'a3F9x7Tk2pQ8zRvB1mWc0e'
  const R2 = 'zY9xWvUtSrQpOnMlKjIh8g'

  function withRef(body: unknown, status: number, ref: string | null) {
    const headers = ref === null ? undefined : { [SESSION_REF_HEADER]: ref }
    return Response.json(body, { status, ...(headers && { headers }) })
  }

  function refFixture(options: { throwOnSetItem?: boolean } = {}) {
    const fetchImpl = vi.fn<typeof fetch>()
    const cache = new QueryClient()
    const data = new Map<string, string>()
    const storage: Storage = {
      get length() {
        return data.size
      },
      key: (index: number) => [...data.keys()][index] ?? null,
      getItem: (key: string) => data.get(key) ?? null,
      setItem: (key: string, value: string) => {
        if (options.throwOnSetItem === true) throw new DOMException('storage denied', 'SecurityError')
        data.set(key, value)
      },
      removeItem: (key: string) => void data.delete(key),
      clear: () => void data.clear(),
    }
    vi.stubGlobal('sessionStorage', storage)
    const store = createSessionStore({ fetchImpl, cache })
    return {
      store,
      state: store.getState,
      fetchImpl,
      cache,
      data,
      marker: () => data.get(PASSWORD_PENDING_STORAGE_KEY) ?? null,
      paths: () => fetchImpl.mock.calls.map(([path]) => path),
      headers: () => fetchImpl.mock.calls.map(([, init]) => new Headers(init?.headers)),
      async boot(status: typeof SETUP | typeof READY, ref: string | null = null) {
        fetchImpl.mockResolvedValueOnce(withRef(status, 200, ref))
        await store.getState().bootstrap()
      },
      /** A fresh page load against the same tab storage and fetch history. */
      reload() {
        const next = createSessionStore({ fetchImpl, cache })
        return { state: next.getState }
      },
    }
  }

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('never sends the session ref on any request', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(true)
    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().logout()).toBe(true)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_LOGOUT_PATH])
    for (const requestHeaders of f.headers()) expect(requestHeaders.get(SESSION_REF_HEADER)).toBeNull()
    // A definitive success leaves no marker behind.
    expect(f.marker()).toBeNull()
  })

  it('restores the generic pending marker when a reload boots with the same in-flight ref', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    let finish!: (response: Response) => void
    f.fetchImpl.mockImplementationOnce(() => {
      expect(f.marker()).toBe(R1)
      return new Promise<Response>((resolve) => {
        finish = resolve
      })
    })
    const writing = f.state().changePassword(PASSWORD, NEXT)
    expect(f.state().accountBusy).toBe('password')
    // The marker is persisted synchronously before the single POST.
    expect(f.marker()).toBe(R1)

    // A fresh page (same tab storage) boots and finds the matching marker.
    const reloaded = f.reload()
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R1))
    await reloaded.state().bootstrap()
    expect(reloaded.state().phase).toBe('ready')
    const restored = reloaded.state().passwordChangePending
    expect(restored).toContain('pending confirmation')
    expect(restored).not.toContain(PASSWORD.trim())
    expect(restored).not.toContain(NEXT)
    // The restored pending blocks another password POST in the new page.
    const before = f.paths().length
    expect(await reloaded.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.paths().length).toBe(before)

    f.state().expire()
    finish(new Response(null, { status: 204 }))
    expect(await writing).toBe(false)
    expect(f.marker()).toBe(R1)
    expect(reloaded.state().passwordChangePending).toBe(restored)
  })

  it('restores a lost-ack pending after reload and blocks another POST until reconciliation', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    let daemonPassword = PASSWORD
    f.fetchImpl.mockImplementationOnce(async (_path, options) => {
      const { current_password, new_password } = JSON.parse(String(options?.body))
      expect(current_password).toBe(daemonPassword)
      daemonPassword = new_password
      throw new TypeError('acknowledgement lost')
    })
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(daemonPassword).toBe(NEXT)
    expect(f.state().passwordChangePending).toContain('acknowledgement lost')
    expect(f.marker()).toBe(R1)

    const reloaded = f.reload()
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R1))
    await reloaded.state().bootstrap()
    expect(reloaded.state().passwordChangePending).toContain('pending confirmation')
    const before = f.paths().length
    expect(await reloaded.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.paths().length).toBe(before)
    // Reconciliation is the only exit, and it clears the persisted marker.
    expect(reloaded.state().reconcilePasswordChange('new')).toBe(true)
    expect(f.marker()).toBeNull()
    expect(reloaded.state().passwordChangePending).toBeNull()
    expect(reloaded.state().accountNotice).toMatchObject({ kind: 'success' })
  })

  it('adopts a replacement ref observed by a same-account ambiguous 401 probe', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    f.fetchImpl.mockResolvedValueOnce(serverError(401, ' gateway ', 'Truncated daemon error'))
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R2))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    // F1 unchanged: the same account keeps the ready session and its cache.
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, accountBusy: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    expect(f.state().accountNotice?.message).toContain('unclear HTTP 401')

    // The adopted ref governs the next write's persisted marker.
    f.fetchImpl.mockRejectedValueOnce(new TypeError('acknowledgement lost'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.marker()).toBe(R2)

    // A page that only knows the older ref cannot inherit the new marker.
    const reloaded = f.reload()
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R1))
    await reloaded.state().bootstrap()
    expect(reloaded.state().passwordChangePending).toBeNull()
    expect(f.marker()).toBeNull()
  })

  it('clears the persisted marker on an ambiguous 401 while keeping F1 behavior', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.cache.setQueryData(NODE_INFO_KEY, 'snapshot')
    // The marker persisted before the POST is definitive: an unreadable-body
    // 401 never applied the write, and the status probe only classifies the
    // session.
    f.fetchImpl.mockResolvedValueOnce(new Response('<html>gateway</html>', { status: 401 }))
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R1))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.marker()).toBeNull()
    // F1 unchanged: the same account keeps the ready session, cache and
    // ambiguous-rejection notice; the marker can no longer be restored.
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, accountBusy: null, passwordChangePending: null })
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('snapshot')
    expect(f.state().accountNotice?.message).toContain('unclear HTTP 401')
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH, AUTH_STATUS_PATH])
    const reloaded = f.reload()
    f.fetchImpl.mockResolvedValueOnce(withRef(READY, 200, R1))
    await reloaded.state().bootstrap()
    expect(reloaded.state().passwordChangePending).toBeNull()
  })

  it.each([
    ['definitive success', () => new Response(null, { status: 204 }), true, 'ready'],
    ['wrong current password', () => serverError(401, 'invalid_credentials', 'bad current password'), false, 'ready'],
    ['terminal session 401', () => serverError(401, 'unauthorized', 'session unknown'), false, 'anonymous'],
    ['definitive rejection', () => serverError(403, 'csrf_rejected', 'cross-site write'), false, 'ready'],
  ] as const)('clears the persisted marker on a %s', async (_kind, respond, changed, phase) => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.fetchImpl.mockResolvedValueOnce(respond())
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(changed)
    expect(f.state().phase).toBe(phase)
    expect(f.marker()).toBeNull()
    expect(f.state().passwordChangePending).toBeNull()
  })

  it('clears the persisted marker when the operator reconciles as previous', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('connection reset'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.marker()).toBe(R1)
    expect(f.state().reconcilePasswordChange('previous')).toBe(true)
    expect(f.marker()).toBeNull()
    expect(f.state().passwordChangePending).toBeNull()
  })

  it('clears the persisted marker on a successful sign-out', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('acknowledgement lost'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.marker()).toBe(R1)
    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().logout()).toBe(true)
    expect(f.state().phase).toBe('anonymous')
    expect(f.marker()).toBeNull()
  })

  it('leaves a matching marker on a protected expiry and never lets a new ref inherit it', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('acknowledgement lost'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    f.state().expire()
    // The expiry resets the session, but the write may have committed: the
    // matching marker stays persisted for the operator to reconcile later.
    expect(f.state()).toMatchObject({ phase: 'anonymous', passwordChangePending: null })
    expect(f.marker()).toBe(R1)
    // The next sign-in mints a new ref: it cannot inherit the old marker.
    f.fetchImpl.mockResolvedValueOnce(withRef(USER, 200, R2))
    expect(await f.state().login('admin', PASSWORD)).toBe(true)
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, passwordChangePending: null })
    expect(f.marker()).toBeNull()
    f.fetchImpl.mockResolvedValueOnce(new Response(null, { status: 204 }))
    expect(await f.state().changePassword(NEXT, PASSWORD)).toBe(true)
    expect(f.marker()).toBeNull()
  })

  it('degrades to in-memory behavior when sessionStorage refuses the marker write', async () => {
    const f = refFixture({ throwOnSetItem: true })
    await f.boot(READY, R1)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('acknowledgement lost'))
    // The failed marker write never surfaces; the pending still blocks writes.
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state().passwordChangePending).toContain('acknowledgement lost')
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state().reconcilePasswordChange('new')).toBe(true)
    expect(f.state().passwordChangePending).toBeNull()
  })

  it('keeps storage untouched when the daemon omits the session ref', async () => {
    const f = refFixture()
    f.data.set(PASSWORD_PENDING_STORAGE_KEY, R1)
    await f.boot(READY)
    // No ref header: plain in-memory behavior — no restore, no storage write.
    expect(f.state().phase).toBe('ready')
    expect(f.state().passwordChangePending).toBeNull()
    expect(f.marker()).toBe(R1)
    f.fetchImpl.mockRejectedValueOnce(new TypeError('acknowledgement lost'))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state().passwordChangePending).toContain('acknowledgement lost')
    expect(f.marker()).toBe(R1)
  })

  it('ignores a late write outcome from a dead page era without mutating the new marker', async () => {
    const f = refFixture()
    await f.boot(READY, R1)
    let finish!: (response: Response) => void
    f.fetchImpl.mockReturnValueOnce(
      new Promise<Response>((resolve) => {
        finish = resolve
      }),
    )
    const writing = f.state().changePassword(PASSWORD, NEXT)
    expect(f.marker()).toBe(R1)
    f.state().expire()
    f.fetchImpl.mockResolvedValueOnce(withRef(USER, 200, R2))
    expect(await f.state().login('admin', PASSWORD)).toBe(true)
    // The new session ref removed the old marker on open.
    expect(f.marker()).toBeNull()
    f.cache.setQueryData(NODE_INFO_KEY, 'new snapshot')
    finish(new Response(null, { status: 204 }))
    expect(await writing).toBe(false)
    // The stale callback changed nothing: no success, no marker write.
    expect(f.state()).toMatchObject({ phase: 'ready', user: USER, accountBusy: null, passwordChangePending: null })
    expect(f.marker()).toBeNull()
    expect(f.cache.getQueryData(NODE_INFO_KEY)).toBe('new snapshot')
  })
})
