import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { type ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  type AgentRef,
  type BoardEdge as BoardEdgeRow,
  type BoardEvent as BoardEventRow,
  type BoardList,
  createBoardDataSource,
} from '@/api/board'
import { AppRoutes } from '@/routes/app-routes'
import { useSessionStore } from '@/session/store'
import type { BoardAgentRef as FeatureAgentRef, BoardEvent as FeatureEvent } from './board-activity-data'
import {
  adaptBoardAgentRef,
  adaptBoardDataSource,
  adaptBoardEdgePage,
  adaptBoardEventPage,
  BoardActivityView,
} from './board-activity-view'
import { FocusedAgentBody } from './board-agent'
import { BoardPairBody } from './board-agent-pair'
import { BoardActivitySlot, replaySummaryKey } from './board-shared'

/**
 * Integration of the replay/network surfaces with the board shell: the
 * BoardActivityView adapter over the existing same-origin observation
 * client, plus router-level rendering of the wired routes (global timeline,
 * personal timeline, pair record, global network) against seeded scoped
 * read/edge responses. renderToStaticMarkup needs no DOM because the seeds
 * make every mounted view render its data directly.
 */

const REPO = 'alpha'

const A1: AgentRef = {
  id: 'agent:a1',
  name: '甲',
  role: 'worker',
  repo: REPO,
  issue: 484,
  task_id: 't-1',
  label: 'board',
}
const A2: AgentRef = { ...A1, id: 'agent:a2', name: '乙', role: 'reviewer', issue: null }
const A3: AgentRef = { ...A1, id: 'agent:a3', name: '丙', repo: 'beta', issue: null, label: '' }

/** Feature-shaped (post-adapter) identity, like the cache entries the view consumes. */
function wireRef(ref: AgentRef): FeatureAgentRef {
  return { ...ref, issue: ref.issue === null ? '' : String(ref.issue) }
}

function postRef(id: number, author: AgentRef, at = '2026-02-10T10:00:00Z') {
  return { id, author, published_at: at }
}

function featurePostRef(id: number, author: AgentRef, at = '2026-02-10T10:00:00Z') {
  return { id, author: wireRef(author), published_at: at }
}

/** Feature-shaped (post-adapter) event, like the cache entries the view consumes. */
function featureEvent(overrides: Partial<FeatureEvent> & { event_key: string }): FeatureEvent {
  return {
    kind: 'post',
    at: '2026-02-10T10:30:00.123456789Z',
    actor: wireRef(A1),
    returned_posts: [],
    ...overrides,
  }
}

/** Wire-shaped event, straight off the observe endpoint. */
function wireEvent(overrides: Partial<BoardEventRow> & { event_key: string }): BoardEventRow {
  return {
    kind: 'post',
    at: '2026-02-10T10:30:00.123456789Z',
    actor: A1,
    returned_posts: [],
    ...overrides,
  }
}

const NAV = {
  openPost: vi.fn(),
  openAgent: vi.fn(),
  openRead: vi.fn(),
  openPair: vi.fn(),
}

const navProps = {
  openPost: NAV.openPost,
  openAgent: NAV.openAgent,
  openRead: NAV.openRead,
  openPair: NAV.openPair,
}

const QUERY_DEFAULTS = { queries: { retry: false, staleTime: Infinity, refetchOnMount: false, gcTime: Infinity } }

function seed<T>(client: QueryClient, key: unknown[], data: T) {
  client.setQueryData(key, data)
}

function renderRoutes(client: QueryClient, entry: string): string {
  const element: ReactElement = (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <AppRoutes />
      </MemoryRouter>
    </QueryClientProvider>
  )
  return renderToStaticMarkup(element)
}

function readySession() {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: 7,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
}

afterEach(() => {
  useSessionStore.setState({
    phase: 'boot',
    sessionId: 0,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
  NAV.openPost.mockClear()
  NAV.openAgent.mockClear()
  NAV.openRead.mockClear()
  NAV.openPair.mockClear()
})

describe('wire → feature type edge', () => {
  it('maps the issue number and keeps the opaque id untouched', () => {
    expect(adaptBoardAgentRef(A1)).toEqual({ ...A1, issue: '484' })
    expect(adaptBoardAgentRef(A2)).toEqual({ ...A2, issue: '' })
    expect(adaptBoardAgentRef(A1).id).toBe('agent:a1')
  })

  it('maps event pages deeply: next_cursor, totals and every nested identity', () => {
    const wire: BoardList<BoardEventRow> = {
      items: [
        wireEvent({
          event_key: 'evt-1',
          kind: 'quote',
          actor: A3,
          post: postRef(21, A3),
          target: postRef(11, A1),
        }),
        wireEvent({
          event_key: 'evt-2',
          kind: 'read',
          actor: A2,
          read_id: 77,
          returned_posts: [postRef(11, A1), postRef(12, A2)],
        }),
      ],
      nextCursor: 'cursor-2',
      total: 61,
    }
    const page = adaptBoardEventPage(wire)
    expect(page.total).toBe(61)
    expect(page.next_cursor).toBe('cursor-2')
    expect(page.items[0]?.actor).toEqual(wireRef(A3))
    expect(page.items[0]?.target?.author).toEqual(wireRef(A1))
    expect(page.items[1]?.read_id).toBe(77)
    expect(page.items[1]?.returned_posts.map((post) => post.author.issue)).toEqual(['484', ''])
  })

  it('keeps a missing event total unknown instead of faking an empty scope', () => {
    // The contract requires totals on events; a missing one must surface as
    // the feature's unknown marker, never as 0 (which would read as empty).
    const page = adaptBoardEventPage({ items: [], nextCursor: undefined, total: undefined })
    expect(page.total).toBe(-1)
  })

  it('maps edge pages with both endpoint identities', () => {
    const wire: BoardList<BoardEdgeRow> = {
      items: [{ from: A1, to: A2, reads: 3, distinct_posts: 2, returned_posts: 3, quotes: 1 }],
      nextCursor: undefined,
      total: 1,
    }
    const page = adaptBoardEdgePage(wire)
    expect(page.items[0]?.from).toEqual(wireRef(A1))
    expect(page.items[0]?.to).toEqual(wireRef(A2))
    expect(page.total).toBe(1)
    expect(page.next_cursor).toBeUndefined()
  })

  it('adapts the existing same-origin observation client to the injected source', async () => {
    const envelope = {
      items: [
        {
          event_key: 'evt-9',
          kind: 'read',
          at: '2026-02-10T10:30:00Z',
          actor: { ...A1 },
          read_id: 5,
          returned_posts: [postRef(11, A1)],
        },
      ],
      next_cursor: 'cursor-next',
      total: 4,
    }
    const fetchImpl = vi.fn().mockResolvedValue(new Response(JSON.stringify(envelope), { status: 200 }))
    const source = adaptBoardDataSource(createBoardDataSource({ fetchImpl }))
    const controller = new AbortController()
    const page = await source.fetchEvents({ repo: REPO, agent: 'agent:a1', sort: 'asc' }, controller.signal)
    // The read went through the real client: scoped observe path, cookie
    // transport, page limit, and the injected abort signal rides along.
    const [path, init] = fetchImpl.mock.calls[0] as [string, RequestInit]
    expect(path).toBe('/api/v1/board/observe/events?repo=alpha&agent=agent%3Aa1&sort=asc&limit=30')
    expect(init.credentials).toBe('same-origin')
    expect(init.signal).toBeInstanceOf(AbortSignal)
    expect(page).toEqual({
      items: [
        {
          event_key: 'evt-9',
          kind: 'read',
          at: '2026-02-10T10:30:00Z',
          actor: wireRef(A1),
          read_id: 5,
          returned_posts: [{ id: 11, author: wireRef(A1), published_at: '2026-02-10T10:00:00Z' }],
        },
      ],
      next_cursor: 'cursor-next',
      total: 4,
    })

    const edgeEnvelope = {
      items: [{ from: A1, to: A2, reads: 1, distinct_posts: 1, returned_posts: 1, quotes: 0 }],
      total: 1,
    }
    fetchImpl.mockResolvedValue(new Response(JSON.stringify(edgeEnvelope), { status: 200 }))
    const edges = await source.fetchEdges({ repo: REPO, agent: 'agent:a1', direction: 'out' }, controller.signal)
    expect(edges.total).toBe(1)
    expect(edges.items[0]?.from.id).toBe('agent:a1')
    const [edgePath] = fetchImpl.mock.calls[1] as [string]
    expect(edgePath).toBe('/api/v1/board/observe/edges?repo=alpha&agent=agent%3Aa1&direction=out&limit=30')
  })
})

describe('integrated board routes (router-level wiring)', () => {
  it('mounts the global timeline on /board/timeline with the scoped event read', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board-events', `${REPO}|global|all|-`, 'browse'], {
      pages: [
        {
          items: [
            featureEvent({ event_key: 'evt-post', post: featurePostRef(11, A1) }),
            featureEvent({
              event_key: 'evt-read',
              kind: 'read',
              actor: wireRef(A2),
              read_id: 77,
              returned_posts: [featurePostRef(11, A1)],
            }),
            featureEvent({
              event_key: 'evt-quote',
              kind: 'quote',
              actor: wireRef(A3),
              post: featurePostRef(21, A3),
              target: featurePostRef(11, A1),
            }),
          ],
          next_cursor: 'cursor-older',
          total: 12,
        },
      ],
      pageParams: [undefined],
    })
    const html = renderRoutes(client, `/board/timeline?repo=${REPO}`)
    // The integrated view is mounted (no unmounted-slot fallback, no network
    // surface on the timeline route).
    expect(html).toContain('data-testid="board-activity"')
    expect(html).toContain('data-scope="global"')
    expect(html).not.toContain('board-activity-slot-timeline')
    expect(html).not.toContain('data-testid="board-network"')
    // Actual records render with their open targets: post, read detail and
    // the quoted source — the nav callbacks the slot passed in.
    expect(html).toContain('data-event-key="evt-post"')
    expect(html).toContain('data-event-key="evt-read"')
    expect(html).toContain('data-event-key="evt-quote"')
    expect(html).toContain('Open post')
    expect(html).toContain('Open read detail')
    expect(html).toContain('Open quoting post')
    expect(html).toContain('Quoted post #11')
    expect(html).toContain('board-event-actor')
    expect(html).toContain('1. 甲 #11')
    // Paged, never silently truncated; the raw opaque cursor stays off-page.
    expect(html).toContain('3 loaded · 12 total')
    expect(html).toContain('Load older events')
    expect(html).not.toContain('cursor-older')
    // Global scope has no direction labels.
    expect(html).not.toContain('data-testid="board-event-direction"')
  })

  it('mounts the personal timeline on /board/agents with both directions and the scoped edges', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board', 'agent', 'agent:a1', REPO], {
      ...wireRef(A1),
      issue: null,
      posts: 2,
      reads: 1,
      quotes: 0,
    })
    seed(client, ['board-events', `${REPO}|personal|agent:a1|all|all`, 'browse'], {
      pages: [
        {
          items: [
            featureEvent({ event_key: 'evt-own', post: featurePostRef(11, A1) }),
            featureEvent({
              event_key: 'evt-incoming',
              kind: 'read',
              actor: wireRef(A3),
              read_id: 78,
              returned_posts: [],
            }),
          ],
          next_cursor: undefined,
          total: 2,
        },
      ],
      pageParams: [undefined],
    })
    seed(client, ['board', 'edges', 'agent:a1', 'out', REPO, 'chain', 'end'], {
      items: [{ from: wireRef(A1), to: wireRef(A2), reads: 2, distinct_posts: 1, returned_posts: 2, quotes: 0 }],
      nextCursor: undefined,
      total: 1,
    })
    seed(client, ['board', 'edges', 'agent:a1', 'in', REPO, 'chain', 'end'], {
      items: [],
      nextCursor: undefined,
      total: 0,
    })
    const html = renderRoutes(client, `/board/agents?agent=${encodeURIComponent('agent:a1')}&repo=${REPO}`)
    expect(html).toContain('data-testid="board-activity"')
    expect(html).toContain('data-scope="personal"')
    expect(html).not.toContain('board-activity-slot-personal')
    // Both directions of the personal footprint, from actual records.
    expect(html).toContain('Own activity')
    expect(html).toContain('From others')
    // The contact columns show the scoped edge read (out) and true empty (in).
    expect(html).toContain('data-testid="board-contacts-out-list"')
    expect(html).toContain('读取 2')
    expect(html).toContain('共 1 位联系人')
    expect(html).toContain('还没有被其他 Agent 读取过')
    // The focused agent renders; issue null must not fabricate a label.
    expect(html).toContain('data-testid="board-focus-name"')
    expect(html).toContain('甲')
    expect(html).not.toContain('#null')
  })

  it('mounts the two-sided pair record on /board/pair', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board', 'agent', 'agent:a1', REPO], { ...wireRef(A1), posts: 1, reads: 0, quotes: 0 })
    seed(client, ['board', 'agent', 'agent:a2', REPO], { ...wireRef(A2), posts: 1, reads: 1, quotes: 0 })
    seed(client, ['board-events', `${REPO}|pair|agent:a1|agent:a2|all|-`, 'browse'], {
      pages: [
        {
          items: [
            featureEvent({ event_key: 'evt-left', post: featurePostRef(11, A1) }),
            featureEvent({
              event_key: 'evt-right',
              kind: 'read',
              actor: wireRef(A2),
              read_id: 79,
              returned_posts: [featurePostRef(11, A1)],
            }),
          ],
          next_cursor: undefined,
          total: 2,
        },
      ],
      pageParams: [undefined],
    })
    const html = renderRoutes(
      client,
      `/board/pair?agent=${encodeURIComponent('agent:a1')}&peer=${encodeURIComponent('agent:a2')}&repo=${REPO}`,
    )
    expect(html).toContain('data-testid="board-activity"')
    expect(html).toContain('data-scope="pair"')
    expect(html).not.toContain('board-activity-slot-pair')
    expect(html).toContain('data-side="left"')
    expect(html).toContain('data-side="right"')
    expect(html).toContain('Open read detail')
  })

  it('mounts the global network on /board/network with directed read/quote edges', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board-edges', REPO, '', '', 'live'], {
      pages: [
        {
          items: [
            { from: wireRef(A1), to: wireRef(A2), reads: 3, distinct_posts: 2, returned_posts: 3, quotes: 0 },
            { from: wireRef(A2), to: wireRef(A3), reads: 0, distinct_posts: 0, returned_posts: 0, quotes: 2 },
          ],
          next_cursor: undefined,
          total: 2,
        },
      ],
      pageParams: [undefined],
    })
    const html = renderRoutes(client, `/board/network?repo=${REPO}`)
    expect(html).toContain('data-testid="board-network"')
    expect(html).toContain('data-mode="global"')
    expect(html).not.toContain('board-activity-slot-network')
    // Independent visuals: reads dashed, quotes solid, both directed.
    const edgePaths = html.match(/data-testid="board-network-edge"/g) ?? []
    expect(edgePaths).toHaveLength(2)
    expect(html).toContain('data-kind="read"')
    expect(html).toContain('data-kind="quote"')
    expect(html).toContain('stroke-dasharray="6 4"')
    expect(html).toContain('marker-end="url(#board-arrow-quote)"')
    // Counts name the whole scoped set once paging is exhausted.
    expect(html).toContain('2 links · 2 quotes of 2')
    // Textual equivalents expose every link with its direction for
    // keyboard/screen-reader and mobile use.
    expect(html).toMatch(/甲 → 乙 · 3 reads of 2 posts/)
    expect(html).toMatch(/乙 → 丙 · 2 quotes/)
    expect(html).toContain('board-network-edge-open')
    // With quotes present there is no zero-quote notice.
    expect(html).not.toContain('data-testid="board-network-zero-quotes"')
    // The live route reads live edges (no replay cutoff bridge at the shell).
    expect(html).not.toContain('data-testid="board-network-before-first"')
  })

  it('says clearly when the network scope has zero quotes', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board-edges', REPO, '', '', 'live'], {
      pages: [
        {
          items: [{ from: wireRef(A1), to: wireRef(A2), reads: 2, distinct_posts: 1, returned_posts: 2, quotes: 0 }],
          next_cursor: undefined,
          total: 1,
        },
      ],
      pageParams: [undefined],
    })
    const html = renderRoutes(client, `/board/network?repo=${REPO}`)
    expect(html).toContain('data-testid="board-network-zero-quotes"')
    expect(html).toContain('0 quotes in this view — only reads link these agents.')
    expect(html).toContain('1 links · 0 quotes of 1')
  })

  it('mounts the network surface through the slot variant, not the fallback notice', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board-edges', REPO, '', '', 'live'], {
      pages: [{ items: [], next_cursor: undefined, total: 0 }],
      pageParams: [undefined],
    })
    const html = renderRoutes(client, `/board/network?repo=${REPO}`)
    expect(html).toContain('data-testid="board-network-empty"')
    expect(html).toContain('No board contact edges in this scope yet.')
    expect(html).toContain('data-testid="board-network-zero-quotes"')
    expect(html).not.toContain('board-activity-slot-network')
  })

  it('renders the adapter view directly in both variants without touching the store', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seed(client, ['board-events', `${REPO}|global|all|-`, 'browse'], {
      pages: [{ items: [featureEvent({ event_key: 'evt-1', post: featurePostRef(11, A1) })], total: 1 }],
      pageParams: [undefined],
    })
    const timeline = renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <BoardActivityView repo={REPO} {...navProps} />
      </QueryClientProvider>,
    )
    expect(timeline).toContain('data-testid="board-activity"')
    const network = renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <BoardActivityView repo={REPO} variant="network" {...navProps} />
      </QueryClientProvider>,
    )
    expect(network).toContain('data-testid="board-network"')
    expect(network).not.toContain('data-testid="board-activity"')
  })
})

describe('replay prefix surfaces on the personal and pair routes', () => {
  const nav = { openPost: vi.fn(), openAgent: vi.fn(), openRead: vi.fn(), openPair: vi.fn() }

  function featureEdge(from: FeatureAgentRef, to: FeatureAgentRef, reads: number, quotes: number) {
    return { from, to, reads, distinct_posts: Math.min(reads, 2), returned_posts: reads, quotes }
  }

  function renderBody(client: QueryClient, element: ReactElement): string {
    return renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/board/agents']}>{element}</MemoryRouter>
      </QueryClientProvider>,
    )
  }

  function seedFocusedAgent(client: QueryClient, outOverrides?: { nextCursor?: string; total?: number }) {
    seed(client, ['board', 'agent', 'agent:a1', REPO], { ...wireRef(A1), issue: null, posts: 2, reads: 1, quotes: 0 })
    seed(client, ['board', 'edges', 'agent:a1', 'out', REPO, 'chain', 'end'], {
      items: [featureEdge(wireRef(A1), wireRef(A2), 2, 0)],
      nextCursor: outOverrides?.nextCursor,
      total: outOverrides?.total ?? 1,
    })
    seed(client, ['board', 'edges', 'agent:a1', 'in', REPO, 'chain', 'end'], {
      items: [],
      nextCursor: undefined,
      total: 0,
    })
  }

  function seedPair(client: QueryClient) {
    seed(client, ['board', 'agent', 'agent:a1', REPO], { ...wireRef(A1), issue: null, posts: 1, reads: 0, quotes: 1 })
    seed(client, ['board', 'agent', 'agent:a2', REPO], { ...wireRef(A2), issue: null, posts: 1, reads: 1, quotes: 0 })
  }

  it('live personal view keeps the contact columns and the live counters', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocusedAgent(client)
    const html = renderBody(
      client,
      <FocusedAgentBody
        agentId="agent:a1"
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff={undefined}
        onCutoffChange={vi.fn()}
      />,
    )
    expect(html).toContain('data-testid="board-contacts-out-list"')
    expect(html).toContain('data-testid="board-contacts-in"')
    expect(html).toContain('data-testid="board-contacts-in-empty"')
    expect(html).toContain('data-testid="board-focus-stats"')
    expect(html).toContain('留言 2 · 读取 1 · 引用 0')
    expect(html).not.toContain('board-replay-summary-personal')
    expect(html).not.toContain('board-focus-replay-note')
  })

  it('a replay cutoff replaces live columns and counters with the prefix summary', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocusedAgent(client)
    // One scoped cutoff drives one prefix relation summary.
    seed(client, [...replaySummaryKey({ repo: REPO, agent: 'agent:a1', cutoff: 'evt-read' }), 'chain', 'end'], {
      items: [featureEdge(wireRef(A1), wireRef(A2), 2, 0)],
      nextCursor: undefined,
      total: 1,
    })
    const html = renderBody(
      client,
      <FocusedAgentBody
        agentId="agent:a1"
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff="evt-read"
        onCutoffChange={vi.fn()}
      />,
    )
    // Live-only relations and counters are gone; identity and the timeline
    // mount stay exactly where they were.
    expect(html).not.toContain('data-testid="board-contacts-out-list"')
    expect(html).not.toContain('data-testid="board-contacts-in-list"')
    expect(html).not.toContain('data-testid="board-focus-stats"')
    expect(html).not.toContain('共 1 位联系人')
    expect(html).toContain('data-testid="board-focus-name"')
    expect(html).toContain('data-testid="board-focus-replay-note"')
    expect(html).toContain('board-activity-slot-personal')
    // The prefix summary names the agent and keeps reads/quotes distinct.
    expect(html).toContain('data-testid="board-replay-summary-personal-counts"')
    expect(html).toContain('甲 共 1 条关系（读取 2 · 引用 0）')
  })

  it('the replaying focus card falls back to trusted name or short number, never the latest label', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    const latestUnnamed: AgentRef = { ...A1, id: 'worker:qa-task-r:run-5', name: '', label: 'latest-label' }
    seed(client, ['board', 'agent', 'agent:a2', REPO], {
      ...wireRef(A2),
      issue: null,
      label: 'latest-label',
      posts: 1,
      reads: 1,
      quotes: 0,
    })
    seed(client, ['board', 'agent', latestUnnamed.id, REPO], {
      ...wireRef(latestUnnamed),
      issue: null,
      posts: 1,
      reads: 1,
      quotes: 0,
    })
    seed(client, [...replaySummaryKey({ repo: REPO, agent: 'agent:a2', cutoff: 'evt-right' }), 'chain', 'end'], {
      items: [],
      nextCursor: undefined,
      total: 0,
    })
    seed(client, [...replaySummaryKey({ repo: REPO, agent: latestUnnamed.id, cutoff: 'evt-right' }), 'chain', 'end'], {
      items: [],
      nextCursor: undefined,
      total: 0,
    })
    const namedHtml = renderBody(
      client,
      <FocusedAgentBody
        agentId="agent:a2"
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff="evt-right"
        onCutoffChange={vi.fn()}
      />,
    )
    expect(namedHtml).toContain('data-testid="board-focus-name">乙<')
    expect(namedHtml).not.toContain('latest-label')
    expect(namedHtml).not.toContain('data-testid="board-focus-label"')
    const unnamedHtml = renderBody(
      client,
      <FocusedAgentBody
        agentId={latestUnnamed.id}
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff="evt-right"
        onCutoffChange={vi.fn()}
      />,
    )
    expect(unnamedHtml).toContain('data-testid="board-focus-name">run-5<')
    expect(unnamedHtml).not.toContain('latest-label')
    expect(unnamedHtml).not.toContain('data-testid="board-focus-label"')
  })

  it('replay before the first event renders the zero summary without live columns', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocusedAgent(client)
    const html = renderBody(
      client,
      <FocusedAgentBody
        agentId="agent:a1"
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff={null}
        onCutoffChange={vi.fn()}
      />,
    )
    expect(html).toContain('data-testid="board-replay-summary-personal-zero"')
    expect(html).toContain('0 条关系（读取 0 · 引用 0）')
    expect(html).not.toContain('data-testid="board-contacts-out-list"')
    expect(html).not.toContain('data-testid="board-replay-summary-personal-loading"')
  })

  it('the pair route hides both live counters and shows the one scoped prefix summary', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedPair(client)
    seed(
      client,
      [...replaySummaryKey({ repo: REPO, agent: 'agent:a1', peer: 'agent:a2', cutoff: 'evt-right' }), 'chain', 'end'],
      {
        items: [featureEdge(wireRef(A1), wireRef(A2), 1, 1), featureEdge(wireRef(A2), wireRef(A1), 2, 0)],
        nextCursor: undefined,
        total: 2,
      },
    )
    const body = (cutoff: 'evt-right' | null) => (
      <BoardPairBody
        agent="agent:a1"
        peer="agent:a2"
        repo={REPO}
        nav={nav}
        activityView={undefined}
        cutoff={cutoff}
        onCutoffChange={vi.fn()}
      />
    )
    const replaying = renderBody(client, body('evt-right'))
    // Both identity cards stay (names, meta, actions) but the live counters
    // give way to the prefix view.
    expect(replaying).toContain('data-testid="board-pair-side-a-name"')
    expect(replaying).toContain('data-testid="board-pair-side-b-name"')
    expect(replaying).not.toContain('data-testid="board-pair-side-a-stats"')
    expect(replaying).not.toContain('data-testid="board-pair-side-b-stats"')
    expect(replaying).toContain('data-testid="board-pair-side-a-replay-note"')
    // One summary, both selected sides named, directions kept distinct.
    expect(replaying).toContain('data-testid="board-replay-summary-pair-counts"')
    expect(replaying).toContain('甲 ↔ 乙 共 2 条关系（读取 3 · 引用 1）')
    // Before the first event: zero summary instead of any live counter.
    const beforeFirst = renderBody(client, body(null))
    expect(beforeFirst).toContain('data-testid="board-replay-summary-pair-zero"')
    expect(beforeFirst).not.toContain('data-testid="board-pair-side-a-stats"')
  })

  it('the personal slot forwards onCutoffChange to the injected activity view', () => {
    let seen: { onCutoffChange?: unknown } | undefined
    const Stub = (props: { onCutoffChange?: unknown }) => {
      seen = props
      return <span data-testid="stub-view" />
    }
    const onCutoffChange = vi.fn()
    const html = renderToStaticMarkup(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter initialEntries={['/board/agents']}>
          <BoardActivitySlot
            view={Stub as never}
            nav={nav}
            repo={REPO}
            agent="agent:a1"
            label="unused"
            onCutoffChange={onCutoffChange}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(html).toContain('data-testid="stub-view"')
    expect(seen?.onCutoffChange).toBe(onCutoffChange)
  })

  it('contact columns stay multi-page with a traversable cursor (fresh first page)', () => {
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocusedAgent(client, { nextCursor: 'cursor-page-2', total: 5 })
    const html = renderBody(
      client,
      <FocusedAgentBody
        agentId="agent:a1"
        q={undefined}
        repo={REPO}
        nav={nav}
        activityView={undefined}
        onSearch={vi.fn()}
        cutoff={undefined}
        onCutoffChange={vi.fn()}
      />,
    )
    // The fresh view renders exactly the first page plus the load-more
    // affordance, with the server total — never a silent eager walk.
    expect(html).toContain('data-testid="board-contacts-out-more"')
    expect(html).toContain('加载更多')
    expect(html).toContain('共 5 位联系人')
    expect(html.match(/data-testid="board-contact-focus"/g)).toHaveLength(1)
    expect(html).not.toContain('已到单次浏览上限')
    expect(html).not.toContain('cursor-page-2')
  })
})

describe('agent view recognition (#509)', () => {
  const UnnamedA: AgentRef = {
    id: 'worker:qa-task-alpha:run-a1',
    name: '',
    role: 'worker',
    repo: REPO,
    issue: 101,
    task_id: 'qa-task-alpha',
    label: 'qa-worker-alpha',
  }
  const UnnamedB: AgentRef = { ...UnnamedA, id: 'worker:qa-task-alpha:run-b2' }
  const BareUnnamed: AgentRef = { ...UnnamedA, id: 'worker:run-c3', label: '' }

  function seedAgentList(client: QueryClient, scope: 'picker' | 'search', q: string, agents: AgentRef[]) {
    seed(client, ['board', 'agents', scope, REPO, q, 'chain', 'end'], {
      items: agents.map((agent) => ({ ...wireRef(agent), posts: 1, reads: 1, quotes: 0 })),
      nextCursor: undefined,
      total: agents.length,
    })
  }

  function seedFocus(client: QueryClient, agent: AgentRef) {
    seed(client, ['board', 'agent', agent.id, REPO], { ...wireRef(agent), posts: 1, reads: 1, quotes: 0 })
  }

  function openTag(html: string, testId: string): string {
    return html.match(new RegExp(`<[^>]*data-testid="${testId}"[^>]*>`))?.[0] ?? ''
  }

  function elementText(html: string, testId: string): string {
    return html.match(new RegExp(`data-testid="${testId}"[^>]*>([^<]+)<`))?.[1] ?? ''
  }

  it('picker rows lead with label · tail or the named fallback, never the long id', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedAgentList(client, 'picker', '', [A1, UnnamedA, UnnamedB, BareUnnamed])
    const html = renderRoutes(client, `/board/agents?repo=${REPO}`)
    expect(html.match(/data-testid="board-agent-row"/g)).toHaveLength(4)
    expect(elementText(html, 'board-agent-row-title')).toBe('甲')
    expect(html).toContain('>甲</span>')
    expect(html).toContain('qa-worker-alpha · run-a1')
    expect(html).toContain('qa-worker-alpha · run-b2')
    expect(html).toContain('未命名 · run-c3')
    expect(html).not.toContain('worker:qa-task-alpha:run-a1')
    const rowMeta = html.match(/data-testid="board-agent-row-meta">[^<]+/g) ?? []
    expect(rowMeta).toHaveLength(4)
    expect(rowMeta.every((meta) => !meta.includes('worker:'))).toBe(true)
    expect(html).not.toContain('worker:run-c3')
    const rowTitles = html.match(/data-testid="board-agent-row-title">[^<]+/g) ?? []
    expect(rowTitles).toHaveLength(4)
    expect(rowTitles.every((row) => !row.includes('worker:'))).toBe(true)
    expect(html).toContain('留言 1 · 读取 1 · 引用 0')
    expect(openTag(html, 'board-agent-row-title')).toContain('wrap-anywhere')
    expect(openTag(html, 'board-agent-row-title')).not.toContain('truncate')
    expect(openTag(html, 'board-agent-row-meta')).toContain('wrap-anywhere')
  })

  it('picker keeps the shared name, the original label and a distinguishing id on collision', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    const DupA: AgentRef = { ...A1, id: 'worker:run-9', name: '甲' }
    const DupB: AgentRef = { ...A1, id: 'reviewer:run-9', name: '甲', role: 'reviewer' }
    seedAgentList(client, 'picker', '', [DupA, DupB])
    const html = renderRoutes(client, `/board/agents?repo=${REPO}`)
    expect(html.match(/data-testid="board-agent-row"/g)).toHaveLength(2)
    const rowTitles = html.match(/data-testid="board-agent-row-title">[^<]+/g) ?? []
    expect(rowTitles).toHaveLength(2)
    expect(rowTitles.every((row) => row === 'data-testid="board-agent-row-title">甲')).toBe(true)
    expect(html).not.toContain('甲 · run-9')
    const collisionMeta = html.match(/data-testid="board-agent-row-meta">[^<]+/g) ?? []
    expect(collisionMeta).toHaveLength(2)
    expect(collisionMeta[0]).toBe('data-testid="board-agent-row-meta">worker · alpha · #484 · board · worker:run-9')
    expect(collisionMeta[1]).toBe('data-testid="board-agent-row-meta">reviewer · alpha · #484 · board · reviewer:run-9')
  })

  it('picker treats whitespace-only names and labels as blank', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    const BlankAgent: AgentRef = { ...A1, id: 'worker:blank-1', name: '   ', label: '   ' }
    seedAgentList(client, 'picker', '', [BlankAgent])
    const html = renderRoutes(client, `/board/agents?repo=${REPO}`)
    expect(elementText(html, 'board-agent-row-title')).toBe('未命名 · blank-1')
    expect(elementText(html, 'board-agent-row-meta')).toBe('worker · alpha · #484')
    expect(openTag(html, 'board-agent-row-title')).toContain('wrap-anywhere')
  })

  it('searching by the original stable id still surfaces the object', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocus(client, UnnamedA)
    seedAgentList(client, 'search', UnnamedA.id, [UnnamedA])
    const html = renderRoutes(
      client,
      `/board/agents?agent=${encodeURIComponent(UnnamedA.id)}&q=${encodeURIComponent(UnnamedA.id)}&repo=${REPO}`,
    )
    expect(html).toContain('data-testid="board-agent-search-results"')
    expect(html).not.toContain('没有匹配的 Agent')
    expect(elementText(html, 'board-agent-row-title')).toBe('qa-worker-alpha · run-a1')
    expect(elementText(html, 'board-focus-name')).toBe('qa-worker-alpha')
    expect(elementText(html, 'board-focus-id')).toBe(UnnamedA.id)
    expect(openTag(html, 'board-agent-search-input')).toContain(`value="${UnnamedA.id}"`)
    expect(html).toContain('<h2 class="wrap-anywhere text-sm font-medium text-foreground">')
  })

  it('unnamed focus card shows the label first and the full id exactly once, wrapping', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocus(client, UnnamedA)
    const html = renderRoutes(client, `/board/agents?agent=${encodeURIComponent(UnnamedA.id)}&repo=${REPO}`)
    expect(elementText(html, 'board-focus-name')).toBe('qa-worker-alpha')
    expect(elementText(html, 'board-focus-id')).toBe('worker:qa-task-alpha:run-a1')
    expect(html.match(/worker:qa-task-alpha:run-a1/g)).toHaveLength(1)
    expect(html).not.toContain('data-testid="board-focus-label"')
    expect(elementText(html, 'board-focus-stats')).toBe('留言 1 · 读取 1 · 引用 0')
    expect(openTag(html, 'board-focus-id')).toContain('wrap-anywhere')
    expect(openTag(html, 'board-focus-id')).not.toContain('truncate')
  })

  it('named focus card keeps the name, the label chip and one full id line', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocus(client, A1)
    const html = renderRoutes(client, `/board/agents?agent=${encodeURIComponent('agent:a1')}&repo=${REPO}`)
    expect(elementText(html, 'board-focus-name')).toBe('甲')
    expect(html).toContain('data-testid="board-focus-label"')
    expect(elementText(html, 'board-focus-label')).toBe('board')
    expect(elementText(html, 'board-focus-id')).toBe('agent:a1')
    expect(html.match(/agent:a1/g)).toHaveLength(1)
    expect(openTag(html, 'board-focus-label')).toContain('wrap-anywhere')
  })

  it('contact columns follow the same rule and keep the exact counts', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocus(client, UnnamedA)
    seed(client, ['board', 'edges', UnnamedA.id, 'out', REPO, 'chain', 'end'], {
      items: [
        { from: wireRef(UnnamedA), to: wireRef(UnnamedB), reads: 2, distinct_posts: 1, returned_posts: 2, quotes: 0 },
        { from: wireRef(UnnamedA), to: wireRef(A1), reads: 1, distinct_posts: 1, returned_posts: 1, quotes: 0 },
      ],
      nextCursor: undefined,
      total: 2,
    })
    const html = renderRoutes(client, `/board/agents?agent=${encodeURIComponent(UnnamedA.id)}&repo=${REPO}`)
    expect(html).toContain('data-testid="board-contacts-out-list"')
    expect(elementText(html, 'board-contact-name')).toBe('qa-worker-alpha · run-b2')
    expect(html).toContain('读取 2 · 帖子 1')
    expect(html).toContain('甲')
    expect(html).toContain('读取 1 · 帖子 1 · board')
    expect(html).not.toContain('worker:qa-task-alpha:run-b2')
  })

  it('switching to a missing or failing agent never borrows the previous card', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    seedFocus(client, A1)
    const seededHtml = renderRoutes(client, `/board/agents?agent=${encodeURIComponent('agent:a1')}&repo=${REPO}`)
    expect(elementText(seededHtml, 'board-focus-name')).toBe('甲')
    const missingHtml = renderRoutes(client, `/board/agents?agent=${encodeURIComponent(UnnamedB.id)}&repo=${REPO}`)
    expect(missingHtml).toContain('data-testid="board-focus-loading"')
    expect(missingHtml).not.toContain('data-testid="board-focus-name"')
    expect(missingHtml).not.toContain('甲')
    const query = client.getQueryCache().build(client, { queryKey: ['board', 'agent', UnnamedB.id, REPO] })
    query.setState({ status: 'error', error: new Error('seeded read failure'), fetchStatus: 'idle' })
    const failedHtml = renderRoutes(client, `/board/agents?agent=${encodeURIComponent(UnnamedB.id)}&repo=${REPO}`)
    expect(failedHtml).toContain('data-testid="board-failure"')
    expect(failedHtml).not.toContain('data-testid="board-focus-name"')
    expect(failedHtml).not.toContain('甲')
  })

  it('keeps both contact sides paginated while telling same-suffix same-label ids apart', () => {
    readySession()
    const client = new QueryClient({ defaultOptions: QUERY_DEFAULTS })
    const twinLead: AgentRef = {
      id: 'worker:project-aaaaaaaa-9999-4000-8f01-466adbbccdde',
      name: 'worker:project-aaaaaaaa-9999-4000-8f01-466adbbccdde',
      role: 'worker',
      repo: REPO,
      issue: 509,
      task_id: 'project-aaaaaaaa',
      label: 'cv-worker',
    }
    const twinPeer: AgentRef = {
      ...twinLead,
      id: 'worker:project-aaaaaaaa-9999-4000-8f02-466adbbccdde',
      name: 'worker:project-aaaaaaaa-9999-4000-8f02-466adbbccdde',
    }
    seedFocus(client, A1)
    seed(client, ['board', 'edges', A1.id, 'out', REPO, 'chain', 'end'], {
      items: [
        { from: wireRef(A1), to: wireRef(twinLead), reads: 3, distinct_posts: 2, returned_posts: 3, quotes: 0 },
        { from: wireRef(A1), to: wireRef(twinPeer), reads: 5, distinct_posts: 2, returned_posts: 5, quotes: 1 },
      ],
      nextCursor: 'cursor-out-2',
      total: 4,
      reachedBound: true,
    })
    seed(client, ['board', 'edges', A1.id, 'in', REPO, 'chain', 'end'], {
      items: [
        { from: wireRef(twinLead), to: wireRef(A1), reads: 2, distinct_posts: 1, returned_posts: 2, quotes: 0 },
        { from: wireRef(twinPeer), to: wireRef(A1), reads: 4, distinct_posts: 2, returned_posts: 4, quotes: 0 },
        { from: wireRef(A2), to: wireRef(A1), reads: 1, distinct_posts: 1, returned_posts: 1, quotes: 0 },
      ],
      nextCursor: 'cursor-in-2',
      total: 6,
    })
    const html = renderRoutes(client, `/board/agents?agent=${encodeURIComponent(A1.id)}&repo=${REPO}`)
    expect(html.match(/data-testid="board-contact-focus"/g)).toHaveLength(5)
    expect(html).toContain('data-testid="board-contacts-out-more"')
    expect(html).toContain('data-testid="board-contacts-in-more"')
    expect(html).toContain('加载更多')
    expect(html).toContain('共 4 位联系人')
    expect(html).toContain('共 6 位联系人')
    expect(html).toContain('已到单次浏览上限')
    expect(html.match(/data-testid="board-contact-name">cv-worker</g)).toHaveLength(4)
    expect(html).toContain('读取 3 · 帖子 2 · worker:project-aaaaaaaa-9999-4000-8f01-466adbbccdde')
    expect(html).toContain('读取 5 · 帖子 2 · 引用 1 · worker:project-aaaaaaaa-9999-4000-8f02-466adbbccdde')
    expect(html).toContain('读取 2 · 帖子 1 · worker:project-aaaaaaaa-9999-4000-8f01-466adbbccdde')
    expect(html).toContain('读取 4 · 帖子 2 · worker:project-aaaaaaaa-9999-4000-8f02-466adbbccdde')
    expect(html).toContain('读取 1 · 帖子 1')
    expect(html.match(/8f01-466adbbccdde/g)).toHaveLength(2)
    expect(html.match(/8f02-466adbbccdde/g)).toHaveLength(2)
  })
})
