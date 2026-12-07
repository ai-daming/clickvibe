import { afterEach, describe, expect, it, vi } from 'vitest'

import { type ApiFailure, describeControlFailure, describeSessionFailure } from './api-error'
import { daemonAcceptHeaders, getJson, NODE_INFO_PATH, NODE_INFO_TIMEOUT_MS, writeJson } from './http'

const encoder = new TextEncoder()

describe('getJson', () => {
  it('sends a relative GET with same-origin credentials and no Authorization header', async () => {
    let capturedPath = ''
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (input, init) => {
      capturedPath = String(input)
      capturedInit = init
      return new Response(JSON.stringify({ ok: true }), { status: 200 })
    }
    const data = await getJson<{ ok: boolean }>({ path: NODE_INFO_PATH, fetchImpl })
    expect(data).toEqual({ ok: true })
    expect(capturedPath).toBe('/api/v1/node/info')
    expect(capturedInit).toMatchObject({
      method: 'GET',
      redirect: 'error',
      credentials: 'same-origin',
      cache: 'no-store',
    })
    const headers = new Headers(capturedInit?.headers)
    expect(headers.get('Authorization')).toBeNull()
    expect(capturedInit?.body).toBeUndefined()
  })

  it('maps 401 onto the unauthorized failure kind', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'missing or invalid bearer token' } }), {
        status: 401,
      })
    await expect(getJson({ path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'unauthorized',
    })
  })

  it('maps 500 with the daemon error payload onto a server failure', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'internal_error', message: 'internal error' } }), { status: 500 })
    await expect(getJson({ path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: 'internal error',
    })
  })

  it('reports malformed JSON without displaying the response body', async () => {
    const fetchImpl: typeof fetch = async () => new Response('<html>'.repeat(5000), { status: 200 })
    const failure = (await getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)) as {
      kind: string
      message: string
    }
    expect(failure.kind).toBe('malformed')
    expect(failure.message.length).toBeLessThanOrEqual(280)
    expect(failure.message).not.toContain('<html>')
    expect(failure.message).toContain('JSON node snapshot')
  })

  it('maps fetch TypeErrors onto network failures', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new TypeError('Failed to fetch')
    }
    await expect(getJson({ path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'network',
    })
  })

  it('retains the known HTTP 500 status when the error body read fails outright', async () => {
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":{"code":"internal_'))
        // The read cause itself carries a credential: it must be redacted.
        controller.error(new TypeError('body stream failed for Bearer tok'))
      },
    })
    const fetchImpl: typeof fetch = async () =>
      new Response(stream, { status: 500, headers: { 'content-type': 'application/json' } })
    const failure = (await getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)) as ApiFailure
    // The trusted status and the redacted read cause survive; the partial
    // body never surfaces.
    expect(failure).toMatchObject({ kind: 'server', status: 500 })
    if (failure.kind !== 'server') return expect.fail()
    expect(failure.message).toContain('body stream failed')
    expect(failure.message).toContain('***')
    expect(failure.message).not.toContain('Bearer tok')
    expect(failure.message).not.toContain('internal_')
    const userMessage = describeControlFailure(
      'Read node status',
      failure,
      'Check that the daemon is running and retry. Retry later if the error persists.',
    )
    expect(userMessage).toContain('HTTP 500')
    expect(userMessage).not.toContain('\n')
    expect(userMessage.length).toBeLessThanOrEqual(280)
  })

  it('keeps a 401 terminal with its read cause when its error body cannot be read', async () => {
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":'))
        controller.error(new TypeError('body stream failed'))
      },
    })
    const fetchImpl: typeof fetch = async () =>
      new Response(stream, { status: 401, headers: { 'content-type': 'application/json' } })
    const failure = (await getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)) as ApiFailure
    expect(failure).toMatchObject({ kind: 'unauthorized', status: 401 })
    if (failure.kind !== 'unauthorized') return expect.fail()
    expect(failure.message).toContain('body stream failed')
    expect(describeSessionFailure(failure)).toContain('Sign in again')
  })

  it('propagates abort instead of masking it as a network failure', async () => {
    const controller = new AbortController()
    const fetchImpl: typeof fetch = async () => {
      controller.abort()
      throw new DOMException('The user aborted a request.', 'AbortError')
    }
    await expect(getJson({ path: NODE_INFO_PATH, fetchImpl, signal: controller.signal })).rejects.toMatchObject({
      name: 'AbortError',
    })
  })
})

describe('getJson deadline', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('fails with a bounded network timeout when response headers hang', async () => {
    vi.useFakeTimers()
    let aborts = 0
    // The request stays pending until the deadline aborts it.
    const fetchImpl: typeof fetch = (_input, init) =>
      new Promise<Response>((_resolve, reject) => {
        const signal = init?.signal
        signal?.addEventListener('abort', () => {
          aborts += 1
          reject(signal.reason)
        })
      })
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS)
    const failure = (await settled) as ApiFailure
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    // Safe, actionable, single-line: points at retrying, leaks nothing.
    expect(failure.cause).toBe('timed out after 10s (request deadline)')
    const userMessage = describeControlFailure(
      'Read node status',
      failure,
      'Check that the daemon is running and retry. Retry later if the error persists.',
    )
    expect(userMessage).toContain('Read node status failed')
    expect(userMessage).toContain('daemon is running')
    expect(userMessage).not.toContain('\n')
    // The deadline aborted the in-flight request and left no timers behind.
    expect(aborts).toBe(1)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('fails with the same deadline when the response body stalls', async () => {
    vi.useFakeTimers()
    // Headers arrive but the body never completes: one overall budget
    // covers both phases.
    const fetchImpl: typeof fetch = async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode('{"ok":'))
            // Never closes.
          },
        }),
        { status: 200 },
      )
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS)
    const failure = (await settled) as ApiFailure
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).toBe('timed out after 10s (request deadline)')
    expect(vi.getTimerCount()).toBe(0)
  })

  it('keeps caller abort above the deadline and leaves no timers behind', async () => {
    vi.useFakeTimers()
    const controller = new AbortController()
    const fetchImpl: typeof fetch = () => new Promise<Response>(() => {})
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl, signal: controller.signal }).catch(
      (error: unknown) => error,
    )
    await vi.advanceTimersByTimeAsync(1000)
    controller.abort()
    const cause = (await settled) as DOMException
    // The caller's abort reason wins; the deadline never masks it.
    expect(cause.name).toBe('AbortError')
    expect(vi.getTimerCount()).toBe(0)
    // Advancing past the original deadline must not fire anything late.
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS * 2)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('propagates caller abort during a stalled body read', async () => {
    vi.useFakeTimers()
    const controller = new AbortController()
    const fetchImpl: typeof fetch = async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(controller2) {
            controller2.enqueue(encoder.encode('{"ok":'))
          },
        }),
        { status: 200 },
      )
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl, signal: controller.signal }).catch(
      (error: unknown) => error,
    )
    await vi.advanceTimersByTimeAsync(1)
    controller.abort()
    const cause = (await settled) as DOMException
    expect(cause.name).toBe('AbortError')
    expect(vi.getTimerCount()).toBe(0)
  })

  it('does not issue a node GET when the caller signal is already aborted', async () => {
    const controller = new AbortController()
    controller.abort()
    let calls = 0
    const fetchImpl: typeof fetch = () => {
      calls += 1
      return Promise.resolve(new Response('{}', { status: 200 }))
    }
    await expect(getJson({ path: NODE_INFO_PATH, fetchImpl, signal: controller.signal })).rejects.toMatchObject({
      name: 'AbortError',
    })
    expect(calls).toBe(0)
  })

  it('cancels a node response body that resolves after the caller aborted', async () => {
    vi.useFakeTimers()
    const controller = new AbortController()
    let cancelled = false
    let release: ((response: Response) => void) | undefined
    const fetchImpl: typeof fetch = () =>
      new Promise<Response>((resolve) => {
        release = resolve
      })
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl, signal: controller.signal }).catch(
      (error: unknown) => error,
    )
    await vi.advanceTimersByTimeAsync(1)
    controller.abort()
    release?.(
      new Response(
        new ReadableStream<Uint8Array>({
          cancel() {
            cancelled = true
          },
        }),
        { status: 200 },
      ),
    )
    await vi.advanceTimersByTimeAsync(1)
    const cause = (await settled) as DOMException
    expect(cause.name).toBe('AbortError')
    // The late loser of the race must not leak an open body.
    expect(cancelled).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('disposes the deadline once a healthy response completes', async () => {
    vi.useFakeTimers()
    const fetchImpl: typeof fetch = async () => new Response('{"ok":true}', { status: 200 })
    const data = await getJson<{ ok: boolean }>({ path: NODE_INFO_PATH, fetchImpl })
    expect(data).toEqual({ ok: true })
    expect(vi.getTimerCount()).toBe(0)
    // No late deadline firing after success.
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS * 2)
    expect(vi.getTimerCount()).toBe(0)
  })

  it('retains the known status when an error body hits the request deadline', async () => {
    vi.useFakeTimers()
    // Status 500 arrives, the body never completes: the status line is kept
    // with the deadline read cause.
    const fetchImpl: typeof fetch = async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode('{"error":{"code":"internal_'))
          },
        }),
        { status: 500, headers: { 'content-type': 'application/json' } },
      )
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS)
    const failure = (await settled) as ApiFailure
    expect(failure).toMatchObject({ kind: 'server', status: 500 })
    if (failure.kind !== 'server') return expect.fail()
    expect(failure.message).toContain('deadline exceeded after 10s')
    const userMessage = describeControlFailure(
      'Read node status',
      failure,
      'Check that the daemon is running and retry. Retry later if the error persists.',
    )
    expect(userMessage).toContain('HTTP 500')
    expect(userMessage).toContain('Retry')
    expect(userMessage).not.toContain('\n')
    expect(vi.getTimerCount()).toBe(0)
  })

  it('keeps a stalled 401 body terminal with the known status and deadline cause', async () => {
    vi.useFakeTimers()
    const fetchImpl: typeof fetch = async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode('{"error":'))
          },
        }),
        { status: 401, headers: { 'content-type': 'application/json' } },
      )
    const settled = getJson({ path: NODE_INFO_PATH, fetchImpl }).catch((error: unknown) => error)
    await vi.advanceTimersByTimeAsync(NODE_INFO_TIMEOUT_MS)
    const failure = (await settled) as ApiFailure
    // The known status stays terminal despite the spent body deadline.
    expect(failure).toMatchObject({ kind: 'unauthorized', status: 401 })
    if (failure.kind !== 'unauthorized') return expect.fail()
    expect(failure.message).toContain('deadline exceeded after 10s')
    const userMessage = describeSessionFailure(failure)
    expect(userMessage).toContain('HTTP 401')
    expect(userMessage).toContain('Sign in again')
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('daemonAcceptHeaders', () => {
  it('carries the stable Accept preference and never an Authorization header', () => {
    const headers = daemonAcceptHeaders()
    expect(headers).toEqual({ Accept: 'application/json, text/event-stream;q=0.9, */*;q=0.5' })
    expect(new Headers(headers).get('Authorization')).toBeNull()
  })
})

describe('auth response transport', () => {
  it('treats an empty 204 as a successful body-less response', async () => {
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (_input, init) => {
      capturedInit = init
      return new Response(undefined, { status: 204 })
    }
    const response = await writeJson<undefined>({
      method: 'POST',
      path: '/api/v1/auth/logout',
      noContent: true,
      fetchImpl,
    })
    expect(response).toMatchObject({ data: undefined, status: 204 })
    expect(capturedInit).toMatchObject({ method: 'POST', credentials: 'same-origin' })
    const headers = new Headers(capturedInit?.headers)
    expect(headers.get('Authorization')).toBeNull()
    expect(headers.get('Idempotency-Key')).toMatch(/^[\da-f-]{32,36}$/)
  })

  it('surfaces an integer Retry-After header on a rate-limited failure', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'rate_limited', message: 'too many attempts' } }), {
        status: 429,
        headers: { 'Retry-After': '7' },
      })
    await expect(getJson({ path: '/api/v1/auth/status', fetchImpl })).rejects.toMatchObject({
      kind: 'server',
      status: 429,
      code: 'rate_limited',
      retryAfterSeconds: 7,
    })
  })

  it('ignores a non-integer (HTTP-date) Retry-After header', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'rate_limited', message: 'too many attempts' } }), {
        status: 429,
        headers: { 'Retry-After': 'Wed, 21 Oct 2026 07:28:00 GMT' },
      })
    const failure = (await getJson({ path: '/api/v1/auth/status', fetchImpl }).catch(
      (error: unknown) => error,
    )) as ApiFailure
    expect(failure).toMatchObject({ kind: 'server', status: 429 })
    expect('retryAfterSeconds' in failure).toBe(false)
  })
})

describe('optional secrets redaction', () => {
  it('redacts every supplied secret from network causes without sending them', async () => {
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (_input, init) => {
      capturedInit = init
      throw new TypeError('login failed for admin and hunter2 over the wire')
    }
    const failure = (await getJson({
      path: '/api/v1/auth/login',
      fetchImpl,
      secrets: ['admin', 'hunter2'],
    }).catch((error: unknown) => error)) as ApiFailure
    expect(failure.kind).toBe('network')
    if (failure.kind !== 'network') return expect.fail()
    expect(failure.cause).toContain('***')
    expect(failure.cause).not.toContain('admin')
    expect(failure.cause).not.toContain('hunter2')
    // The secrets never reach the request itself.
    expect(JSON.stringify(capturedInit)).not.toContain('hunter2')
  })

  it('redacts every supplied secret from daemon error payloads', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'invalid_credentials', message: 'rejected admin / hunter2' } }), {
        status: 401,
      })
    const failure = (await getJson({
      path: '/api/v1/auth/login',
      fetchImpl,
      secrets: ['admin', 'hunter2'],
    }).catch((error: unknown) => error)) as ApiFailure
    expect(failure).toMatchObject({ kind: 'unauthorized', code: 'invalid_credentials' })
    if (failure.kind !== 'unauthorized') return expect.fail()
    expect(failure.message).toContain('*** / ***')
    expect(failure.message).not.toContain('admin')
    expect(failure.message).not.toContain('hunter2')
  })
})

describe('write idempotency options', () => {
  it('sends a supplied key and serialized bytes while ordinary writes keep generated keys', async () => {
    const fetchImpl = vi.fn<typeof fetch>().mockImplementation(async () => Response.json({ ok: true }))
    const path = '/api/v1/maintenance/issues'
    const serializedBody = '{ "target_scope": "src" }\n'
    await writeJson({ path, method: 'POST', idempotencyKey: 'stable-key', serializedBody, fetchImpl })
    await writeJson({ path, method: 'POST', body: { target_scope: 'src' }, fetchImpl })
    await writeJson({ path, method: 'POST', body: { target_scope: 'src' }, fetchImpl })
    const requests = fetchImpl.mock.calls.map(([, init]) => ({
      body: init?.body,
      key: new Headers(init?.headers).get('Idempotency-Key'),
    }))
    expect(requests[0]).toEqual({ body: serializedBody, key: 'stable-key' })
    expect(requests[1]).toEqual({ body: '{"target_scope":"src"}', key: expect.any(String) })
    expect(new Set(requests.map(({ key }) => key)).size).toBe(3)
  })

  it('generates valid unpredictable keys when HTTP exposes getRandomValues without randomUUID', async () => {
    const getRandomValues = crypto.getRandomValues.bind(crypto)
    vi.stubGlobal('crypto', { getRandomValues })
    try {
      const fetchImpl = vi.fn<typeof fetch>().mockImplementation(async () => Response.json({ ok: true }))
      const options = { path: '/api/v1/control', method: 'POST' as const, fetchImpl }
      await writeJson(options)
      await writeJson(options)
      const keys = fetchImpl.mock.calls.map(([, init]) => new Headers(init?.headers).get('Idempotency-Key'))
      expect(keys).toEqual([expect.stringMatching(/^[a-f0-9]{32}$/), expect.stringMatching(/^[a-f0-9]{32}$/)])
      expect(keys[0]).not.toBe(keys[1])
    } finally {
      vi.unstubAllGlobals()
    }
  })
})
