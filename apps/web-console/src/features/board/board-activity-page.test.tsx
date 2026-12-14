import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import type { BoardAgentRef, BoardEvent } from './board-activity-data'
import { BOARD_EVENT_PAGE_LIMIT, BoardActivity, type BoardActivityProps, ReplayControls } from './board-activity-page'
import { createReplayState, replayReducer } from './board-activity-replay'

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

function event(eventKey: string): BoardEvent {
  return {
    event_key: eventKey,
    kind: 'post',
    at: '2026-02-10T10:30:00Z',
    actor: WORKER,
    returned_posts: [],
    post: { id: 1, author: WORKER, published_at: '2026-02-10T10:30:00Z' },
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

const REPO = 'ai-daming/clickvibe'

function scopeKey(scopeView: string, kind = 'all', direction = '-') {
  return `${REPO}|${scopeView}|${kind}|${direction}`
}

function renderActivity(props: Partial<BoardActivityProps>, seed?: { key: string[]; data: unknown }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  if (seed !== undefined) client.setQueryData(seed.key, seed.data)
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <BoardActivity repo={REPO} dataSource={dataSource} callbacks={makeCallbacks()} {...props} />
    </QueryClientProvider>,
  )
}

describe('BoardActivity global timeline', () => {
  it('renders a distinct loading state before the first page', () => {
    const markup = renderActivity({})
    expect(markup).toContain('data-testid="board-browse-loading"')
    expect(markup).toContain('Loading timeline…')
    expect(markup).toContain('data-testid="board-mode-replay"')
    expect(markup).toContain('data-testid="board-kind-quote"')
  })

  it('renders loaded events with totals and a pagination affordance, never silently truncated', () => {
    const key = ['board-events', scopeKey('global'), 'browse']
    const markup = renderActivity(
      {},
      {
        key,
        data: {
          pages: [
            {
              items: [event('evt-b'), event('evt-a')],
              next_cursor: 'cursor-2',
              total: 61,
            },
          ],
          pageParams: [undefined],
        },
      },
    )
    expect(markup).toContain('data-testid="board-browse-total"')
    expect(markup).toContain('2 loaded · 61 total')
    expect(markup).toContain('data-event-key="evt-b"')
    expect(markup).toContain('data-testid="board-browse-more"')
    expect(markup).toContain('Load older events')
    expect(markup).not.toContain('cursor-2')
  })

  it('tells an empty scope apart from a filtered empty scope', () => {
    const key = ['board-events', scopeKey('global'), 'browse']
    const empty = renderActivity({}, { key, data: { pages: [{ items: [], total: 0 }], pageParams: [undefined] } })
    expect(empty).toContain('No board events in this scope yet.')
  })

  it('renders the pair scope header for agent + peer without the personal direction switch', () => {
    const markup = renderActivity({ agent: WORKER.id, peer: PEER.id })
    expect(markup).toContain('data-scope="pair"')
    expect(markup).toContain('Pair record')
    // The wire contract keeps direction=own|incoming personal-only.
    expect(markup).not.toContain('data-testid="board-direction-own"')
  })

  it('renders the personal scope with the direction switch', () => {
    const markup = renderActivity({ agent: WORKER.id })
    expect(markup).toContain('data-scope="personal"')
    expect(markup).toContain('Personal footprint')
    expect(markup).toContain('data-testid="board-direction-incoming"')
  })
})

describe('ReplayControls', () => {
  function playingState() {
    let state = createReplayState('k')
    state = replayReducer(state, { type: 'loadStarted', scopeKey: 'k', cursor: undefined })
    state = replayReducer(state, {
      type: 'pageLoaded',
      scopeKey: 'k',
      cursor: undefined,
      page: { items: [event('evt-1'), event('evt-2'), event('evt-3')], next_cursor: undefined, total: 45 },
    })
    state = replayReducer(state, { type: 'play' })
    state = replayReducer(state, { type: 'tick' })
    return state
  }

  it('renders position, time, speed and a bounded seek slider', () => {
    const state = playingState()
    const markup = renderToStaticMarkup(
      <ReplayControls
        state={state}
        position={1}
        sliderMax={45}
        currentTime={state.events[0]?.at}
        onTogglePlay={() => {}}
        onPrev={() => {}}
        onNext={() => {}}
        onSeek={() => {}}
        onSpeed={() => {}}
      />,
    )
    expect(markup).toContain('1 / 45')
    expect(markup).toContain('2026-02-10 10:30:00')
    expect(markup).toContain('aria-label="Replay position"')
    expect(markup).toMatch(/aria-label="Pause replay"/)
    expect(markup).toContain('aria-label="Previous event"')
    expect(markup).toContain('aria-label="Next event"')
    expect(markup).toMatch(/max="45"/)
    expect(markup).toMatch(/aria-pressed="true"[^>]*>1×/)
    expect(markup).toContain('data-testid="board-replay-speed-4"')
  })

  it('disables stepping back at position zero and shows the seek progress', () => {
    const state = createReplayState('k')
    const markup = renderToStaticMarkup(
      <ReplayControls
        state={{ ...state, loading: true, seekTarget: 30 }}
        position={0}
        sliderMax={0}
        currentTime={undefined}
        onTogglePlay={() => {}}
        onPrev={() => {}}
        onNext={() => {}}
        onSeek={() => {}}
        onSpeed={() => {}}
      />,
    )
    expect(markup).toMatch(/data-testid="board-replay-prev"[^>]*disabled=""/)
    expect(markup).toContain('aria-label="Play replay"')
    expect(markup).toContain('Seeking…')
    expect(markup).toContain('0 / 0')
    expect(markup).toContain('–')
  })
})

describe('page limit', () => {
  it('keeps pages bounded', () => {
    expect(BOARD_EVENT_PAGE_LIMIT).toBeLessThanOrEqual(100)
  })
})
