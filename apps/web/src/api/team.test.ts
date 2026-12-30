import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  BASE_IDENTITY_IDS,
  createSnippet,
  deleteGlobalIdentity,
  getSnippetReferences,
  isBaseIdentityID,
  listProjectIdentities,
  previewIdentity,
  setProjectOverlay,
  updateGlobalIdentity,
} from './team'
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

  it('keeps the three base identity IDs and their single-scope check', () => {
    expect(BASE_IDENTITY_IDS).toEqual(['lead', 'worker', 'reviewer'])
    expect(isBaseIdentityID('worker')).toBe(true)
    expect(isBaseIdentityID('custom-1')).toBe(false)
  })
})
