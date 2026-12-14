import { describe, expect, it } from 'vitest'
import type { BoardAgentRef, BoardEdge } from './board-activity-data'
import {
  collectNodes,
  describeEdge,
  focusNeighborIds,
  INITIAL_NETWORK_VIEW,
  layoutNetwork,
  NETWORK_SCALE_MAX,
  NETWORK_SCALE_MIN,
  networkKeyAction,
  networkViewReducer,
} from './board-network-layout'

function ref(id: string, repo: string, name: string): BoardAgentRef {
  return { id, name, role: 'worker', repo, issue: '#484', task_id: 't-1', label: '' }
}

function edge(
  from: string,
  to: string,
  opts: {
    reads?: number
    distinct?: number
    returned?: number
    quotes?: number
    fromRef?: BoardAgentRef
    toRef?: BoardAgentRef
  },
): BoardEdge {
  return {
    from: opts.fromRef ?? ref(from, 'ai-daming/clickvibe', from),
    to: opts.toRef ?? ref(to, 'ai-daming/clickvibe', to),
    reads: opts.reads ?? 0,
    distinct_posts: opts.distinct ?? 0,
    returned_posts: opts.returned ?? 0,
    quotes: opts.quotes ?? 0,
  }
}

describe('collectNodes', () => {
  it('dedupes both sides and keeps a stable hash order', () => {
    const nodes = collectNodes([edge('a', 'b', {}), edge('b', 'a', {}), edge('c', 'b', {})])
    expect(nodes.map((node) => node.id).sort()).toEqual(['a', 'b', 'c'])
    const again = collectNodes([edge('a', 'b', {})])
    expect(again.map((node) => node.id)).toEqual(collectNodes([edge('a', 'b', {})]).map((node) => node.id))
  })
})

describe('layoutNetwork', () => {
  const edges = [
    edge('a', 'b', { reads: 3, distinct: 2, quotes: 1 }),
    edge('b', 'a', { reads: 1, distinct: 1 }),
    edge('c', 'a', { quotes: 2, fromRef: ref('c', 'ai-daming/other', 'C') }),
  ]
  const layout = layoutNetwork(edges, 640, 420)

  it('is deterministic for the same input', () => {
    expect(layoutNetwork(edges, 640, 420)).toEqual(layout)
  })

  it('places every node once inside the canvas, grouped by project arcs', () => {
    expect(layout.nodes).toHaveLength(3)
    for (const node of layout.nodes) {
      expect(node.x).toBeGreaterThanOrEqual(0)
      expect(node.x).toBeLessThanOrEqual(640)
      expect(node.y).toBeGreaterThanOrEqual(0)
      expect(node.y).toBeLessThanOrEqual(420)
    }
    const sameProject = layout.nodes.filter((node) => node.repo === 'ai-daming/clickvibe')
    expect(sameProject).toHaveLength(2)
    expect(new Set(layout.nodes.map((node) => node.color)).size).toBe(2)
    expect(layout.repoLabels.map((label) => label.repo).sort()).toEqual(['ai-daming/clickvibe', 'ai-daming/other'])
  })

  it('renders reads and quotes as independent directed paths', () => {
    const reads = layout.edges.filter((rendered) => rendered.kind === 'read')
    const quotes = layout.edges.filter((rendered) => rendered.kind === 'quote')
    expect(reads).toHaveLength(2)
    expect(reads.map((rendered) => [rendered.from.id, rendered.to.id])).toEqual([
      ['a', 'b'],
      ['b', 'a'],
    ])
    expect(quotes.map((rendered) => [rendered.from.id, rendered.to.id]).sort()).toEqual([
      ['a', 'b'],
      ['c', 'a'],
    ])
    // Directional curves never collapse into one line.
    expect(reads[0]?.path).not.toBe(reads[1]?.path)
  })

  it('skips zero-count kinds instead of drawing phantom links', () => {
    const empty = layoutNetwork([edge('a', 'b', {})], 640, 420)
    expect(empty.edges).toHaveLength(0)
    expect(empty.nodes).toHaveLength(2)
  })
})

describe('describeEdge', () => {
  it('states the direction and the distinct counts', () => {
    expect(describeEdge(edge('Ada', 'Bram', { reads: 3, distinct: 2, quotes: 1 }))).toBe(
      'Ada → Bram · 3 reads of 2 posts · 1 quote',
    )
    expect(describeEdge(edge('Ada', 'Bram', { reads: 1, distinct: 1 }))).toBe('Ada → Bram · 1 read of 1 post')
    expect(describeEdge(edge('Ada', 'Bram', {}))).toBe('Ada → Bram · no visible counts')
  })
})

describe('networkViewReducer', () => {
  it('zooms within bounds and resets', () => {
    let view = networkViewReducer(INITIAL_NETWORK_VIEW, { type: 'zoom', factor: 10 })
    expect(view.scale).toBe(NETWORK_SCALE_MAX)
    view = networkViewReducer(view, { type: 'zoom', factor: 1 / 100 })
    expect(view.scale).toBe(NETWORK_SCALE_MIN)
    view = networkViewReducer(view, { type: 'reset' })
    expect(view).toEqual(INITIAL_NETWORK_VIEW)
  })

  it('pans by deltas and tracks focus and kind visibility', () => {
    let view = networkViewReducer(INITIAL_NETWORK_VIEW, { type: 'pan', dx: 40, dy: -10 })
    expect(view).toMatchObject({ tx: 40, ty: -10 })
    view = networkViewReducer(view, { type: 'focus', id: 'worker:w-1' })
    expect(view.focus).toBe('worker:w-1')
    view = networkViewReducer(view, { type: 'setKinds', showReads: false, showQuotes: true })
    expect(view.showReads).toBe(false)
    view = networkViewReducer(view, { type: 'focus', id: undefined })
    expect(view.focus).toBeUndefined()
  })
})

describe('networkKeyAction keyboard equivalents', () => {
  it('maps arrows, zoom, reset and escape', () => {
    expect(networkKeyAction('ArrowLeft')).toEqual({ type: 'pan', dx: -48, dy: 0 })
    expect(networkKeyAction('ArrowUp')).toEqual({ type: 'pan', dx: 0, dy: -48 })
    expect(networkKeyAction('+')).toEqual({ type: 'zoom', factor: 1.25 })
    expect(networkKeyAction('-')).toEqual({ type: 'zoom', factor: 1 / 1.25 })
    expect(networkKeyAction('0')).toEqual({ type: 'reset' })
    expect(networkKeyAction('Escape')).toEqual({ type: 'focus', id: undefined })
    expect(networkKeyAction('a')).toBeUndefined()
  })
})

describe('focusNeighborIds', () => {
  it('keeps the focus agent and its direct counterparts', () => {
    const neighbors = focusNeighborIds([edge('a', 'b', {}), edge('c', 'd', {})], 'a')
    expect([...(neighbors as Set<string>)].sort()).toEqual(['a', 'b'])
    expect(focusNeighborIds([edge('a', 'b', {})], undefined)).toBeUndefined()
  })
})
