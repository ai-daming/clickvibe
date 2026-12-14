import { describe, expect, it } from 'vitest'
import { BOARD_CURSOR_PARAMS, boardScopeSearchParams } from './board-page'

/**
 * Scope change parameter contract: selecting a project or clearing back to
 * 全部项目 keeps every other view-specific filter (sort, agent, query, …)
 * but drops every scope-bound cursor, because a cursor handed out under one
 * scope is meaningless under another. The select uses replace: false
 * navigation, so the pre-change URL stays recoverable with browser back.
 */

function scopedParams(): URLSearchParams {
  const params = new URLSearchParams()
  // One cursor per board view that keeps one in the URL today.
  params.set('cursor', 'dir-9')
  params.set('out_cursor', 'out-9')
  params.set('in_cursor', 'in-9')
  params.set('before_cursor', 'before-9')
  params.set('readers_cursor', 'readers-9')
  params.set('quotes_cursor', 'quotes-9')
  // Retained view-specific filters.
  params.set('sort', 'asc')
  params.set('agent', 'agent:a1')
  params.set('q', '回放')
  return params
}

describe('board scope change parameters', () => {
  it('drops every board cursor param when selecting a project', () => {
    const next = boardScopeSearchParams(scopedParams(), 'alpha')
    expect(next.get('repo')).toBe('alpha')
    for (const cursor of BOARD_CURSOR_PARAMS) {
      expect(next.get(cursor)).toBeNull()
    }
  })

  it('clears the repo and drops every cursor when going back to all projects', () => {
    const params = scopedParams()
    params.set('repo', 'alpha')
    const next = boardScopeSearchParams(params, '')
    expect(next.get('repo')).toBeNull()
    for (const cursor of BOARD_CURSOR_PARAMS) {
      expect(next.get(cursor)).toBeNull()
    }
  })

  it('keeps view-specific filters across a scope change in both directions', () => {
    const params = scopedParams()
    params.set('repo', 'alpha')
    for (const next of [boardScopeSearchParams(params, 'beta'), boardScopeSearchParams(params, '')]) {
      expect(next.get('sort')).toBe('asc')
      expect(next.get('agent')).toBe('agent:a1')
      expect(next.get('q')).toBe('回放')
    }
  })

  it('does not mutate the current URL params', () => {
    const params = scopedParams()
    boardScopeSearchParams(params, 'alpha')
    expect(params.get('cursor')).toBe('dir-9')
    expect(params.get('repo')).toBeNull()
  })

  it('covers exactly the cursor params the board views use today', () => {
    expect([...BOARD_CURSOR_PARAMS]).toEqual([
      'cursor',
      'out_cursor',
      'in_cursor',
      'before_cursor',
      'readers_cursor',
      'quotes_cursor',
    ])
  })
})
