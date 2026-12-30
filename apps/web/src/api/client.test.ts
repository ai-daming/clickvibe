import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, apiGet, apiPost, apiPut, apiTalk } from './client'

// The API client contract from #626: no-store requests, readable redacted
// errors on 401/500/network/timeout/non-JSON, never an uncaught exception.

afterEach(() => {
  vi.unstubAllGlobals()
})

// tsc narrows unknown rejections poorly; tests catch the rejection through
// this guard so every expectation also proves the rejection type.
async function expectApiError(p: Promise<unknown>): Promise<ApiError> {
  try {
    await p
  } catch (err) {
    if (err instanceof ApiError) return err
    throw err
  }
  throw new Error('expected the request to reject')
}

function ok(body: unknown, ct = 'application/json'): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': ct },
  })
}

function raw(body: string, status = 200, ct = 'application/json'): Response {
  return new Response(body, { status, headers: { 'Content-Type': ct } })
}

describe('apiGet', () => {
  it('parses JSON on 2xx and requests with cache no-store', async () => {
    let seenCache = ''
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      seenCache = String(init?.cache)
      expect(path).toBe('/api/projects')
      return ok({ projects: [] })
    })
    vi.stubGlobal('fetch', fetchMock)
    const data = await apiGet<{ projects: unknown[] }>('/api/projects')
    expect(data).toEqual({ projects: [] })
    expect(seenCache).toBe('no-store')
  })

  it('maps 401 to a readable, credential-free error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw(' unauthorized: bad cv_secret ', 401)),
    )
    const err = await expectApiError(apiGet('/api/projects'))
    expect(err.status).toBe(401)
    expect(err.message).toContain('登录状态已失效')
    // Raw server text that is not the redacted {error} contract never
    // reaches the UI.
    expect(err.message).not.toContain('cv_secret')
  })

  it('maps 500 to a local readable wording, ignoring any server message', async () => {
    // Even a contract-shaped {error} body is not trusted: the UI text comes
    // from the local status map only.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw(JSON.stringify({ error: '服务暂时不可用' }), 500)),
    )
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(500)
    expect(err.message).toContain('内部错误')
    expect(err.message).not.toContain('服务暂时不可用')
  })

  it('never echoes credentials from a 401 body with mock credentials', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        raw(
          JSON.stringify({
            error: 'invalid credentials: cv_admin_password=hunter2, CV_SERVER_TOKEN=tok_9f8e',
          }),
          401,
        ),
      ),
    )
    const err = await expectApiError(apiGet('/api/projects'))
    expect(err.status).toBe(401)
    expect(err.message).toBe('登录状态已失效，请重新认证后再试')
    expect(err.message).not.toMatch(/hunter2|tok_9f8e|credentials/i)
  })

  it('never echoes internals from a 500 body with mock credentials', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        raw(
          JSON.stringify({
            error: '/usr/local/bin/clickvibe-server: CV_INTAKE_TOKEN=intk_4c2d leaked at http.go:123',
          }),
          500,
        ),
      ),
    )
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err.status).toBe(500)
    expect(err.message).toBe('服务出现内部错误，请稍后重试')
    expect(err.message).not.toMatch(/intk_4c2d|clickvibe-server|http\.go/i)
  })

  it('falls back to a generic wording on a non-JSON error body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw('Internal Server Error', 500, 'text/plain')),
    )
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(500)
    expect(err.message).toContain('内部错误')
  })

  it('wraps network failures as a readable error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new TypeError('Failed to fetch')
      }),
    )
    const err = await expectApiError(apiGet('/api/items'))
    expect(err.status).toBe(0)
    expect(err.message).toContain('网络异常')
  })

  it('wraps timeouts as a readable error', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new DOMException('The operation timed out.', 'TimeoutError')
      }),
    )
    const err = await expectApiError(apiGet('/api/items'))
    expect(err.status).toBe(0)
    expect(err.message).toContain('请求超时')
  })

  it('rejects non-JSON success responses instead of crashing', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw('<html>oops</html>', 200, 'text/html')),
    )
    const err = await expectApiError(apiGet('/api/posts'))
    expect(err.message).toContain('无法解析')
  })

  it('rejects truncated JSON bodies with a readable error', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => raw('{"events":')))
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err.message).toContain('无法解析')
  })

  it('reports a timeout during the JSON body phase as a timeout, not a parse failure', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('{"partial":', {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          }),
      ),
    )
    // Simulate the abort signal firing mid-body: res.json() rejects with
    // TimeoutError instead of a parse error.
    const realJson = Response.prototype.json
    vi.spyOn(Response.prototype, 'json').mockImplementation(async function (
      this: Response,
    ) {
      await realJson.call(this).catch(() => {})
      throw new DOMException('The operation timed out.', 'TimeoutError')
    })
    try {
      const err = await expectApiError(apiGet('/api/logs'))
      expect(err.status).toBe(0)
      expect(err.message).toContain('请求超时')
    } finally {
      vi.restoreAllMocks()
    }
  })

  it('returns the local non-2xx error immediately without awaiting the error body', async () => {
    // Regression: apiFetch used to await res.text() on every non-2xx, so an
    // error body whose text() never settles delayed an already-known HTTP
    // failure forever. The local wording must come back at once and the
    // body must be cancelled without being awaited.
    let cancelled = false
    const hangingBody = {
      cancel: () => {
        cancelled = true
        return Promise.resolve()
      },
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 500,
        headers: new Headers(),
        body: hangingBody,
        text: () => new Promise<string>(() => {}),
      }) as unknown as Response),
    )
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err.status).toBe(500)
    expect(err.message).toBe('服务出现内部错误，请稍后重试')
    expect(cancelled).toBe(true)
  })

  it('classifies the applying 409 from the header alone while the error body hangs', async () => {
    // The applying-body refusal must stay classifiable even when the body
    // read can never finish: the bounded phase token travels in the header.
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 409,
        headers: new Headers({ 'X-Error-Phase': 'body-applying' }),
        body: { cancel: () => Promise.resolve() },
        text: () => new Promise<string>(() => {}),
      }) as unknown as Response),
    )
    const err = await expectApiError(apiPost('/api/issues/body', {}))
    expect(err.status).toBe(409)
    expect(err.phase).toBe('body-applying')
    expect(err.message).toBe('请求失败（409）')
  })

  it('ignores a malformed header phase and an obsolete 409 stays status-only', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 409,
        headers: new Headers({ 'X-Error-Phase': 'Already Written; extra prose' }),
        body: { cancel: () => Promise.resolve() },
        text: () => '',
      }) as unknown as Response),
    )
    const err = await expectApiError(apiPost('/api/issues/body', {}))
    expect(err.status).toBe(409)
    expect(err.phase).toBeUndefined()
  })
})

describe('422 capability-gate diagnostics', () => {
  it('parses only the documented error/runners fields from a 422 JSON body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        raw(
          JSON.stringify({
            error: '项目 demo 没有满足全部必需身份模型的在线 Runner（worker→codex/missing）',
            runners: [
              {
                runner: 'runner-a',
                state: 'unavailable',
                reason: '身份 worker：缺少模型 missing',
                secret: 'must not leak',
              },
            ],
            extra: 'must not leak either',
          }),
          422,
        ),
      ),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', { model: { cli: 'codex', model: 'missing' } }, true))
    expect(err.status).toBe(422)
    expect(err.message).toBe('请求失败（422）')
    expect(err.capability).toEqual({
      error: '项目 demo 没有满足全部必需身份模型的在线 Runner（worker→codex/missing）',
      runners: [{ runner: 'runner-a', state: 'unavailable', reason: '身份 worker：缺少模型 missing' }],
    })
    expect(JSON.stringify(err.capability)).not.toContain('must not leak')
  })

  it('accepts a null runners list and normalizes diagnostics to bounded single-line text', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        raw(
          JSON.stringify({
            error: '全局兜底模型没有可满足它的在线 Runner\n第二行 ' + 'x'.repeat(1500),
            runners: null,
          }),
          422,
        ),
      ),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', { model: { cli: 'codex' } }, true))
    expect(err.capability?.runners).toEqual([])
    expect(err.capability?.error).not.toContain('\n')
    expect(err.capability?.error.length).toBeLessThanOrEqual(1000)
  })

  it('falls back to the local 422 wording when the body is malformed or not JSON', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw('{broken', 422)),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    expect(err.status).toBe(422)
    expect(err.message).toBe('请求失败（422）')
    expect(err.capability).toBeUndefined()

    let cancelled = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'text/plain' }),
        body: {
          cancel: () => {
            cancelled = true
            return Promise.resolve()
          },
        },
      }) as unknown as Response),
    )
    const err2 = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    expect(err2.capability).toBeUndefined()
    expect(err2.message).toBe('请求失败（422）')
    expect(cancelled).toBe(true)
  })

  it('bounds a real streaming 422 body: crossing the limit across chunks cancels without waiting for the rest', async () => {
    // A genuine ReadableStream: the limit is crossed across two chunks, and
    // the stream never completes afterwards. The ApiError must still settle
    // (proving the read did not await further chunks) and the stream must
    // have been cancelled.
    let cancelled = false
    const encoder = new TextEncoder()
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":"' + 'x'.repeat(40 * 1024)))
        controller.enqueue(encoder.encode('x'.repeat(40 * 1024)))
        // Total > 64 KiB now; nothing more is ever enqueued or closed.
      },
      cancel() {
        cancelled = true
      },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        body: stream,
      }) as unknown as Response),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    expect(err.status).toBe(422)
    expect(err.capability).toBeUndefined()
    expect(err.message).toBe('请求失败（422）')
    expect(cancelled).toBe(true)
  })

  it('assembles a valid streaming 422 body that arrives across chunks', async () => {
    const encoder = new TextEncoder()
    const chunks = [
      encoder.encode('{"error":"gate refused","run'),
      encoder.encode('ners":[{"runner":"r","state":"unavaila'),
      encoder.encode('ble","reason":"missing"}]}'),
    ]
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const c of chunks) controller.enqueue(c)
        controller.close()
      },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        body: stream,
      }) as unknown as Response),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    expect(err.capability).toEqual({
      error: 'gate refused',
      runners: [{ runner: 'r', state: 'unavailable', reason: 'missing' }],
    })
  })

  it('rejects payloads that do not match the strict {error, runners} shape', async () => {
    const shapes: unknown[] = [
      { error: 'refused', runners: 'runner-a' }, // runners must be null or an array
      { error: 'refused' }, // runners field missing
      { runners: null }, // error missing
      { error: '', runners: null }, // empty error
      { message: 'refused', runners: null }, // legacy field name
    ]
    for (const body of shapes) {
      let cancelled = false
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => ({
          ok: false,
          status: 422,
          headers: new Headers({ 'Content-Type': 'application/json' }),
          json: () => Promise.resolve(body),
          body: {
            cancel: () => {
              cancelled = true
              return Promise.resolve()
            },
          },
        }) as unknown as Response),
      )
      const err = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
      expect(err.capability, JSON.stringify(body)).toBeUndefined()
      // An unrecognized 422 still cancels its body immediately.
      expect(cancelled as boolean).toBe(true)
    }
  })

  it('never reads the body of a 422 from a non-capability endpoint', async () => {
    let readJson = false
    let cancelled = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        json: () => {
          readJson = true
          return Promise.resolve({ error: 'diagnostic', runners: null })
        },
        body: {
          cancel: () => {
            cancelled = true
            return Promise.resolve()
          },
        },
      }) as unknown as Response),
    )
    // Same status, but the caller did not opt in (e.g. a snippet write or
    // an older route): the generic immediate-cancel contract holds.
    const err = await expectApiError(apiPut('/api/snippets/s1', {}))
    expect(err.status).toBe(422)
    expect(err.capability).toBeUndefined()
    expect(readJson).toBe(false)
    expect(cancelled).toBe(true)
  })

  it('survives a 422 whose streaming body never completes or rejects', async () => {
    // A real stream that never enqueues or closes: the bounded read stays
    // pending (the request timeout remains the only bound on it) instead of
    // crashing, and a stream that rejects falls back to the local 422
    // wording.
    const hang = new ReadableStream<Uint8Array>({ start() {} })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        body: hang,
      }) as unknown as Response),
    )
    const pending = expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    let settled = false
    pending.then(() => { settled = true }, () => { settled = true })
    await new Promise((r) => setTimeout(r, 20))
    expect(settled).toBe(false)

    // A rejecting body read: falls back to the local 422 wording.
    const broken = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.error(new Error('stream aborted'))
      },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 422,
        headers: new Headers({ 'Content-Type': 'application/json' }),
        body: broken,
      }) as unknown as Response),
    )
    const err = await expectApiError(apiPut('/api/models/config/project/demo', {}, true))
    expect(err.status).toBe(422)
    expect(err.capability).toBeUndefined()
  })
})

describe('apiPost', () => {
  it('posts JSON with the same no-store contract', async () => {
    const fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
      expect(init?.method).toBe('POST')
      expect(init?.cache).toBe('no-store')
      expect(init?.headers).toMatchObject({ 'Content-Type': 'application/json' })
      return ok({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    await expect(apiPost('/api/actions', { action: 'x' })).resolves.toEqual({ ok: true })
  })

  it('surfaces 405 with a local readable message', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw(JSON.stringify({ error: '仅接受 GET' }), 405)),
    )
    const err = await expectApiError(apiPost('/api/logs/artifact/pin'))
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(405)
    expect(err.message).toBe('请求方式不被允许')
  })
})

// #731: the request must stay bounded even when AbortSignal.timeout is
// missing (old Safari-style engines). The AbortController fallback keeps
// timeouts distinguishable from network failures and clears its timer
// once the response body has been read.
describe('bounded requests without AbortSignal.timeout', () => {
  function removeNativeTimeout(): () => void {
    const owner = AbortSignal as unknown as { timeout?: unknown }
    const original = owner.timeout
    delete owner.timeout
    return () => {
      owner.timeout = original
    }
  }

  it('falls back to AbortController: the request still carries a signal and times out readably', async () => {
    const restore = removeNativeTimeout()
    vi.useFakeTimers()
    vi.stubGlobal(
      'fetch',
      vi.fn(
        (_path: string, init?: RequestInit) =>
          new Promise<Response>((_, reject) => {
            init?.signal?.addEventListener('abort', () =>
              reject(new DOMException('The operation timed out.', 'TimeoutError')),
            )
          }),
      ),
    )
    try {
      const pending = apiGet('/api/items')
      const assertion = expect(pending).rejects.toMatchObject({
        message: expect.stringContaining('请求超时'),
        status: 0,
      })
      await vi.advanceTimersByTimeAsync(30_000)
      await assertion
      expect(vi.mocked(fetch).mock.calls[0]?.[1]?.signal).toBeInstanceOf(AbortSignal)
    } finally {
      vi.useRealTimers()
      restore()
      vi.unstubAllGlobals()
    }
  })

  it('keeps discussions alive past 30s but bounds both discussions and issue comments', async () => {
    const restore = removeNativeTimeout()
    vi.useFakeTimers()
    const fetchMock = vi.fn((_path: string, init?: RequestInit) =>
      new Promise<Response>((_, reject) => {
        init?.signal?.addEventListener('abort', () => reject(init.signal?.reason))
      }),
    )
    vi.stubGlobal('fetch', fetchMock)
    try {
      const file = new File(['png'], 'image.png', { type: 'image/png' })
      const discussion = expect(apiTalk({ conversation_id: 'c6' }, [file], 790_000))
        .rejects.toMatchObject({ message: expect.stringContaining('请求超时') })
      const comment = expect(apiTalk({ issue: '42' }, [file], 790_000))
        .rejects.toMatchObject({ message: expect.stringContaining('请求超时') })
      await vi.advanceTimersByTimeAsync(30_000)
      expect(fetchMock.mock.calls[1][1]?.signal?.aborted).toBe(true)
      await comment
      await vi.advanceTimersByTimeAsync(760_000)
      expect(fetchMock.mock.calls[0][1]?.signal?.aborted).toBe(false)
      await vi.runAllTimersAsync()
      await discussion
      expect(fetchMock).toHaveBeenCalledTimes(2)
      expect(vi.getTimerCount()).toBe(0)
    } finally {
      vi.useRealTimers()
      restore()
    }
  })

  it('clears the fallback timer once the response body has been read', async () => {
    const restore = removeNativeTimeout()
    vi.useFakeTimers()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ok({ projects: [] })),
    )
    try {
      await expect(apiGet('/api/projects')).resolves.toEqual({ projects: [] })
      expect(vi.getTimerCount()).toBe(0)
      // No late abort can fire after completion.
      await vi.advanceTimersByTimeAsync(60_000)
    } finally {
      vi.useRealTimers()
      restore()
      vi.unstubAllGlobals()
    }
  })

  it('keeps a real network failure distinct from a timeout on the fallback path', async () => {
    const restore = removeNativeTimeout()
    vi.stubGlobal('fetch', vi.fn(async () => {
      throw new TypeError('Failed to fetch')
    }))
    try {
      const err = await expectApiError(apiGet('/api/items'))
      expect(err.status).toBe(0)
      expect(err.message).toContain('网络异常')
      expect(err.message).not.toContain('超时')
    } finally {
      restore()
      vi.unstubAllGlobals()
    }
  })
})
