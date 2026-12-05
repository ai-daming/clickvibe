import { describe, expect, it, vi } from 'vitest'

import { fetchStats, isStatsSnapshot, STATS_PATH, type StatsRange, statsQueryKey } from './stats'

const SECRET = 'supersecrettokenvalue'

function row(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    repo: 'ai-daming/clickvibe',
    role: 'worker',
    backend: 'pi',
    model: 'glm',
    tokens_in: 1200,
    tokens_out: 300,
    duration_ms: 60_000,
    ...overrides,
  }
}

function metrics(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    from: '2025-11-28T00:00:00Z',
    throughput: 4,
    no_intervention_rate: 0.5,
    human_wait_to_agent_ratio: 1.25,
    human_wait_ms: 900_000,
    agent_duration_ms: 720_000,
    average_review_rounds: 1.5,
    worker_token_share: 0.75,
    usage: [row()],
    ...overrides,
  }
}

function snapshot(range: StatsRange, stats: Record<string, unknown> = metrics()): Record<string, unknown> {
  return { range, stats }
}

function jsonFetch(body: unknown, status = 200): typeof fetch {
  return async () => new Response(JSON.stringify(body), { status })
}

function failureOf(
  run: Promise<unknown>,
): Promise<{ kind: string; status?: number; message?: string; cause?: string }> {
  return run.then(
    () => {
      throw new Error('expected the request to fail')
    },
    (error: unknown) => error as { kind: string },
  )
}

describe('stats query keys', () => {
  it('keeps one distinct cache entry per window', () => {
    expect(statsQueryKey('7d')).toEqual(['stats', '7d'])
    expect(statsQueryKey('30d')).toEqual(['stats', '30d'])
    expect(statsQueryKey('7d')).not.toEqual(statsQueryKey('30d'))
  })
})

describe('isStatsSnapshot contract', () => {
  it('accepts the documented shape for both windows and an empty usage array', () => {
    expect(isStatsSnapshot(snapshot('7d'), '7d')).toBe(true)
    expect(isStatsSnapshot(snapshot('30d'), '30d')).toBe(true)
    expect(
      isStatsSnapshot(
        snapshot('7d', metrics({ usage: [], worker_token_share: null, human_wait_to_agent_ratio: null })),
        '7d',
      ),
    ).toBe(true)
  })

  it('rejects a snapshot that echoes the other window', () => {
    expect(isStatsSnapshot(snapshot('30d'), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d'), '30d')).toBe(false)
  })

  it('rejects missing or wrong-typed metric fields, including usage rows', () => {
    expect(isStatsSnapshot({ range: '7d' }, '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', { throughput: 1 }), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ human_wait_to_agent_ratio: 0 })), '7d')).toBe(true)
    expect(isStatsSnapshot(snapshot('7d', metrics({ human_wait_to_agent_ratio: 'x' })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: 'none' })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [{ repo: 'r', role: 'worker' }] })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [null] })), '7d')).toBe(false)
    expect(isStatsSnapshot(null, '7d')).toBe(false)
    expect(isStatsSnapshot('stats', '7d')).toBe(false)
  })

  it('aligns with the OpenAPI role enum and integer/finite field constraints', () => {
    // role enum: lead | worker | reviewer.
    for (const role of ['lead', 'worker', 'reviewer']) {
      expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [row({ role })] })), '7d')).toBe(true)
    }
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [row({ role: 'scout' })] })), '7d')).toBe(false)
    // Worker share is null or a finite fraction in [0, 1].
    expect(isStatsSnapshot(snapshot('7d', metrics({ worker_token_share: 0 })), '7d')).toBe(true)
    expect(isStatsSnapshot(snapshot('7d', metrics({ worker_token_share: 1 })), '7d')).toBe(true)
    expect(isStatsSnapshot(snapshot('7d', metrics({ worker_token_share: 1.5 })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ worker_token_share: -0.5 })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ worker_token_share: Number.NaN })), '7d')).toBe(false)
    // Ratios and rates must be finite numbers.
    expect(isStatsSnapshot(snapshot('7d', metrics({ human_wait_to_agent_ratio: Number.NaN })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ no_intervention_rate: Number.NaN })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ average_review_rounds: Number.NaN })), '7d')).toBe(false)
    // Counts and durations are int64 integers.
    expect(isStatsSnapshot(snapshot('7d', metrics({ throughput: 2.5 })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ human_wait_ms: 1.5 })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ agent_duration_ms: Number.NaN })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [row({ tokens_in: 0.5 })] })), '7d')).toBe(false)
    expect(isStatsSnapshot(snapshot('7d', metrics({ usage: [row({ duration_ms: 1.5 })] })), '7d')).toBe(false)
  })
})

describe('fetchStats', () => {
  it('returns the verified snapshot and requests exactly the selected range', async () => {
    const fetchImpl = vi.fn(jsonFetch(snapshot('7d')))
    await expect(fetchStats('7d', SECRET, fetchImpl)).resolves.toMatchObject({ range: '7d' })
    expect(fetchImpl).toHaveBeenCalledTimes(1)
    const [path, init] = fetchImpl.mock.calls[0] as [string, RequestInit]
    expect(path).toBe(`${STATS_PATH}?range=7d`)
    // The credential travels only in the Authorization header, never the URL.
    expect(path).not.toContain(SECRET)
    expect(new Headers(init.headers).get('Authorization')).toBe(`Bearer ${SECRET}`)
  })

  it('requests the 30d window as its own endpoint call', async () => {
    const fetchImpl = vi.fn(jsonFetch(snapshot('30d')))
    await expect(fetchStats('30d', SECRET, fetchImpl)).resolves.toMatchObject({ range: '30d' })
    expect(fetchImpl.mock.calls[0]?.[0]).toBe(`${STATS_PATH}?range=30d`)
  })

  it('fails bounded when the daemon echoes the wrong window', async () => {
    const failure = await failureOf(fetchStats('7d', SECRET, jsonFetch(snapshot('30d'))))
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('wrong window')
  })

  it('fails bounded when the payload shape is violated', async () => {
    const failure = await failureOf(fetchStats('7d', SECRET, jsonFetch({ range: '7d', stats: { throughput: 1 } })))
    expect(failure.kind).toBe('malformed')
    expect(failure.message).toContain('missing required fields')
  })

  it('surfaces a 401 as terminal unauthorized (the trigger for session expiry)', async () => {
    const fetchImpl = jsonFetch({ error: { code: 'unauthorized', message: 'missing or invalid bearer token' } }, 401)
    const failure = await failureOf(fetchStats('7d', SECRET, fetchImpl))
    expect(failure.kind).toBe('unauthorized')
  })

  it('redacts the credential from network and server failure diagnostics', async () => {
    const networkLeak: typeof fetch = async () => {
      throw new Error(`POST ${STATS_PATH} failed: credential ${SECRET} leaked in the transport error`)
    }
    const network = await failureOf(fetchStats('7d', SECRET, networkLeak))
    expect(network.kind).toBe('network')
    expect(network.cause).not.toContain(SECRET)
    expect(network.cause).toContain('***')

    const serverLeak = jsonFetch(
      { error: { code: 'internal_error', message: `upstream auth failed for token ${SECRET}` } },
      500,
    )
    const server = await failureOf(fetchStats('7d', SECRET, serverLeak))
    expect(server.kind).toBe('server')
    expect(server.message).not.toContain(SECRET)
    expect(server.message).toContain('***')
  })
})
