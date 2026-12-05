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
  it('returns the verified snapshot', async () => {
    const fetchImpl: typeof fetch = async () => new Response(JSON.stringify(VALID), { status: 200 })
    await expect(fetchNodeInfo('tok', fetchImpl)).resolves.toMatchObject({ node_id: 'qa-node' })
  })

  it('fails with an explicit diagnostic when the shape is violated', async () => {
    const fetchImpl: typeof fetch = async () => new Response(JSON.stringify({ ...VALID, slots: {} }), { status: 200 })
    const failure = (await fetchNodeInfo('tok', fetchImpl).catch((error: unknown) => error)) as {
      kind: string
      message: string
    }
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('required status fields')
  })
})
