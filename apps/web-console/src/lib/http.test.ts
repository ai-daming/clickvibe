import { describe, expect, it } from 'vitest'

import { authorizationHeaders, getJson, NODE_INFO_PATH } from './http'

describe('getJson', () => {
  it('sends a relative GET with the Bearer token only in headers', async () => {
    let capturedPath = ''
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (input, init) => {
      capturedPath = String(input)
      capturedInit = init
      return new Response(JSON.stringify({ ok: true }), { status: 200 })
    }
    const data = await getJson<{ ok: boolean }>({ token: 'tok-1', path: NODE_INFO_PATH, fetchImpl })
    expect(data).toEqual({ ok: true })
    expect(capturedPath).toBe('/api/v1/node/info')
    expect(capturedInit).toMatchObject({ method: 'GET', redirect: 'error', credentials: 'omit', cache: 'no-store' })
    const headers = new Headers(capturedInit?.headers)
    expect(headers.get('Authorization')).toBe('Bearer tok-1')
    expect(capturedPath).not.toContain('tok-1')
  })

  it('maps 401 onto the unauthorized failure kind', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'missing or invalid bearer token' } }), {
        status: 401,
      })
    await expect(getJson({ token: 'bad', path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'unauthorized',
    })
  })

  it('maps 500 with the daemon error payload onto a server failure', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'internal_error', message: 'internal error' } }), { status: 500 })
    await expect(getJson({ token: 'fixture-token', path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: 'internal error',
    })
  })

  it('reports malformed JSON without displaying the response body', async () => {
    const fetchImpl: typeof fetch = async () => new Response('<html>'.repeat(5000), { status: 200 })
    const failure = (await getJson({ token: 't', path: NODE_INFO_PATH, fetchImpl }).catch(
      (error: unknown) => error,
    )) as { kind: string; message: string }
    expect(failure.kind).toBe('malformed')
    expect(failure.message.length).toBeLessThanOrEqual(280)
    expect(failure.message).not.toContain('<html>')
    expect(failure.message).toContain('JSON node snapshot')
  })

  it('maps fetch TypeErrors onto network failures', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new TypeError('Failed to fetch')
    }
    await expect(getJson({ token: 'fixture-token', path: NODE_INFO_PATH, fetchImpl })).rejects.toMatchObject({
      kind: 'network',
    })
  })

  it('propagates abort instead of masking it as a network failure', async () => {
    const controller = new AbortController()
    const fetchImpl: typeof fetch = async () => {
      controller.abort()
      throw new DOMException('The user aborted a request.', 'AbortError')
    }
    await expect(
      getJson({ token: 't', path: NODE_INFO_PATH, fetchImpl, signal: controller.signal }),
    ).rejects.toMatchObject({ name: 'AbortError' })
  })
})

describe('authorizationHeaders', () => {
  it('never puts the token anywhere but the Authorization header', () => {
    const headers = authorizationHeaders('secret-value')
    expect(Object.values(headers).join('|')).toBe(
      'Bearer secret-value|application/json, text/event-stream;q=0.9, */*;q=0.5',
    )
  })
})
