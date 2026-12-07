import { afterEach, describe, expect, it, vi } from 'vitest'
import { drainNode, hardStopNode, saveNodeCapacity, scanNode, undrainNode } from './node-controls'

const SECRET = 'fixture-control-secret'
const path = '/api/v1/node'

describe('node writes', () => {
  afterEach(() => vi.useRealTimers())

  it('sends each command with exact paths, bodies, same-origin credentials, and unique idempotency keys', async () => {
    const fetchImpl = vi.fn<typeof fetch>(async () => Response.json({ max_concurrent_tasks: 7 }))
    const options = { fetchImpl }
    await drainNode(options, 'stage')
    await drainNode(options, 'task')
    await undrainNode(options)
    await scanNode(options)
    await hardStopNode(options)
    await saveNodeCapacity(options, 7)

    expect(fetchImpl.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      [`${path}/drain`, 'POST', '{"mode":"stage"}'],
      [`${path}/drain`, 'POST', '{"mode":"task"}'],
      [`${path}/undrain`, 'POST', undefined],
      ['/api/v1/discovery/scan', 'POST', undefined],
      [`${path}/shutdown?kill_runners=true`, 'POST', undefined],
      [`${path}/config`, 'PUT', '{"max_concurrent_tasks":7}'],
    ])
    const keys = fetchImpl.mock.calls.map(([, init]) => {
      const headers = new Headers(init?.headers)
      const key = headers.get('Idempotency-Key')
      expect(key).toMatch(/^[\da-f-]{32,36}$/)
      // Cookie transport: no Authorization header ever leaves the console.
      expect(headers.get('Authorization')).toBeNull()
      expect(headers.get('Content-Type')).toBe(init?.body ? 'application/json' : null)
      expect(init).toMatchObject({ credentials: 'same-origin', redirect: 'error', cache: 'no-store' })
      return key
    })
    expect(new Set(keys).size).toBe(6)
  })

  it('stops after a timeout with one request even when fetch ignores abort', async () => {
    vi.useFakeTimers()
    const fetchImpl = vi.fn<typeof fetch>(() => new Promise(() => {}))
    const rejection = expect(hardStopNode({ fetchImpl })).rejects.toMatchObject({
      kind: 'network',
      cause: 'timed out after 10s (request deadline)',
    })
    await vi.advanceTimersByTimeAsync(60_000)
    await rejection
    expect(fetchImpl).toHaveBeenCalledTimes(1)
  })

  it('preserves a redacted daemon error without replaying the write', async () => {
    const fetchImpl = vi.fn<typeof fetch>(async () =>
      Response.json({ error: { code: 'internal', message: `scan failed\nfor Bearer ${SECRET}` } }, { status: 500 }),
    )
    await expect(scanNode({ fetchImpl })).rejects.toEqual({
      kind: 'server',
      status: 500,
      code: 'internal',
      message: 'scan failed for Bearer ***',
    })
    expect(fetchImpl).toHaveBeenCalledTimes(1)
  })
})
