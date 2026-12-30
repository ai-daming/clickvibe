import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError, apiDelete, apiPut } from './client'

// Issue #1082/#1088: opt-in management writes carry bounded structured error
// detail (422 capability diagnostics / invalid-path cause) while default
// reads keep their never-read-the-error-body contract.

afterEach(() => {
  vi.unstubAllGlobals()
})

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json; charset=utf-8' },
  })
}

async function catchApiError(p: Promise<unknown>): Promise<ApiError> {
  try {
    await p
  } catch (err) {
    if (err instanceof ApiError) return err
    throw err
  }
  throw new Error('expected ApiError')
}

describe('management write client #1082', () => {
  it('sends PUT/DELETE with JSON content type and no-store', async () => {
    const calls: Array<{ path: string; init?: RequestInit }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        calls.push({ path, init })
        return json({ ok: true, matched_runners: ['r1'] })
      }),
    )
    await expect(apiPut('/api/models/config/global', { model: { cli: 'codex', model: 'gpt-x' } })).resolves.toEqual({
      ok: true,
      matched_runners: ['r1'],
    })
    await expect(apiDelete('/api/models/config/global', true)).resolves.toBeTruthy()
    expect(calls[0].path).toBe('/api/models/config/global')
    expect(calls[0].init?.method).toBe('PUT')
    expect(calls[0].init?.cache).toBe('no-store')
    expect((calls[0].init?.headers as Record<string, string>)['Content-Type']).toBe('application/json')
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({ model: { cli: 'codex', model: 'gpt-x' } })
    expect(calls[1].init?.method).toBe('DELETE')
    expect(JSON.parse(String(calls[1].init?.body))).toEqual({})
  })

  it('parses bounded 422 capability diagnostics and per-Runner issues', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        json(
          {
            error: '全局兜底模型没有可满足它的在线 Runner',
            runners: [
              { runner: 'r1', state: 'unavailable', reason: '缺少模型 gpt-x' },
              { runner: '', state: 'x', reason: 'dropped' },
            ],
          },
          422,
        ),
      ),
    )
    const err = await catchApiError(apiPut('/api/models/config/global', { model: {} }, true))
    expect(err.status).toBe(422)
    expect(err.message).toBe('请求失败（422）')
    expect(err.detail).toBe('全局兜底模型没有可满足它的在线 Runner')
    expect(err.runnerIssues).toEqual([
      { runner: 'r1', state: 'unavailable', reason: '缺少模型 gpt-x' },
    ])
  })

  it('surfaces an invalid-path 422 detail on DELETE/PUT while bounding output and keeping the tail cause', async () => {
    const long = '前缀'.repeat(300) + '尾部原因 invalid path: path-invalid'
    vi.stubGlobal('fetch', vi.fn(async () => json({ error: long }, 422)))
    const err = await catchApiError(apiDelete('/api/runners/paths/r1', true))
    expect(err.detail?.length).toBeLessThanOrEqual(1000)
    expect(err.detail).toContain('尾部原因 invalid path: path-invalid')
  })

  it('falls back to local wording when the error body is malformed or lacks valid fields', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":', { status: 422, headers: { 'Content-Type': 'application/json' } })))
    const malformed = await catchApiError(apiPut('/api/models/config/global', {}, true))
    expect(malformed.status).toBe(422)
    expect(malformed.detail).toBeUndefined()
    expect(malformed.message).toBe('请求失败（422）')

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => json({ error: 42, runners: [{ runner: 'r1', state: 1, reason: null }] }, 422)),
    )
    const invalid = await catchApiError(apiPut('/api/models/config/global', {}, true))
    expect(invalid.detail).toBeUndefined()
    expect(invalid.runnerIssues).toBeUndefined()
    expect(invalid.message).toBe('请求失败（422）')
  })
})
