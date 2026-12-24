import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import DependencyGraph from './components/ops/DependencyGraph'
import { buildGraphModel, parseGraphRef } from './components/ops/dependencyGraphModel'
import type { Item } from './api/types'
import { makeItem } from './test/helpers'

// Issue #844: the shared dependency graph draws only the current scope's
// open items, connects them by dependency direction (solid known, orange
// dashed actual wait), keeps cross-project references external, preserves
// isolated open nodes, and marks unknown or failed dependency information
// instead of showing it as "no dependency".

afterEach(() => {
  vi.restoreAllMocks()
})

function item(id: string, patch: Partial<Item> = {}): Item {
  return makeItem({
    issue: { id, title: `工单 ${id}`, body: '' },
    status: 'running',
    ...patch,
  })
}

function renderGraph(items: Item[], props: Partial<Parameters<typeof DependencyGraph>[0]> = {}) {
  return render(
    <DependencyGraph
      items={items}
      error={null}
      stale={false}
      loading={false}
      now={1_000_000}
      onOpenIssue={vi.fn()}
      {...props}
    />,
  )
}

describe('dependency graph model (#844)', () => {
  it('excludes closed and delivered items from nodes and edges', () => {
    const model = buildGraphModel([
      item('1'),
      item('2', { status: 'closed', blocked_by: ['demo#1'] }),
      item('3', { status: 'cancelled' }),
    ])
    // Delivered/closed nodes (and their connected lines) disappear; other
    // open items — including cancelled ones — stay.
    expect(model.nodes.map((n) => n.item.issue.id)).toEqual(['1', '3'])
    expect(model.edges).toEqual([])
  })

  it('keeps an open isolated node with no edges', () => {
    const model = buildGraphModel([item('9')])
    expect(model.nodes).toHaveLength(1)
    expect(model.edges).toEqual([])
    expect(model.externals).toEqual([])
  })

  it('layers multi-upstream nodes below their upstreams and distinguishes waiting edges', () => {
    const model = buildGraphModel([
      item('a'),
      item('b'),
      item('c', { blocked_by: ['demo#a', 'demo#b'] }),
      item('d', { blocked_by: ['demo#c'], waiting_for: ['demo#c'] }),
    ])
    const byId = new Map(model.nodes.map((n) => [n.item.issue.id, n]))
    expect(byId.get('c')!.layer).toBe(1)
    expect(byId.get('d')!.layer).toBe(2)
    const wait = model.edges.find((e) => e.from === 'demo#c' && e.to === 'demo#d')
    expect(wait?.waiting).toBe(true)
    // a→c and b→c are plain known edges; a→w folded into the waiting edge.
    expect(model.edges.filter((e) => !e.waiting)).toHaveLength(2)
  })

  it('never maps an external same-number reference onto a local node', () => {
    const model = buildGraphModel([item('844'), item('x', { blocked_by: ['other#844'] })])
    expect(model.nodes.map((n) => n.item.issue.id)).toEqual(['844', 'x'])
    // The only edge points at the local node from the labelled external ref.
    expect(model.edges.map((e) => e.from)).toEqual(['other#844'])
    expect(model.nodes.every((n) => n.key !== 'other#844')).toBe(true)
    expect(model.externals).toHaveLength(1)
    expect(model.externals[0]).toMatchObject({ ref: { project: 'other', id: '844' } })
  })

  it('parses normalized refs and rejects unparseable ones', () => {
    expect(parseGraphRef('demo#12')).toEqual({ project: 'demo', id: '12' })
    expect(parseGraphRef('#12')).toBeNull()
    expect(parseGraphRef('demo#')).toBeNull()
  })

  it('marks unparseable references as unknown instead of dropping them silently', () => {
    const model = buildGraphModel([item('e', { blocked_by: ['garbage'] })])
    expect(model.edges).toEqual([])
    expect(model.unparsed).toHaveLength(1)
  })

  it('resolves downstream from upstream edges', () => {
    const model = buildGraphModel([item('u'), item('v', { blocked_by: ['demo#u'] })])
    const u = model.nodes.find((n) => n.item.issue.id === 'u')!
    expect(u.downstream.map((e) => e.to)).toEqual(['demo#v'])
  })
})

describe('dependency graph component (#844)', () => {
  it('renders open nodes, external chips and both line kinds', () => {
    renderGraph([
      item('a'),
      item('b', { blocked_by: ['demo#a'] }),
      item('w', { blocked_by: ['demo#a'], waiting_for: ['demo#a'] }),
      item('x', { blocked_by: ['other#844'] }),
    ])
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
    expect(screen.getByTestId('graph-node-demo#b')).toBeTruthy()
    expect(screen.getByTestId('graph-external-other#844')).toBeTruthy()
    expect(screen.getByTestId('graph-node-demo#x')).toBeTruthy()
    // The waiting pair draws exactly one edge and it is the dashed one.
    const waiting = document.querySelectorAll('[data-edge-waiting="true"]')
    expect(waiting).toHaveLength(1)
  })

  it('selecting a node shows upstream, downstream, wait reason and list-consistent team facts', () => {
    const now = Date.now()
    const rich = item('836', {
      status: 'blocked',
      waiting_for: ['demo#830'],
      blocked_by: ['demo#830'],
      run_seconds: 120,
      usage: {
        requests: 2,
        reported: 2,
        true_zero: 0,
        missing: 0,
        input_tokens: 10,
        output_tokens: 20,
        cache_read_tokens: 0,
        cache_write_tokens: 0,
      },
      progress: {
        stage: '',
        pulse: '',
        needs_action: false,
        active_at: new Date(now - 60_000).toISOString(),
        members: [{ role: 'worker', id: 'w1', state: 'running', activity: '等待', elapsed_seconds: 5 }],
      },
    })
    renderGraph([rich, item('830')])
    fireEvent.click(screen.getByTestId('graph-node-demo#836'))
    expect(screen.getByTestId('graph-detail')).toBeTruthy()
    expect(screen.getByTestId('detail-upstream')?.textContent).toContain('demo#830')
    expect(screen.getByTestId('detail-waiting')?.textContent).toContain('demo#830')
    expect(screen.getByTestId('detail-team')?.textContent).toContain('1 名成员在岗')
    const down = screen.getByTestId('detail-downstream')
    fireEvent.click(screen.getByTestId('graph-node-demo#830'))
    expect(screen.getByTestId('detail-downstream')?.textContent).toContain('demo#836')
    expect(down).toBeTruthy()
  })

  it('the team action does not change the selection', () => {
    const onOpenTeam = vi.fn()
    const onOpenIssue = vi.fn()
    renderGraph([item('1', { progress: { stage: '', pulse: '', needs_action: false, active_at: '', members: [{ role: 'worker', id: 'w1', state: 'running', activity: '', elapsed_seconds: 1 }] } })], {
      onOpenTeam,
      onOpenIssue,
    })
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    fireEvent.click(screen.getByTestId('detail-open-team'))
    expect(onOpenTeam).toHaveBeenCalledWith('demo', '1')
    expect(screen.getByTestId('graph-detail')).toBeTruthy()
    expect(onOpenIssue).not.toHaveBeenCalled()
  })

  it('a refresh failure keeps the previous nodes and marks the error', () => {
    const { rerender } = renderGraph([item('1')])
    rerender(
      <DependencyGraph
        items={[item('1')]}
        error="读取工单失败"
        stale
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
      />,
    )
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
    expect(screen.getByTestId('graph-node-demo#1')).toBeTruthy()
  })

  it('a selected item that closes and disappears drops the selection', () => {
    const onOpenIssue = vi.fn()
    const { rerender } = renderGraph([item('1')], { onOpenIssue })
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    expect(screen.getByTestId('graph-detail')).toBeTruthy()
    rerender(
      <DependencyGraph
        items={[]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={onOpenIssue}
      />,
    )
    expect(screen.queryByTestId('graph-detail')).toBeNull()
  })

  it('an item without returned dependency facts is not shown as 无依赖', () => {
    const noField = item('1') as Item
    delete (noField as Partial<Item>).blocked_by
    renderGraph([noField])
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    expect(screen.getByTestId('detail-upstream').textContent).toContain('依赖信息未返回')
  })
})
