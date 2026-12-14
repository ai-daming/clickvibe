import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  MATERIAL_UPLOAD_TIMEOUT_MS,
  materialUploadTargetKey,
  probeMaterialUpload,
  probeRestoredMaterials,
  resumeMaterialUpload,
} from './intake-materials'

const material = {
  id: 'mat_1',
  name: 'a.png',
  content_type: 'image/png',
  size: 4,
  sha256: 'abc',
  state: 'received',
  created_at: 1700000000,
}

function json(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } })
}

function notFound() {
  return new Response(JSON.stringify({ error: { code: 'not_found', message: 'missing' } }), {
    status: 404,
    headers: { 'content-type': 'application/json' },
  })
}

function stubFetch(...responses: Response[]) {
  const fetch = vi.fn<(path: string, init: RequestInit) => Promise<Response>>()
  for (const response of responses) fetch.mockResolvedValueOnce(response)
  vi.stubGlobal('fetch', fetch)
  return fetch
}

const draftUpload = {
  repo: 'acme/app',
  createKey: 'k1',
  operationId: 'op1',
  name: 'a.png',
  contentType: 'image/png',
  data: new Uint8Array([1, 2, 3, 4]),
}

afterEach(() => vi.unstubAllGlobals())

describe('material upload orchestration', () => {
  it('passes a bounded timeout signal to uploads so a hung fetch cannot pend forever', async () => {
    const fetch = stubFetch(notFound(), json(material))
    await resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload)
    const [, postInit] = fetch.mock.calls[1]!
    expect(postInit.signal).toBeInstanceOf(AbortSignal)
    expect((postInit.signal as AbortSignal).reason).toBeUndefined()
  })

  it('bounds the material upload deadline to an explicit constant', () => {
    expect(MATERIAL_UPLOAD_TIMEOUT_MS).toBeGreaterThan(0)
    expect(MATERIAL_UPLOAD_TIMEOUT_MS).toBeLessThanOrEqual(120_000)
  })

  it('probes a restored file read-only: hit restores received without any POST', async () => {
    const fetch = stubFetch(json(material))
    const result = await probeMaterialUpload(
      { kind: 'draft', repo: 'acme/app', createKey: 'k1' },
      { fileId: 'f1', operationId: 'op1' },
    )
    expect(result).toEqual({ fileId: 'f1', status: 'received', material: { ...material } })
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intake-materials?create_key=k1&operation_id=op1&repo=acme%2Fapp', 'GET'],
    ])
  })

  it('reports a restored file as missing when the lookup answers 404', async () => {
    stubFetch(notFound())
    const result = await probeMaterialUpload(
      { kind: 'draft', repo: 'acme/app', createKey: 'k1' },
      { fileId: 'f1', operationId: 'op1' },
    )
    expect(result).toEqual({ fileId: 'f1', status: 'missing' })
  })

  it('reports a failed probe with a redacted single-line message instead of retrying', async () => {
    stubFetch(json({ error: { code: 'unavailable', message: 'daemon down' } }, 503))
    const result = await probeMaterialUpload(
      { kind: 'draft', repo: 'acme/app', createKey: 'k1' },
      { fileId: 'f1', operationId: 'op1' },
    )
    expect(result.status).toBe('failed')
    if (result.status === 'failed') expect(result.message).toContain('daemon down')
  })

  it('probes restored draft files one by one and never uploads', async () => {
    const fetch = stubFetch(json(material), notFound(), json({ error: { code: 'busy', message: 'x' } }, 503))
    const results = await probeRestoredMaterials({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, [
      { fileId: 'f1', operationId: 'op1' },
      { fileId: 'f2', operationId: 'op2' },
      { fileId: 'f3', operationId: 'op3' },
    ])
    expect(results.map((entry) => entry.status)).toEqual(['received', 'missing', 'failed'])
    expect(fetch.mock.calls.every(([, init]) => init.method === 'GET')).toBe(true)
  })

  it('probes session-bound restored files through the session lookup path', async () => {
    const fetch = stubFetch(json(material))
    const results = await probeRestoredMaterials({ kind: 'session', sessionId: 'a/b' }, [
      { fileId: 'f1', operationId: 'op1' },
    ])
    expect(results[0]?.status).toBe('received')
    expect(fetch.mock.calls[0]?.[0]).toBe('/api/v1/intakes/a%2Fb/materials?operation_id=op1')
  })

  it('queries the received operation first and uploads only when it is missing', async () => {
    const fetch = stubFetch(notFound(), json(material))
    const view = await resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload)
    expect(view.id).toBe('mat_1')
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intake-materials?create_key=k1&operation_id=op1&repo=acme%2Fapp', 'GET'],
      ['/api/v1/intake-materials?create_key=k1&name=a.png&repo=acme%2Fapp', 'POST'],
    ])
  })

  it('reconnect adopts an already received material without re-uploading', async () => {
    const fetch = stubFetch(json(material))
    const view = await resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload)
    expect(view.id).toBe('mat_1')
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(fetch.mock.calls[0]?.[1].method).toBe('GET')
  })

  it('resolves a conflict by re-reading the received operation instead of resending', async () => {
    const fetch = stubFetch(
      notFound(),
      json({ error: { code: 'conflict', message: 'duplicate' } }, 409),
      json(material),
    )
    const view = await resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload)
    expect(view.id).toBe('mat_1')
    expect(fetch.mock.calls.map(([, init]) => init.method)).toEqual(['GET', 'POST', 'GET'])
  })

  it('surfaces a real conflict when the operation stays missing after a 409', async () => {
    stubFetch(notFound(), json({ error: { code: 'conflict', message: 'duplicate' } }, 409), notFound())
    await expect(
      resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload),
    ).rejects.toMatchObject({ kind: 'server', status: 409 })
  })

  it('makes one upload attempt per call and never auto-resends after a failed send', async () => {
    const fetch = stubFetch(notFound(), json({ error: { code: 'unavailable', message: 'down' } }, 503))
    await expect(
      resumeMaterialUpload({ kind: 'draft', repo: 'acme/app', createKey: 'k1' }, draftUpload),
    ).rejects.toMatchObject({ status: 503 })
    expect(fetch.mock.calls.map(([, init]) => init.method)).toEqual(['GET', 'POST'])
  })

  it('uploads session-bound materials through the session lookup path', async () => {
    const fetch = stubFetch(notFound(), json({ ...material, intake_id: 'a/b' }))
    const view = await resumeMaterialUpload(
      { kind: 'session', sessionId: 'a/b' },
      {
        operationId: draftUpload.operationId,
        name: draftUpload.name,
        contentType: draftUpload.contentType,
        data: draftUpload.data,
      },
    )
    expect(view.intake_id).toBe('a/b')
    expect(fetch.mock.calls.map(([path, init]) => [path, init.method])).toEqual([
      ['/api/v1/intakes/a%2Fb/materials?operation_id=op1', 'GET'],
      ['/api/v1/intakes/a%2Fb/materials?name=a.png', 'POST'],
    ])
  })

  it('scopes draft and session targets into distinct keys', () => {
    expect(materialUploadTargetKey({ kind: 'draft', repo: 'acme/app', createKey: 'k1' })).toBe('draft:k1:acme/app')
    expect(materialUploadTargetKey({ kind: 'session', sessionId: 'a/b' })).toBe('session:a/b')
  })
})

describe('material state presentation', () => {
  it('labels every known material state including partial failure', async () => {
    const { describeMaterialState } = await import('./intake-materials')
    expect(describeMaterialState('received')).toBe('已接收')
    expect(describeMaterialState('parsing')).toBe('解析中')
    expect(describeMaterialState('ready')).toBe('已就绪')
    expect(describeMaterialState('fragment')).toBe('待补齐片段')
    expect(describeMaterialState('partial')).toBe('部分失败，可更正')
    expect(describeMaterialState('')).toBe('已接收')
  })
})
