import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { type StatsMetrics, type StatsSnapshot, statsQueryKey } from '@/api/stats'
import { type ApiFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { DeliveryCard, TokenCard } from './stats-cards'
import { emptyWindowText, StaleBanner, StatsPage } from './stats-page'

/**
 * UI metric behavior rendered server-side (renderToStaticMarkup): no DOM
 * environment is needed because these states do not depend on effects.
 * The session store is driven with explicit state, like the api tests.
 */
const SESSION_ID = 3

function readySession() {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: SESSION_ID,
    token: 'tok',
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
}

const SNAPSHOT: StatsSnapshot = {
  range: '7d',
  stats: {
    from: '2025-11-28T00:00:00Z',
    throughput: 4,
    no_intervention_rate: 0.5,
    human_wait_to_agent_ratio: 1.25,
    human_wait_ms: 900_000,
    agent_duration_ms: 720_000,
    average_review_rounds: 1.5,
    worker_token_share: 0.75,
    usage: [
      {
        repo: 'ai-daming/clickvibe',
        role: 'worker',
        backend: 'pi',
        model: 'glm',
        tokens_in: 1200,
        tokens_out: 300,
        duration_ms: 60_000,
      },
    ],
  },
}

const EMPTY_WINDOW: StatsSnapshot = {
  range: '30d',
  stats: {
    ...SNAPSHOT.stats,
    throughput: 0,
    human_wait_ms: 0,
    usage: [],
    worker_token_share: null,
  },
}

function makeClient(): QueryClient {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } })
}

function pageMarkup(client: QueryClient): string {
  return renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(StatsPage)))
}

function testId(markup: string, id: string): string | null {
  const match = markup.match(new RegExp(`data-testid="${id}"[^>]*>((?:(?!data-testid=).)*)`, 's'))
  return match?.[1] ?? null
}

function attributeValue(markup: string, id: string, attribute: string): string | null {
  // Attribute order is not guaranteed in SSR output, so scan the whole tag.
  const tag = markup.match(new RegExp(`<[^>]*data-testid="${id}"[^>]*>`, 's'))?.[0] ?? ''
  const match = tag.match(new RegExp(`\\s${attribute}(?:="([^"]*)")?(?=[\\s>])`))
  if (!match) return null
  return match[1] ?? ''
}

describe('StatsPage states (SSR)', () => {
  beforeEach(() => {
    readySession()
  })

  afterEach(() => {
    useSessionStore.setState({ phase: 'anonymous', sessionId: 0, token: null, notice: null, resync: null })
  })

  it('renders a loading panel while the window has no snapshot yet', () => {
    const markup = pageMarkup(makeClient())
    expect(markup).toContain('data-testid="stats-loading"')
    // Announced politely, and the pulse animation respects reduced motion.
    expect(attributeValue(markup, 'stats-loading', 'role')).toBe('status')
    expect(markup).toContain('motion-safe:animate-pulse')
    expect(markup).toContain('data-testid="stats-range-7d"')
    expect(markup).toContain('aria-selected="true"')
    expect(markup).toContain('data-testid="stats-range-30d"')
    expect(markup).not.toContain('data-testid="stats-delivery-card"')
  })

  it('renders the delivery and token cards from a cached snapshot', () => {
    const client = makeClient()
    client.setQueryData(statsQueryKey('7d'), SNAPSHOT)
    const markup = pageMarkup(client)
    expect(markup).toContain('data-testid="stats-delivery-card"')
    expect(markup).toContain('data-testid="stats-token-card"')
    // Delivery metrics: measured values render as real numbers.
    expect(attributeValue(markup, 'stats-throughput', 'data-unavailable')).toBeNull()
    expect(testId(markup, 'stats-throughput')).toContain('4')
    expect(testId(markup, 'stats-no-intervention')).toContain('50%')
    expect(testId(markup, 'stats-review-rounds')).toContain('1.5')
    expect(testId(markup, 'stats-ratio')).toContain('1.3×')
    expect(testId(markup, 'stats-human-wait')).toContain('15m')
    expect(testId(markup, 'stats-agent-time')).toContain('12m')
    // Token totals summed across the usage rows plus the measured share.
    expect(testId(markup, 'stats-tokens-in')).toContain('1,200')
    expect(testId(markup, 'stats-tokens-out')).toContain('300')
    expect(testId(markup, 'stats-tokens-total')).toContain('1,500')
    expect(testId(markup, 'stats-worker-share')).toContain('75%')
    // Deterministic UTC window start.
    expect(markup).toContain('2025-11-28 00:00 UTC')
  })

  it('shows range-specific empty info only when delivery, usage and wait are all zero', () => {
    const client = makeClient()
    client.setQueryData(statsQueryKey('7d'), { ...EMPTY_WINDOW, range: '7d' })
    const markup = pageMarkup(client)
    expect(markup).toContain('No merged tasks or agent runs in the last 7 days.')
    expect(markup).not.toContain('data-testid="stats-delivery-card"')
    // SSR cannot switch tabs, so the 30d copy is asserted directly.
    expect(emptyWindowText('30d')).toBe('No merged tasks or agent runs in the last 30 days.')
    expect(emptyWindowText('7d')).toContain('7 days')
  })

  it('keeps the cards visible for a wait-only window (resolved attention alone)', () => {
    const client = makeClient()
    client.setQueryData(statsQueryKey('7d'), {
      range: '7d',
      stats: {
        ...SNAPSHOT.stats,
        throughput: 0,
        no_intervention_rate: 0,
        average_review_rounds: 0,
        human_wait_to_agent_ratio: null,
        human_wait_ms: 300_000,
        agent_duration_ms: 0,
        worker_token_share: null,
        usage: [],
      },
    })
    const markup = pageMarkup(client)
    // The measured human wait survives; the empty notice stays hidden.
    expect(markup).not.toContain('data-testid="stats-empty"')
    expect(markup).toContain('data-testid="stats-delivery-card"')
    expect(markup).toContain('data-testid="stats-token-card"')
    expect(testId(markup, 'stats-human-wait')).toContain('5m')
    expect(testId(markup, 'stats-agent-time')).toContain('0ms')
    expect(attributeValue(markup, 'stats-no-intervention', 'data-unavailable')).toBe('true')
    expect(attributeValue(markup, 'stats-review-rounds', 'data-unavailable')).toBe('true')
    expect(attributeValue(markup, 'stats-ratio', 'data-unavailable')).toBe('true')
    expect(attributeValue(markup, 'stats-worker-share', 'data-unavailable')).toBe('true')
    expect(markup).toContain('data-testid="stats-usage-empty"')
  })

  it('renders tokenless observers as pending without crashing', () => {
    useSessionStore.setState({ phase: 'anonymous', sessionId: SESSION_ID + 1, token: null })
    expect(pageMarkup(makeClient())).toContain('data-testid="stats-loading"')
  })
})

describe('StatsPage failure and staleness (SSR)', () => {
  beforeEach(() => {
    readySession()
  })

  afterEach(() => {
    useSessionStore.setState({ phase: 'anonymous', sessionId: 0, token: null, notice: null, resync: null })
  })

  async function cacheFailure(client: QueryClient, failure: unknown) {
    await expect(
      client.fetchQuery({
        queryKey: statsQueryKey('7d'),
        retry: false,
        queryFn: async () => {
          throw failure
        },
      }),
    ).rejects.toMatchObject({ kind: (failure as { kind: string }).kind })
  }

  it('renders the safe failure diagnostic and a manual retry for transient kinds', async () => {
    const client = makeClient()
    await cacheFailure(client, { kind: 'network', cause: 'request failed before a response was received' })
    const markup = pageMarkup(client)
    expect(markup).toContain('data-testid="stats-error"')
    expect(markup).toContain('Lost contact with the daemon')
    expect(markup).toContain('data-testid="stats-retry"')
    expect(markup).not.toContain('data-testid="stats-delivery-card"')
  })

  it('omits the manual retry for non-transient failures', async () => {
    const client = makeClient()
    await cacheFailure(client, { kind: 'server', status: 403, code: 'forbidden', message: 'denied' })
    const markup = pageMarkup(client)
    expect(markup).toContain('data-testid="stats-error"')
    expect(markup).toContain('HTTP 403')
    expect(markup).not.toContain('data-testid="stats-retry"')
  })

  it('keeps a stale snapshot visible with a stale banner when a refresh fails', async () => {
    const client = makeClient()
    client.setQueryData(statsQueryKey('7d'), SNAPSHOT)
    await cacheFailure(client, { kind: 'network', cause: 'request failed before a response was received' })
    const markup = pageMarkup(client)
    expect(markup).toContain('data-testid="stats-stale"')
    // The banner carries the same safe bounded diagnostic as the fetch error.
    expect(testId(markup, 'stats-stale-message')).toContain('the refresh failed')
    expect(testId(markup, 'stats-stale-message')).toContain('Lost contact with the daemon')
    expect(markup).toContain('data-testid="stats-stale-retry"')
    // The previously fetched cards stay visible instead of blanking out.
    expect(markup).toContain('data-testid="stats-delivery-card"')
  })
})

describe('stale banner retry applicability', () => {
  const NETWORK: ApiFailure = { kind: 'network', cause: 'request failed before a response was received' }
  const FORBIDDEN: ApiFailure = { kind: 'server', status: 403, code: 'forbidden', message: 'denied' }

  it('disables the retry while a refresh is already in flight and otherwise enables it', () => {
    const busy = renderToStaticMarkup(
      createElement(StaleBanner, { failure: NETWORK, refreshing: true, onRetry: () => {} }),
    )
    expect(attributeValue(busy, 'stats-stale-retry', 'disabled')).not.toBeNull()
    const idle = renderToStaticMarkup(
      createElement(StaleBanner, { failure: NETWORK, refreshing: false, onRetry: () => {} }),
    )
    expect(attributeValue(idle, 'stats-stale-retry', 'disabled')).toBeNull()
  })

  it('omits the stale retry for non-transient failures', () => {
    const markup = renderToStaticMarkup(
      createElement(StaleBanner, { failure: FORBIDDEN, refreshing: false, onRetry: () => {} }),
    )
    expect(markup).not.toContain('data-testid="stats-stale-retry"')
    expect(markup).toContain('Lost contact with the daemon')
  })
})

describe('metric card semantics', () => {
  it('distinguishes unavailable ratios from meaningful zeros', () => {
    const measured: StatsMetrics = {
      ...SNAPSHOT.stats,
      throughput: 2,
      no_intervention_rate: 0,
      human_wait_to_agent_ratio: 0,
      worker_token_share: 0,
      human_wait_ms: 0,
      agent_duration_ms: 45_000,
    }
    const markup = renderToStaticMarkup(createElement(DeliveryCard, { stats: measured }))
    expect(attributeValue(markup, 'stats-throughput', 'data-unavailable')).toBeNull()
    expect(markup).toContain('0.0×')
    expect(markup).toContain('0%')
    expect(markup).toContain('0ms')
    expect(markup).toContain('45s')

    const tokenMarkup = renderToStaticMarkup(createElement(TokenCard, { stats: measured }))
    expect(attributeValue(tokenMarkup, 'stats-worker-share', 'data-unavailable')).toBeNull()
    expect(tokenMarkup).toContain('0%')
  })

  it('marks rate metrics unavailable on a zero delivery denominator', () => {
    const stats: StatsMetrics = {
      ...SNAPSHOT.stats,
      throughput: 0,
      usage: SNAPSHOT.stats.usage,
      human_wait_to_agent_ratio: null,
      worker_token_share: null,
    }
    const markup = renderToStaticMarkup(createElement(DeliveryCard, { stats }))
    expect(attributeValue(markup, 'stats-no-intervention', 'data-unavailable')).toBe('true')
    expect(attributeValue(markup, 'stats-review-rounds', 'data-unavailable')).toBe('true')
    expect(attributeValue(markup, 'stats-ratio', 'data-unavailable')).toBe('true')
    expect(markup).toContain('unavailable')
    // The measured counts stay real values, never "—".
    expect(testId(markup, 'stats-human-wait')).toContain('15m')
  })

  it('states an empty usage array explicitly but keeps zero-token rows as zeros', () => {
    const emptyUsage: StatsMetrics = { ...SNAPSHOT.stats, usage: [], worker_token_share: null }
    const emptyMarkup = renderToStaticMarkup(createElement(TokenCard, { stats: emptyUsage }))
    expect(emptyMarkup).toContain('data-testid="stats-usage-empty"')
    expect(attributeValue(emptyMarkup, 'stats-worker-share', 'data-unavailable')).toBe('true')
    expect(emptyMarkup).toContain('No recorded agent runs in this window')

    const zeroRows: StatsMetrics = {
      ...SNAPSHOT.stats,
      worker_token_share: null,
      usage: [{ repo: 'r', role: 'worker', backend: 'pi', model: 'm', tokens_in: 0, tokens_out: 0, duration_ms: 5 }],
    }
    const zeroMarkup = renderToStaticMarkup(createElement(TokenCard, { stats: zeroRows }))
    expect(zeroMarkup).not.toContain('data-testid="stats-usage-empty"')
    expect(zeroMarkup).toContain('0')
    expect(attributeValue(zeroMarkup, 'stats-tokens-total', 'data-unavailable')).toBeNull()
    // Rows exist but consumed nothing: the share is unavailable with its own hint.
    expect(attributeValue(zeroMarkup, 'stats-worker-share', 'data-unavailable')).toBe('true')
  })
})
