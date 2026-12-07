import { describe, expect, it, vi } from 'vitest'

import {
  AUTH_PASSWORD_PATH,
  AUTH_REQUEST_TIMEOUT_MS,
  AUTH_SETUP_PATH,
  AUTH_STATUS_PATH,
  type AuthFailure,
  fetchAuthStatus,
  postAuthLogin,
  postAuthLogout,
  postAuthPassword,
  postAuthSetup,
  type WebUser,
} from './auth'

const USER: WebUser = { id: 1, username: 'admin', role: 'admin' }

/** Well-formed daemon session reference: raw base64url, exactly 22 chars. */
const REF = 'a3F9x7Tk2pQ8zRvB1mWc0e'

const PASSWORD = 'correct horse battery'
const NEW_PASSWORD = 'replacement staple secret'

interface CapturedCall {
  path: string
  init: RequestInit
}

function stubFetch(handler: (call: CapturedCall, index: number) => Response | Promise<Response>): {
  fetch: typeof fetch
  calls: CapturedCall[]
} {
  const calls: CapturedCall[] = []
  const fetchImpl: typeof fetch = async (input, init) => {
    const call = { path: String(input), init: init ?? {} }
    calls.push(call)
    return handler(call, calls.length - 1)
  }
  return { fetch: fetchImpl, calls }
}

function jsonError(status: number, code: string, message: string, headers?: Record<string, string>): Response {
  const init = headers === undefined ? { status } : { status, headers }
  return new Response(JSON.stringify({ error: { code, message } }), init)
}

async function failureOf(promise: Promise<unknown>): Promise<AuthFailure> {
  return (await promise.catch((cause: unknown) => cause)) as AuthFailure
}

describe('auth wire client', () => {
  it('posts strict JSON credentials for setup and returns the created user', async () => {
    const { fetch, calls } = stubFetch(
      () => new Response(JSON.stringify(USER), { status: 201, headers: { 'content-type': 'application/json' } }),
    )
    const opened = await postAuthSetup('admin', PASSWORD, { fetchImpl: fetch })
    expect(opened).toEqual({ user: USER, sessionRef: null })
    expect(calls).toHaveLength(1)
    expect(calls[0]?.path).toBe(AUTH_SETUP_PATH)
    expect(calls[0]?.init.method).toBe('POST')
    expect(calls[0]?.init.body).toBe(JSON.stringify({ username: 'admin', password: PASSWORD }))
    expect(calls[0]?.init).toMatchObject({ credentials: 'same-origin', cache: 'no-store', redirect: 'error' })
    const headers = new Headers(calls[0]?.init.headers)
    // Cookie transport: no token header, JSON body, browser-managed session.
    expect(headers.get('Authorization')).toBeNull()
    expect(headers.get('Content-Type')).toBe('application/json')
    // The session reference is response metadata only: never sent.
    expect(headers.get('ClickVibe-Session-Ref')).toBeNull()
  })

  it('posts the exact password field names and resolves on 204', async () => {
    const { fetch, calls } = stubFetch(() => new Response(null, { status: 204 }))
    await expect(postAuthPassword(PASSWORD, NEW_PASSWORD, { fetchImpl: fetch })).resolves.toBeUndefined()
    expect(calls[0]?.path).toBe(AUTH_PASSWORD_PATH)
    expect(calls[0]?.init.body).toBe(JSON.stringify({ current_password: PASSWORD, new_password: NEW_PASSWORD }))
  })

  it('posts logout without a body and resolves on 204', async () => {
    const { fetch, calls } = stubFetch(() => new Response(null, { status: 204 }))
    await expect(postAuthLogout({ fetchImpl: fetch })).resolves.toBeUndefined()
    expect(calls[0]?.init.method).toBe('POST')
    expect(calls[0]?.init.body).toBeUndefined()
  })

  it('parses the auth status contract, including the anonymous user omission', async () => {
    const ready = stubFetch(() =>
      Response.json(
        { initialized: true, authenticated: true, user: USER },
        {
          status: 200,
          headers: { 'ClickVibe-Session-Ref': REF },
        },
      ),
    )
    await expect(fetchAuthStatus({ fetchImpl: ready.fetch })).resolves.toEqual({
      initialized: true,
      authenticated: true,
      user: USER,
      sessionRef: REF,
    })
    expect(ready.calls[0]).toMatchObject({
      path: AUTH_STATUS_PATH,
      init: { method: 'GET', credentials: 'same-origin' },
    })
    expect(new Headers(ready.calls[0]?.init.headers).get('ClickVibe-Session-Ref')).toBeNull()

    const anonymous = stubFetch(
      () => new Response(JSON.stringify({ initialized: true, authenticated: false }), { status: 200 }),
    )
    await expect(fetchAuthStatus({ fetchImpl: anonymous.fetch })).resolves.toEqual({
      initialized: true,
      authenticated: false,
      user: null,
      sessionRef: null,
    })

    const uninitialized = stubFetch(
      () => new Response(JSON.stringify({ initialized: false, authenticated: false }), { status: 200 }),
    )
    await expect(fetchAuthStatus({ fetchImpl: uninitialized.fetch })).resolves.toEqual({
      initialized: false,
      authenticated: false,
      user: null,
      sessionRef: null,
    })
  })

  it('rejects status payloads that violate the contract', async () => {
    // authenticated: true requires a user (OpenAPI WebAuthStatus if/then).
    const missingUser = stubFetch(
      () => new Response(JSON.stringify({ initialized: true, authenticated: true }), { status: 200 }),
    )
    expect((await failureOf(fetchAuthStatus({ fetchImpl: missingUser.fetch }))).kind).toBe('malformed')

    const wrongTypes = stubFetch(() => new Response(JSON.stringify({ initialized: 'yes' }), { status: 200 }))
    expect((await failureOf(fetchAuthStatus({ fetchImpl: wrongTypes.fetch }))).kind).toBe('malformed')

    const html = stubFetch(() => new Response('<html>proxy error</html>', { status: 200 }))
    const failure = await failureOf(fetchAuthStatus({ fetchImpl: html.fetch }))
    expect(failure.kind).toBe('malformed')
    if (failure.kind !== 'malformed') return expect.fail()
    expect(failure.message.length).toBeLessThanOrEqual(280)
    expect(failure.message).not.toContain('<html>')
  })

  it('returns the public user and the session ref on a successful 200 login', async () => {
    const { fetch, calls } = stubFetch(() =>
      Response.json(USER, { status: 200, headers: { 'ClickVibe-Session-Ref': REF } }),
    )
    await expect(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch })).resolves.toEqual({
      user: USER,
      sessionRef: REF,
    })
    const headers = new Headers(calls[0]?.init.headers)
    expect(headers.get('ClickVibe-Session-Ref')).toBeNull()
  })

  it('maps login 401 invalid_credentials onto the unauthorized kind', async () => {
    const { fetch } = stubFetch(() => jsonError(401, 'invalid_credentials', 'invalid credentials'))
    const failure = await failureOf(postAuthLogin('admin', 'nope-nope-nope', { fetchImpl: fetch }))
    expect(failure).toMatchObject({ kind: 'unauthorized', status: 401, code: 'invalid_credentials' })
  })

  it('maps setup 409 already_initialized onto the conflict kind', async () => {
    const { fetch } = stubFetch(() => jsonError(409, 'already_initialized', 'web auth is already initialized'))
    const failure = await failureOf(postAuthSetup('admin', PASSWORD, { fetchImpl: fetch }))
    expect(failure).toMatchObject({ kind: 'conflict', status: 409, code: 'already_initialized' })
  })

  it('maps login 429 onto rate_limited with the valid Retry-After seconds', async () => {
    const { fetch } = stubFetch(() =>
      jsonError(429, 'rate_limited', 'Too many login attempts.', { 'Retry-After': '37' }),
    )
    const failure = await failureOf(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('rate_limited')
    if (failure.kind !== 'rate_limited') return expect.fail()
    expect(failure.retryAfterSeconds).toBe(37)
  })

  it('ignores invalid or missing Retry-After headers', async () => {
    for (const retryAfter of [undefined, 'soon', '0', '-5', '1e2', '1.0', '0x5']) {
      const headers = retryAfter === undefined ? undefined : { 'Retry-After': retryAfter }
      const { fetch } = stubFetch(() => jsonError(429, 'rate_limited', 'Too many login attempts.', headers))
      const failure = await failureOf(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch }))
      expect(failure.kind).toBe('rate_limited')
      if (failure.kind !== 'rate_limited') return expect.fail()
      expect(failure.retryAfterSeconds).toBeNull()
    }
  })

  it('keeps the daemon error status when the error body read fails', async () => {
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('{"error":{"code":"internal_'))
        controller.error(new TypeError('body stream failed'))
      },
    })
    const { fetch } = stubFetch(() => new Response(stream, { status: 500 }))
    const failure = await failureOf(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('rejected')
    if (failure.kind !== 'rejected') return expect.fail()
    expect(failure.status).toBe(500)
    expect(failure.message).toContain('body stream failed')
  })

  it('redacts both passwords from transport failures, single-line and bounded', async () => {
    const { fetch } = stubFetch(() => {
      throw new TypeError(`send failed current=${PASSWORD} new=${NEW_PASSWORD}\n${'x'.repeat(400)}`)
    })
    const failure = await failureOf(postAuthPassword(PASSWORD, NEW_PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).not.toContain(PASSWORD)
    expect(failure.cause).not.toContain(NEW_PASSWORD)
    expect(failure.cause).toContain('***')
    expect(failure.cause).not.toMatch(/\n/)
    expect(failure.cause.length).toBeLessThanOrEqual(160)
  })

  it('redacts a password echoed inside a daemon error message', async () => {
    const { fetch } = stubFetch(() => jsonError(500, 'internal_error', `hash failed for password="${PASSWORD}"`))
    const failure = await failureOf(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('rejected')
    if (failure.kind !== 'rejected') return expect.fail()
    expect(failure.message).not.toContain(PASSWORD)
    expect(failure.message).toContain('***')
  })

  it('redacts JSON password fields echoed in transport errors', async () => {
    const { fetch } = stubFetch(() => {
      throw new TypeError(`payload rejected: {"current_password":"${PASSWORD}","new_password":"${NEW_PASSWORD}"}`)
    })
    const failure = await failureOf(postAuthPassword(PASSWORD, NEW_PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).not.toContain(PASSWORD)
    expect(failure.cause).not.toContain(NEW_PASSWORD)
    expect(failure.cause).toContain('***')
  })

  it('fails with a bounded deadline when the daemon hangs', async () => {
    vi.useFakeTimers()
    try {
      const { fetch, calls } = stubFetch(() => new Promise<Response>(() => {}))
      let failure: AuthFailure | undefined
      const pending = postAuthLogin('admin', PASSWORD, { fetchImpl: fetch }).catch(
        (cause: unknown) => (failure = cause as AuthFailure),
      )
      await vi.advanceTimersByTimeAsync(AUTH_REQUEST_TIMEOUT_MS)
      await pending
      expect(failure?.kind).toBe('network')
      if (failure?.kind !== 'network') return expect.fail()
      expect(failure.cause).toContain('timed out after 10s (request deadline)')
      expect(calls).toHaveLength(1)
    } finally {
      vi.useRealTimers()
    }
  })

  it('propagates a caller abort above the deadline', async () => {
    vi.useFakeTimers()
    try {
      const controller = new AbortController()
      const { fetch } = stubFetch(() => {
        controller.abort()
        throw new DOMException('The user aborted a request.', 'AbortError')
      })
      const failure = await failureOf(fetchAuthStatus({ fetchImpl: fetch, signal: controller.signal }))
      expect(failure).toMatchObject({ name: 'AbortError' })
    } finally {
      vi.useRealTimers()
    }
  })

  it('does not reach the network when the caller is already aborted', async () => {
    const controller = new AbortController()
    controller.abort()
    let reached = 0
    const fetchImpl: typeof fetch = async () => {
      reached += 1
      return new Response('{}', { status: 200 })
    }
    await expect(fetchAuthStatus({ fetchImpl, signal: controller.signal })).rejects.toMatchObject({
      name: 'AbortError',
    })
    expect(reached).toBe(0)
  })

  it('treats a wrong 2xx status as a malformed sign-in response', async () => {
    const { fetch } = stubFetch(() => new Response(JSON.stringify(USER), { status: 200 }))
    const failure = await failureOf(postAuthSetup('admin', PASSWORD, { fetchImpl: fetch }))
    expect(failure.kind).toBe('malformed')
    if (failure.kind !== 'malformed') return expect.fail()
    expect(failure.message.length).toBeLessThanOrEqual(280)
  })

  it.each([
    ['with padding', 'c3F9x7Tk2pQ8zRvB1mWc0=='],
    ['with standard base64 characters', 'c3F9x7Tk2pQ8zRvB1mWc0eY/'],
    ['shorter than 22 chars', 'a3F9x7Tk2pQ8zRvB1m'],
    ['longer than 22 chars', 'a3F9x7Tk2pQ8zRvB1mWc0eYdA'],
  ])('ignores a %s session-ref header', async (_kind, value) => {
    const { fetch } = stubFetch(() => Response.json(USER, { status: 200, headers: { 'ClickVibe-Session-Ref': value } }))
    await expect(postAuthLogin('admin', PASSWORD, { fetchImpl: fetch })).resolves.toEqual({
      user: USER,
      sessionRef: null,
    })
  })

  it('drops the session-ref header when the status payload is malformed', async () => {
    const { fetch } = stubFetch(() =>
      Response.json(
        { initialized: true, authenticated: true },
        {
          status: 200,
          headers: { 'ClickVibe-Session-Ref': REF },
        },
      ),
    )
    expect((await failureOf(fetchAuthStatus({ fetchImpl: fetch }))).kind).toBe('malformed')
  })
})
