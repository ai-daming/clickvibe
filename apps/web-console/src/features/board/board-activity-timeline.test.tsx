import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import type { BoardAgentRef, BoardEvent, BoardPostRef } from './board-activity-data'
import {
  ActivityFilterBar,
  describeEvent,
  type EventSummary,
  EventTimeline,
  pairCounts,
  pairSide,
} from './board-activity-timeline'

const WORKER: BoardAgentRef = {
  id: 'worker:w-1',
  name: 'Ada',
  role: 'worker',
  repo: 'ai-daming/clickvibe',
  issue: '#484',
  task_id: 't-1',
  label: 'board',
}

const REVIEWER: BoardAgentRef = {
  ...WORKER,
  id: 'reviewer:r-1',
  name: 'Bram',
  role: 'reviewer',
  repo: 'ai-daming/other',
}

function post(id: number, author: BoardAgentRef): BoardPostRef {
  return { id, author, published_at: '2026-02-10T09:00:00Z' }
}

function event(overrides: Partial<BoardEvent>): BoardEvent {
  return {
    event_key: 'evt-1',
    kind: 'post',
    at: '2026-02-10T10:30:00.500Z',
    actor: WORKER,
    post: post(11, WORKER),
    returned_posts: [],
    ...overrides,
  }
}

const GLOBAL = { view: 'global' } as const
const PERSONAL = { view: 'personal', agent: WORKER.id } as const
const PAIR = { view: 'pair', agent: WORKER.id, peer: REVIEWER.id } as const

describe('describeEvent directional labels', () => {
  it('labels posts, reads and quotes by the actual records', () => {
    expect(describeEvent(event({}), GLOBAL)).toEqual({
      kindLabel: 'Post',
      direction: undefined,
      summary: 'Ada posted a message',
      primary: { label: 'Open post', target: { kind: 'post', id: 11 } },
    } satisfies EventSummary)
    const read = describeEvent(
      event({
        kind: 'read',
        actor: REVIEWER,
        read_id: 42,
        post: undefined,
        returned_posts: [post(11, WORKER), post(12, WORKER), post(13, REVIEWER)],
      }),
      GLOBAL,
    )
    expect(read.summary).toBe('Bram read 3 returned posts')
    expect(read.primary).toEqual({ label: 'Open read detail', target: { kind: 'read', id: 42 } })
    const quote = describeEvent(
      event({ kind: 'quote', actor: REVIEWER, post: post(20, REVIEWER), target: post(11, WORKER) }),
      GLOBAL,
    )
    expect(quote.summary).toBe("Bram quoted Ada's post")
    expect(quote.primary).toEqual({ label: 'Open quoting post', target: { kind: 'post', id: 20 } })
  })

  it('splits own activity from incoming relative to the selected agent', () => {
    const own = describeEvent(event({}), PERSONAL)
    expect(own.direction).toBe('own')
    expect(own.summary).toBe('You posted a message')
    const incomingRead = describeEvent(
      event({ kind: 'read', actor: REVIEWER, read_id: 7, post: undefined, returned_posts: [post(11, WORKER)] }),
      PERSONAL,
    )
    expect(incomingRead.direction).toBe('incoming')
    expect(incomingRead.summary).toBe('Bram read 1 returned post')
    const ownQuote = describeEvent(event({ kind: 'quote', target: post(5, REVIEWER) }), PERSONAL)
    expect(ownQuote.direction).toBe('own')
    expect(ownQuote.summary).toBe("You quoted Bram's post")
    const incomingQuote = describeEvent(
      event({ kind: 'quote', actor: REVIEWER, post: post(30, REVIEWER), target: post(11, WORKER) }),
      PERSONAL,
    )
    expect(incomingQuote.direction).toBe('incoming')
    expect(incomingQuote.summary).toBe('Bram quoted your post')
  })

  it('names both sides of a pair read and keeps quotes directional', () => {
    const forward = describeEvent(
      event({ kind: 'read', read_id: 9, post: undefined, returned_posts: [post(5, REVIEWER), post(6, REVIEWER)] }),
      PAIR,
    )
    expect(forward.summary).toBe("Ada read 2 returned posts of Bram's posts")
    const reverse = describeEvent(
      event({ kind: 'read', actor: REVIEWER, read_id: 10, post: undefined, returned_posts: [post(11, WORKER)] }),
      PAIR,
    )
    expect(reverse.summary).toBe("Bram read 1 returned post of Ada's posts")
    const reverseQuote = describeEvent(
      event({ kind: 'quote', actor: REVIEWER, post: post(30, REVIEWER), target: post(11, WORKER) }),
      PAIR,
    )
    expect(reverseQuote.summary).toBe("Bram quoted Ada's post")
    const forwardQuote = describeEvent(event({ kind: 'quote', target: post(5, REVIEWER) }), PAIR)
    expect(forwardQuote.summary).toBe("Ada quoted Bram's post")
  })

  it('keeps zero-return reads truthful', () => {
    const read = describeEvent(event({ kind: 'read', read_id: 1, post: undefined, returned_posts: [] }), GLOBAL)
    expect(read.summary).toBe('Ada read 0 returned posts')
  })
})

describe('pairSide', () => {
  it('places the selected agent left and the peer right', () => {
    expect(pairSide(event({}), PAIR)).toBe('left')
    expect(pairSide(event({ actor: REVIEWER }), PAIR)).toBe('right')
    expect(pairSide(event({}), PERSONAL)).toBe('left')
  })
})

describe('pairCounts', () => {
  it('counts reads and quotes per direction over the given records only', () => {
    const events = [
      event({ event_key: 'a' }),
      event({ event_key: 'b', kind: 'read', read_id: 1, post: undefined }),
      event({ event_key: 'c', actor: REVIEWER, kind: 'read', read_id: 2, post: undefined }),
      event({ event_key: 'd', actor: REVIEWER, kind: 'quote', post: post(30, REVIEWER), target: post(11, WORKER) }),
      event({ event_key: 'e', kind: 'quote', target: post(5, REVIEWER) }),
    ]
    expect(pairCounts(events, PAIR)).toEqual({ forwardReads: 1, forwardQuotes: 1, reverseReads: 1, reverseQuotes: 1 })
    expect(pairCounts([], PAIR)).toEqual({ forwardReads: 0, forwardQuotes: 0, reverseReads: 0, reverseQuotes: 0 })
  })
})

describe('EventTimeline rendering', () => {
  const callbacks = {
    openPost: vi.fn(),
    openAgent: vi.fn(),
    openRead: vi.fn(),
  }

  it('renders empty state distinctly', () => {
    const markup = renderToStaticMarkup(<EventTimeline events={[]} scope={GLOBAL} order="asc" callbacks={callbacks} />)
    expect(markup).toContain('board-timeline-empty')
    expect(markup).toContain('No events in this range yet.')
  })

  it('renders kind, direction badge, time and open targets as plain text', () => {
    const events = [
      event({}),
      event({
        event_key: 'evt-2',
        kind: 'read',
        actor: REVIEWER,
        read_id: 42,
        post: undefined,
        returned_posts: [post(11, WORKER)],
      }),
    ]
    const markup = renderToStaticMarkup(
      <EventTimeline events={events} scope={PERSONAL} order="asc" callbacks={callbacks} />,
    )
    expect(markup).toContain('data-kind="post"')
    expect(markup).toContain('data-kind="read"')
    expect(markup).toContain('Own activity')
    expect(markup).toContain('From others')
    expect(markup).toContain('2026-02-10T10:30:00.500Z')
    expect(markup).toContain('Open read detail')
    expect(markup).toContain('Returned in order:')
    expect(markup).toContain('#11')
    expect(markup).not.toContain('<script')
  })

  it('marks the replay highlight row and reverses order for desc browsing', () => {
    const events = [event({}), event({ event_key: 'evt-2' })]
    const asc = renderToStaticMarkup(
      <EventTimeline events={events} scope={GLOBAL} order="asc" highlightEventKey="evt-2" callbacks={callbacks} />,
    )
    expect(asc).toContain('data-highlight="true"')
    const desc = renderToStaticMarkup(
      <EventTimeline events={events} scope={GLOBAL} order="desc" callbacks={callbacks} />,
    )
    expect(desc.indexOf('evt-2')).toBeLessThan(desc.indexOf('evt-1'))
    expect(desc).not.toContain('data-highlight')
  })

  it('sides pair rows and renders directional summaries', () => {
    const markup = renderToStaticMarkup(
      <EventTimeline
        events={[event({}), event({ event_key: 'evt-2', actor: REVIEWER })]}
        scope={PAIR}
        order="asc"
        callbacks={callbacks}
      />,
    )
    expect(markup).toContain('data-side="left"')
    expect(markup).toContain('data-side="right"')
    expect(markup).toContain('Bram posted a message')
  })
})

describe('ActivityFilterBar', () => {
  it('renders kind chips with pressed state', () => {
    const markup = renderToStaticMarkup(
      <ActivityFilterBar kinds={['all', 'post', 'read', 'quote']} kind="read" onKind={() => {}} />,
    )
    expect(markup).toContain('data-testid="board-kind-read"')
    expect(markup).toMatch(/aria-pressed="true"[^>]*>Read/)
    expect(markup).toMatch(/aria-pressed="false"[^>]*>Quote/)
  })

  it('renders the personal direction switch only when given', () => {
    const withDirections = renderToStaticMarkup(
      <ActivityFilterBar
        kinds={['all']}
        kind="all"
        onKind={() => {}}
        directions={['all', 'own', 'incoming']}
        direction="own"
        onDirection={() => {}}
      />,
    )
    expect(withDirections).toContain('board-direction-own')
    expect(withDirections).toContain('From others')
    const without = renderToStaticMarkup(<ActivityFilterBar kinds={['all']} kind="all" onKind={() => {}} />)
    expect(without).not.toContain('board-direction')
  })
})
