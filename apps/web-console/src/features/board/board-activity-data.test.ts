import { describe, expect, it } from 'vitest'
import type { BoardEvent, BoardEventPage, BoardEventQuery } from './board-activity-data'
import {
  eventQueryForScope,
  formatEventTime,
  formatTotal,
  observeSearchParams,
  returnedPostsOf,
  scopeFor,
  scopeKeyFor,
} from './board-activity-data'

const AGENT = {
  id: 'worker:w-1',
  name: 'Ada',
  role: 'worker',
  repo: 'ai-daming/clickvibe',
  issue: 'ai-daming/clickvibe#484',
  task_id: 't-1',
  label: 'label-a',
}

const OTHER = { ...AGENT, id: 'reviewer:r-1', name: 'Bram', role: 'reviewer' }

function event(overrides: Partial<BoardEvent> = {}): BoardEvent {
  return {
    event_key: 'evt-1',
    kind: 'read',
    at: '2026-02-10T10:30:00.123456789Z',
    actor: AGENT,
    returned_posts: [],
    ...overrides,
  }
}

describe('scopeFor', () => {
  it('derives global, personal and pair scope from the opaque ids', () => {
    expect(scopeFor(undefined, undefined)).toEqual({ view: 'global' })
    expect(scopeFor('', '')).toEqual({ view: 'global' })
    expect(scopeFor('worker:w-1', undefined)).toEqual({ view: 'personal', agent: 'worker:w-1' })
    expect(scopeFor('worker:w-1', 'reviewer:r-1')).toEqual({ view: 'pair', agent: 'worker:w-1', peer: 'reviewer:r-1' })
    // Peer without agent falls back to global: peer requires agent.
    expect(scopeFor(undefined, 'reviewer:r-1')).toEqual({ view: 'global' })
  })
})

describe('eventQueryForScope', () => {
  it('scopes the query per view and keeps filters explicit', () => {
    expect(eventQueryForScope({ view: 'global' }, { sort: 'asc' })).toEqual({
      sort: 'asc',
      limit: undefined,
      repo: undefined,
    })
    expect(
      eventQueryForScope(
        { view: 'personal', agent: 'worker:w-1' },
        { sort: 'desc', kind: 'read', direction: 'incoming', limit: 30, repo: 'r' },
      ),
    ).toEqual({
      sort: 'desc',
      limit: 30,
      repo: 'r',
      agent: 'worker:w-1',
      kind: 'read',
      direction: 'incoming',
    })
    expect(
      eventQueryForScope(
        { view: 'pair', agent: 'worker:w-1', peer: 'reviewer:r-1' },
        { sort: 'asc', direction: 'own' },
      ),
    ).toEqual({ sort: 'asc', limit: undefined, repo: undefined, agent: 'worker:w-1', peer: 'reviewer:r-1' })
  })
})

describe('scopeKeyFor', () => {
  it('separates scope, repo, kind and direction in the guard key', () => {
    expect(scopeKeyFor({ view: 'global' })).toBe('|global|all|-')
    expect(scopeKeyFor({ view: 'personal', agent: 'a' }, { repo: 'r', kind: 'read', direction: 'own' })).toBe(
      'r|personal|a|read|own',
    )
    expect(scopeKeyFor({ view: 'pair', agent: 'a', peer: 'b' }, { repo: 'r' })).toBe('r|pair|a|b|all|-')
  })
})

describe('observeSearchParams', () => {
  it('serializes only defined values and passes cursors through untouched', () => {
    const query: BoardEventQuery = { sort: 'asc', repo: 'ai-daming/clickvibe', cursor: 'opaque==', limit: 30 }
    const params = observeSearchParams(query)
    expect(params.get('repo')).toBe('ai-daming/clickvibe')
    expect(params.get('cursor')).toBe('opaque==')
    expect(params.get('limit')).toBe('30')
    expect(params.get('agent')).toBeNull()
    expect(params.get('peer')).toBeNull()
    expect([...params.keys()].sort()).toEqual(['cursor', 'limit', 'repo', 'sort'])
  })
})

describe('formatEventTime', () => {
  it('renders RFC3339 textually without Date parsing', () => {
    expect(formatEventTime('2026-02-10T10:30:00.123456789Z')).toBe('2026-02-10 10:30:00')
    expect(formatEventTime('2026-02-10T10:30:00Z')).toBe('2026-02-10 10:30:00')
    expect(formatEventTime('not-a-timestamp')).toBe('not-a-timestamp')
  })
})

describe('returnedPostsOf', () => {
  it('normalizes null returned_posts to an empty array', () => {
    const nilEvent = event({ returned_posts: null as unknown as BoardEvent['returned_posts'] })
    expect(returnedPostsOf(nilEvent)).toEqual([])
    expect(
      returnedPostsOf(event({ returned_posts: [{ id: 7, author: OTHER, published_at: '2026-02-10T10:00:00Z' }] })),
    ).toHaveLength(1)
  })
})

describe('formatTotal', () => {
  it('renders unknown totals as a dash', () => {
    expect(formatTotal(12)).toBe('12')
    expect(formatTotal(undefined)).toBe('–')
    expect(formatTotal(-1)).toBe('–')
  })
})

describe('event page envelope', () => {
  it('keeps items, next_cursor and total separate', () => {
    const page: BoardEventPage = { items: [event()], next_cursor: 'c2', total: 61 }
    expect(page.items).toHaveLength(1)
    expect(page.next_cursor).toBe('c2')
    expect(page.total).toBe(61)
  })
})
