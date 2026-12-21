import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, apiGet, apiPost } from './client'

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

  it('maps 500 to a readable error using the server redacted message', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw(JSON.stringify({ error: '服务暂时不可用' }), 500)),
    )
    const err = await expectApiError(apiGet('/api/logs'))
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(500)
    expect(err.message).toContain('服务暂时不可用')
    expect(err.message).not.toMatch(/token|secret|password/i)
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

  it('surfaces 405 with a readable message', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => raw(JSON.stringify({ error: '仅接受 GET' }), 405)),
    )
    const err = await expectApiError(apiPost('/api/logs/artifact/pin'))
    expect(err).toBeInstanceOf(ApiError)
    expect(err.status).toBe(405)
    expect(err.message).toContain('仅接受 GET')
  })
})
