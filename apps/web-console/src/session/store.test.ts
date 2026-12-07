import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it, vi } from 'vitest'
import { AUTH_LOGIN_PATH, AUTH_LOGOUT_PATH, AUTH_PASSWORD_PATH, AUTH_SETUP_PATH, AUTH_STATUS_PATH } from '@/api/auth'
import { NODE_INFO_KEY } from '@/api/node'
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
    expect(await f.state().changePassword('invalid_credentials', NEXT)).toBe(false)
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

  it.each(['network', '503'])('keeps the session on a password-write %s without retrying', async (failure) => {
    const f = fixture()
    await f.boot(READY)
    const detail = `upstream reset ${PASSWORD} and ${NEXT}\n${'x'.repeat(400)}`
    if (failure === 'network') f.fetchImpl.mockRejectedValueOnce(new TypeError(detail))
    else f.fetchImpl.mockResolvedValueOnce(serverError(503, 'unavailable', detail))
    expect(await f.state().changePassword(PASSWORD, NEXT)).toBe(false)
    expect(f.state()).toMatchObject({ phase: 'ready', accountBusy: null, accountNotice: { kind: 'error' } })
    const message = f.state().accountNotice?.message ?? ''
    expect(message).toContain('upstream reset')
    expect(message).not.toContain(PASSWORD.trim())
    expect(message).not.toContain(NEXT)
    expect(message).not.toMatch(/[\r\n]/)
    expect(message.length).toBeLessThanOrEqual(280)
    expect(f.paths()).toEqual([AUTH_STATUS_PATH, AUTH_PASSWORD_PATH])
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
