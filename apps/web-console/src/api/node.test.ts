import { describe, expect, it } from 'vitest'

import { fetchNodeInfo } from './node'

const VALID = {
  node_id: 'qa-node',
  version: '1.0.0',
  healthy: true,
  slots: { used: 0, capacity: 2 },
  draining: false,
  drain_mode: '',
  active_runners: 0,
  unattached_runners: 0,
  repos: [],
  backends: {},
}

describe('fetchNodeInfo', () => {
  it('returns the verified snapshot over the same-origin cookie transport', async () => {
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (_input, init) => {
      capturedInit = init
      return new Response(JSON.stringify(VALID), { status: 200 })
    }
    await expect(fetchNodeInfo(fetchImpl)).resolves.toMatchObject({ node_id: 'qa-node' })
    expect(capturedInit).toMatchObject({ credentials: 'same-origin' })
    expect(new Headers(capturedInit?.headers).get('Authorization')).toBeNull()
  })

  it('fails with an explicit diagnostic when the shape is violated', async () => {
    const fetchImpl: typeof fetch = async () => new Response(JSON.stringify({ ...VALID, slots: {} }), { status: 200 })
    const failure = (await fetchNodeInfo(fetchImpl).catch((error: unknown) => error)) as {
      kind: string
      message: string
    }
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('required status fields')
  })
})
