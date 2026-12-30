import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  BASE_IDENTITY_IDS,
  clearProjectDefaultModel,
  createSnippet,
  deleteGlobalIdentity,
  getSnippetReferences,
  isBaseIdentityID,
  listProjectIdentities,
  previewIdentity,
  setProjectDefaultModel,
  setProjectOverlay,
  updateGlobalIdentity,
} from './team'
import { ApiError } from './client'
import type { IdentityPreviewResponse } from './team'

// #1087 contract check: the typed team API module targets only the real
// Server routes (identity_http.go, snippets_http.go) with the correct
// method, path (URL-encoded) and JSON body, and parses the wire shapes.

afterEach(() => {
  vi.unstubAllGlobals()
})

function ok(body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })
}

describe('team API contracts', () => {
  it('builds encoded paths and uses the real verbs', async () => {
    const calls: Array<{ path: string; init: RequestInit }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        calls.push({ path, init: init ?? {} })
        return ok({ ok: true, id: 'x' })
      }),
    )
    await deleteGlobalIdentity('my id')
    await updateGlobalIdentity('lead', { id: 'lead', name: 'L', role: 'lead', tools: null })
    await setProjectOverlay('proj/1', 'worker', { mode: 'append', tools: null })
    await listProjectIdentities('proj/1')
    await createSnippet({ id: 's1', name: 'n', body: 'b' })
    await getSnippetReferences('s1')

    expect(calls.map((c) => [c.init.method ?? 'GET', c.path])).toEqual([
      ['DELETE', '/api/identities/my%20id'],
      ['PUT', '/api/identities/lead'],
      ['PUT', '/api/projects/proj%2F1/identities/worker/overlay'],
      ['GET', '/api/projects/proj%2F1/identities'],
      ['POST', '/api/snippets'],
      ['GET', '/api/snippets/s1/references'],
    ])
    // PUT bodies are JSON with no-store semantics.
    expect(calls[1].init.body).toBe(JSON.stringify({ id: 'lead', name: 'L', role: 'lead', tools: null }))
    expect(calls[1].init.cache).toBe('no-store')
  })

  it('posts preview requests to the assemble-only endpoint', async () => {
    const resp: IdentityPreviewResponse = {
      id: 'worker',
      role: 'worker',
      enabled: true,
      tools: null,
      segments: [{ kind: 'base', body: 'L1' }],
    }
    const fetchMock = vi.fn(async () => ok(resp))
    vi.stubGlobal('fetch', fetchMock)
    const data = await previewIdentity({ project: 'demo', id: 'worker' })
    expect(data.segments[0].kind).toBe('base')
    const [, init] = fetchMock.mock.calls[0] as unknown as [string, RequestInit]
    expect(init.method).toBe('POST')
    expect(init.body).toBe(JSON.stringify({ project: 'demo', id: 'worker' }))
  })

  it('writes and clears the project fallback tier through the real #1082 routes', async () => {
    const calls: Array<{ path: string; init: RequestInit }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        calls.push({ path, init: init ?? {} })
        return ok({ ok: true, matched_runners: ['runner-a'] })
      }),
    )
    await setProjectDefaultModel('proj/1', { cli: 'codex', model: 'gpt-x' })
    await clearProjectDefaultModel('proj/1')
    expect(calls.map((c) => [c.init.method ?? 'GET', c.path])).toEqual([
      ['PUT', '/api/models/config/project/proj%2F1'],
      ['DELETE', '/api/models/config/project/proj%2F1'],
    ])
    expect(calls[0].init.body).toBe(JSON.stringify({ model: { cli: 'codex', model: 'gpt-x' } }))
    expect(calls[0].init.headers).toMatchObject({ 'Content-Type': 'application/json' })
  })

  it('preserves 422 capability diagnostics on the project fallback write', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        new Response(
          JSON.stringify({
            error: '项目 demo 没有满足全部必需身份模型的在线 Runner（worker→codex/missing）',
            runners: [{ runner: 'runner-a', state: 'unavailable', reason: '身份 worker：缺少模型 missing' }],
          }),
          { status: 422, headers: { 'Content-Type': 'application/json' } },
        ),
      ),
    )
    try {
      await setProjectDefaultModel('demo', { cli: 'codex', model: 'missing' })
      throw new Error('expected rejection')
    } catch (err) {
      expect(err).toBeInstanceOf(ApiError)
      const apiErr = err as ApiError
      expect(apiErr.status).toBe(422)
      expect(apiErr.capability?.runners[0].reason).toContain('缺少模型 missing')
      expect(apiErr.capability?.error).toContain('worker→codex/missing')
    }
  })

  it('keeps the three base identity IDs and their single-scope check', () => {
    expect(BASE_IDENTITY_IDS).toEqual(['lead', 'worker', 'reviewer'])
    expect(isBaseIdentityID('worker')).toBe(true)
    expect(isBaseIdentityID('custom-1')).toBe(false)
  })
})
