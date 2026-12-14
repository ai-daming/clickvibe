import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import type { BoardAgentRef, BoardEdge } from './board-activity-data'
import { BoardNetwork, type BoardNetworkProps, edgesQueryFor, NetworkFailure } from './board-network-page'

const WORKER: BoardAgentRef = {
  id: 'worker:w-1',
  name: 'Ada',
  role: 'worker',
  repo: 'ai-daming/clickvibe',
  issue: '#484',
  task_id: 't-1',
  label: 'board',
}

const PEER: BoardAgentRef = { ...WORKER, id: 'reviewer:r-1', name: 'Bram', role: 'reviewer' }
const OTHER_PROJECT: BoardAgentRef = { ...WORKER, id: 'worker:w-2', name: 'Cara', repo: 'ai-daming/other' }

function edgePair(from: BoardAgentRef, to: BoardAgentRef, counts: { reads?: number; quotes?: number }): BoardEdge {
  return {
    from,
    to,
    reads: counts.reads ?? 0,
    distinct_posts: counts.reads === undefined ? 0 : Math.min(counts.reads, 2),
    returned_posts: counts.reads ?? 0,
    quotes: counts.quotes ?? 0,
  }
}

function makeCallbacks() {
  return {
    openPost: vi.fn(),
    openAgent: vi.fn(),
    openRead: vi.fn(),
    openPair: vi.fn(),
  }
}

const dataSource = {
  fetchEvents: vi.fn(),
  fetchEdges: vi.fn(),
}

function renderNetwork(props: Partial<BoardNetworkProps>, seed?: { key: string[]; data?: unknown; error?: Error }) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity, refetchOnMount: false, gcTime: Infinity } },
  })
  if (seed !== undefined) {
    if (seed.error !== undefined) {
      const cache = client.getQueryCache()
      const query = cache.build(client, { queryKey: seed.key })
      query.setState({ status: 'error', error: seed.error, fetchStatus: 'idle' })
    } else {
      client.setQueryData(seed.key, seed.data)
    }
  }
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <BoardNetwork dataSource={dataSource} callbacks={makeCallbacks()} {...props} />
    </QueryClientProvider>,
  )
}

const EDGES_KEY = (through?: string | undefined) => [
  'board-edges',
  '',
  '',
  '',
  through === undefined ? 'live' : through,
]

describe('BoardNetwork states', () => {
  it('renders a distinct loading state before the first page', () => {
    const markup = renderNetwork({})
    expect(markup).toContain('data-testid="board-network-loading"')
    expect(markup).toContain('Loading contact network…')
    expect(markup).toContain('data-testid="board-network-zoom-in"')
    expect(markup).toContain('data-mode="global"')
  })

  it('renders the before-first replay position without any request', () => {
    const markup = renderNetwork({ through: null })
    expect(markup).toContain('Replay is before the first event — 0 links, 0 reads, 0 quotes.')
    expect(markup).not.toContain('data-testid="board-network-loading"')
    expect(dataSource.fetchEdges).not.toHaveBeenCalled()
  })

  it('renders dashed reads and solid quotes as independent directed links', () => {
    const data = {
      pages: [
        {
          items: [edgePair(WORKER, PEER, { reads: 2 }), edgePair(PEER, WORKER, { quotes: 1 })],
          next_cursor: 'next-cursor-token',
          total: 7,
        },
      ],
      pageParams: [undefined],
    }
    const markup = renderNetwork({}, { key: EDGES_KEY(undefined), data })
    expect(markup).toContain('data-testid="board-network-edge"')
    expect(markup).toMatch(/data-kind="read"/)
    expect(markup).toMatch(/data-kind="quote"/)
    expect(markup).toMatch(/stroke-dasharray="6 4"/)
    expect(markup).toContain('data-testid="board-network-node"')
    expect(markup).toContain('data-id="worker:w-1"')
    expect(markup).toContain('data-testid="board-network-repo-label"')
    // Direction legend states both contract directions.
    expect(markup).toContain('read (reader → author)')
    expect(markup).toContain('quote (quoting author → source author)')
    // Pagination surface instead of silent truncation.
    expect(markup).toContain('data-testid="board-network-more"')
    expect(markup).toContain('Load more links')
    expect(markup).not.toContain('next-cursor-token')
  })

  it('says zero quotes plainly when only reads exist', () => {
    const data = {
      pages: [{ items: [edgePair(WORKER, PEER, { reads: 2 })], next_cursor: undefined, total: 1 }],
      pageParams: [undefined],
    }
    const markup = renderNetwork({}, { key: EDGES_KEY(undefined), data })
    expect(markup).toContain('0 quotes in this view — only reads link these agents.')
    expect(markup).not.toContain('Load more links')
  })

  it('shows an empty scope distinctly from a failure', () => {
    const markup = renderNetwork(
      {},
      { key: EDGES_KEY(undefined), data: { pages: [{ items: [], total: 0 }], pageParams: [undefined] } },
    )
    expect(markup).toContain('data-testid="board-network-empty"')
    expect(markup).toContain('No board contact edges in this scope yet.')
    expect(markup).toContain('0 quotes · 0 reads')
  })

  it('renders a single-line failure with a retry instead of empty results', () => {
    const markup = renderToStaticMarkup(
      <NetworkFailure error={new TypeError('timed out after 10s (request deadline)')} onRetry={() => {}} />,
    )
    expect(markup).toContain('data-testid="board-network-error"')
    expect(markup).toContain('Contact network load failed: timed out after 10s (request deadline)')
    expect(markup).toContain('Retry')
    expect(markup).not.toContain('No board contact edges')
    const server = renderToStaticMarkup(
      <NetworkFailure
        error={{ kind: 'server', status: 500, code: 'internal', message: 'read path failed' }}
        onRetry={() => {}}
      />,
    )
    expect(server).toContain('Contact network load failed: read path failed')
  })

  it('scopes the pair view and passes peer to the adapter query', () => {
    expect(edgesQueryFor({ repo: 'r', agent: WORKER.id, peer: PEER.id, limit: 50 })).toEqual({
      repo: 'r',
      agent: WORKER.id,
      peer: PEER.id,
      cursor: undefined,
      limit: 50,
      through: undefined,
    })
    expect(edgesQueryFor({ peer: PEER.id })).toEqual({
      repo: undefined,
      agent: undefined,
      peer: undefined,
      cursor: undefined,
      limit: undefined,
      through: undefined,
    })
    const markup = renderNetwork(
      { agent: WORKER.id, peer: PEER.id },
      {
        key: ['board-edges', '', WORKER.id, PEER.id, 'live'],
        data: {
          pages: [{ items: [edgePair(WORKER, PEER, { reads: 1 })], next_cursor: undefined, total: 1 }],
          pageParams: [undefined],
        },
      },
    )
    expect(markup).toContain('data-mode="pair"')
    expect(markup).toContain('Pair view: only links between the two selected agents are shown.')
  })

  it('renders the agent-scoped network header', () => {
    const markup = renderNetwork(
      { agent: WORKER.id },
      {
        key: ['board-edges', '', WORKER.id, '', 'live'],
        data: { pages: [{ items: [], total: 0 }], pageParams: [undefined] },
      },
    )
    expect(markup).toContain('data-mode="agent"')
    expect(markup).toContain('No contact edges involving this agent yet.')
  })
})

describe('BoardNetwork textual equivalents', () => {
  it('exposes focus, open-agent and edge drill as buttons', () => {
    const data = {
      pages: [
        {
          items: [edgePair(WORKER, PEER, { reads: 3 }), edgePair(OTHER_PROJECT, WORKER, { quotes: 2 })],
          next_cursor: undefined,
          total: 2,
        },
      ],
      pageParams: [undefined],
    }
    const markup = renderNetwork({}, { key: EDGES_KEY(undefined), data })
    expect(markup).toContain('data-testid="board-network-text"')
    expect(markup).toContain('data-testid="board-network-node-focus"')
    expect(markup).toContain('data-testid="board-network-node-open"')
    expect(markup).toContain('data-testid="board-network-edge-open"')
    expect(markup).toContain('Ada → Bram · 3 reads of 2 posts')
    expect(markup).toContain('Cara → Ada · 2 quotes')
    expect(markup).toContain('open pair record')
    expect(markup).toContain('Agents (3)')
    expect(markup).toContain('ai-daming/other')
  })
})
