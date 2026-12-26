import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import DependencyGraph from './components/ops/DependencyGraph'
import { buildGraphLayout } from './components/ops/dependencyGraphLayout'
import { buildGraphModel } from './components/ops/dependencyGraphModel'
import type { Item } from './api/types'
import { makeItem } from './test/helpers'

// Issue #960 regression: the v1.31.2 grouped dependency-tree layout and the
// full-lineage hover/keyboard trace return on top of the #844 data contract.
// Covered here: grouped stages with priority ordering and counts, the
// 独立工单 grid and the all-independent flat view, the status strip with the
// running cue and direct counts, the hover/focus ancestor/descendant trace
// with dimming and cleanup, keyboard selection/Escape clearing, the team
// action leaving the selection alone, cycles, and refresh/failure handling.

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
      onOpenTeam={vi.fn()}
      {...props}
    />,
  )
}

const nodeIds = (container: HTMLElement): string[] =>
  [...container.querySelectorAll('[data-testid^="graph-node-"]')].map(
    (el) => el.getAttribute('data-testid')!.slice('graph-node-'.length),
  )

describe('dependency graph grouped layout (#960)', () => {
  it('splits the 25-item fixture into two trees plus the 独立工单 grid, urgent tree first', () => {
    // Spec fixture: 20 standalone items first, chains 21→22→23 and 24→25.
    const items = [
      ...Array.from({ length: 20 }, (_, i) => item(String(i + 1), { status: 'done' })),
      item('21', { status: 'running', blocked_by: [] }),
      item('22', { status: 'done', blocked_by: ['demo#21'] }),
      item('23', { status: 'done', blocked_by: ['demo#22'] }),
      item('24', { status: 'done', blocked_by: [] }),
      item('25', { status: 'done', blocked_by: ['demo#24'] }),
    ]
    const { container } = renderGraph(items)

    const summary = screen.getByTestId('graph-summary')
    expect(summary.textContent).toContain('5 个关联工单')
    expect(summary.textContent).toContain('3 条依赖边')
    expect(summary.textContent).toContain('20 个独立工单')

    // Two clearly separated stages; the tree with a running item first.
    expect(screen.getByTestId('graph-group-0')).toBeTruthy()
    expect(screen.getByTestId('graph-group-1')).toBeTruthy()
    expect(nodeIds(screen.getByTestId('graph-group-0'))).toContain('demo#21')
    expect(nodeIds(screen.getByTestId('graph-group-1'))).toContain('demo#24')

    // Independent items sit in their own grid, not in a tree column.
    const isolated = screen.getByTestId('graph-isolated-grid')
    expect(nodeIds(isolated)).toContain('demo#1')
    expect(nodeIds(isolated)).toHaveLength(20)
    expect(screen.getByTestId('graph-isolated').textContent).toContain('独立工单（20）')

    // Edges keep their direction and waiting styling hooks.
    const edge = container.querySelector('[data-edge-from="demo#21"][data-edge-to="demo#22"]')
    expect(edge).toBeTruthy()
  })

  it('renders one flat grid when the graph has no in-graph edge at all', () => {
    const { container } = renderGraph([item('1'), item('2'), item('3')])
    expect(screen.queryByTestId('graph-summary')).toBeNull()
    expect(screen.getByTestId('graph-flat')).toBeTruthy()
    expect(nodeIds(container)).toEqual(['demo#1', 'demo#2', 'demo#3'])
    // Cards keep the team entry and selection in the flat view too.
    fireEvent.click(screen.getByTestId('node-select-demo#2'))
    expect(screen.getByTestId('detail-id').textContent).toBe('#2')
    expect(screen.getByTestId('node-team-button-demo#1')).toBeTruthy()
  })

  it('shows the status strip, running cue and direct counts on each card', () => {
    const items = [
      item('1', { status: 'running' }),
      item('2', { status: 'done', blocked_by: ['demo#1'] }),
      item('3', { status: 'done', blocked_by: ['demo#2'] }),
    ]
    const { container } = renderGraph(items)
    expect(screen.getByTestId('node-statusbar-demo#1')).toBeTruthy()
    expect(screen.getByTestId('node-running-demo#1')).toBeTruthy()
    expect(screen.queryByTestId('node-running-demo#2')).toBeNull()
    expect(screen.getByTestId('node-degrees-demo#1').textContent).toBe('↓1')
    expect(screen.getByTestId('node-degrees-demo#2').textContent).toBe('↑1 ↓1')
    expect(screen.getByTestId('node-degrees-demo#3').textContent).toBe('↑1')
    // Three edges → three rendered paths.
    expect(container.querySelectorAll('path[data-edge-from]').length).toBe(2)
  })
})

describe('dependency graph lineage trace (#960)', () => {
  // A→B→C→D→E with the side branch C→F, plus an unrelated chain G→H.
  const chain = [
    item('1', { status: 'done' }),
    item('2', { status: 'done', blocked_by: ['demo#1'] }),
    item('3', { status: 'done', blocked_by: ['demo#2'] }),
    item('4', { status: 'done', blocked_by: ['demo#3'] }),
    item('5', { status: 'done', blocked_by: ['demo#4'] }),
    item('6', { status: 'done', blocked_by: ['demo#3'] }),
    item('7', { status: 'done' }),
    item('8', { status: 'done', blocked_by: ['demo#7'] }),
  ]

  it('highlights the full ancestor/descendant lineage on hover and dims the rest', () => {
    const { container } = renderGraph(chain)
    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#3'))

    expect(screen.getByTestId('graph-node-demo#3').getAttribute('data-hl')).toBe('self')
    expect(screen.getByTestId('graph-node-demo#1').getAttribute('data-hl')).toBe('up')
    expect(screen.getByTestId('graph-node-demo#2').getAttribute('data-hl')).toBe('up')
    expect(screen.getByTestId('graph-node-demo#4').getAttribute('data-hl')).toBe('down')
    expect(screen.getByTestId('graph-node-demo#5').getAttribute('data-hl')).toBe('down')
    expect(screen.getByTestId('graph-node-demo#6').getAttribute('data-hl')).toBe('down')
    expect(screen.getByTestId('graph-node-demo#7').getAttribute('data-hl')).toBe('dim')
    expect(screen.getByTestId('graph-node-demo#8').getAttribute('data-hl')).toBe('dim')

    // Edges: every upstream and downstream line distinguishable, unrelated dimmed.
    expect(container.querySelector('[data-edge-from="demo#1"][data-edge-to="demo#2"]')!.getAttribute('data-edge-state')).toBe('up')
    expect(container.querySelector('[data-edge-from="demo#3"][data-edge-to="demo#6"]')!.getAttribute('data-edge-state')).toBe('down')
    expect(container.querySelector('[data-edge-from="demo#7"][data-edge-to="demo#8"]')!.getAttribute('data-edge-state')).toBe('dim')
  })

  it('clears the trace on mouse leave without losing the clicked selection', () => {
    renderGraph(chain)
    fireEvent.click(screen.getByTestId('node-select-demo#3'))
    expect(screen.getByTestId('detail-id').textContent).toBe('#3')

    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#5'))
    expect(screen.getByTestId('graph-node-demo#3').getAttribute('data-hl')).toBe('up')
    // The clicked detail stays during the temporary trace.
    expect(screen.getByTestId('detail-id').textContent).toBe('#3')

    fireEvent.mouseLeave(screen.getByTestId('graph-node-demo#5'))
    expect(screen.getByTestId('graph-node-demo#5').getAttribute('data-hl')).toBeNull()
    expect(screen.getByTestId('graph-node-demo#3').getAttribute('data-hl')).toBeNull()
    expect(screen.getByTestId('detail-id').textContent).toBe('#3')
  })

  it('traces the lineage from keyboard focus and clears on blur; Escape clears selection', () => {
    const { container } = renderGraph(chain)
    fireEvent.focus(screen.getByTestId('graph-node-demo#4'))
    expect(screen.getByTestId('graph-node-demo#2').getAttribute('data-hl')).toBe('up')
    // #6 hangs off #3 as a sibling branch: not an ancestor/descendant of #4.
    expect(screen.getByTestId('graph-node-demo#6').getAttribute('data-hl')).toBe('dim')
    expect(container.querySelector('[data-edge-from="demo#4"][data-edge-to="demo#5"]')!.getAttribute('data-edge-state')).toBe('down')

    fireEvent.blur(screen.getByTestId('graph-node-demo#4'))
    expect(screen.getByTestId('graph-node-demo#2').getAttribute('data-hl')).toBeNull()

    fireEvent.click(screen.getByTestId('node-select-demo#3'))
    expect(screen.getByTestId('graph-detail')).toBeTruthy()
    fireEvent.keyDown(screen.getByTestId('graph-node-demo#3'), { key: 'Escape' })
    expect(screen.queryByTestId('graph-detail')).toBeNull()
  })

  it('survives a cycle: layout completes, the cycle traces, the other tree stays operable', () => {
    const items = [
      item('1', { status: 'done', blocked_by: ['demo#3'] }),
      item('2', { status: 'done', blocked_by: ['demo#1'] }),
      item('3', { status: 'done', blocked_by: ['demo#2'] }),
      item('4', { status: 'done' }),
      item('5', { status: 'done', blocked_by: ['demo#4'] }),
    ]
    const { container } = renderGraph(items)
    expect(container.querySelectorAll('[data-testid^="graph-node-"]').length).toBe(5)
    expect(screen.getByTestId('graph-summary').textContent).toContain('4 条依赖边')

    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#1'))
    // In the cycle every node is both an ancestor and a descendant of #1;
    // the upstream classification wins (as in v1.31.2), nothing hangs.
    expect(screen.getByTestId('graph-node-demo#3').getAttribute('data-hl')).toBe('up')
    expect(screen.getByTestId('graph-node-demo#2').getAttribute('data-hl')).toBe('up')
    fireEvent.mouseLeave(screen.getByTestId('graph-node-demo#1'))

    // The second tree is unaffected and still selectable.
    fireEvent.click(screen.getByTestId('node-select-demo#4'))
    expect(screen.getByTestId('detail-id').textContent).toBe('#4')
  })
})

describe('dependency graph data flow (#960)', () => {
  it('keeps the selection off the selected card when another card opens its team', () => {
    const onOpenTeam = vi.fn()
    const items = [
      item('1', { status: 'done' }),
      item('2', { status: 'done', blocked_by: ['demo#1'] }),
    ]
    renderGraph(items, { onOpenTeam })
    fireEvent.click(screen.getByTestId('node-select-demo#1'))
    fireEvent.click(screen.getByTestId('node-team-button-demo#2'))
    expect(onOpenTeam).toHaveBeenCalledWith('demo', '2')
    expect(screen.getByTestId('detail-id').textContent).toBe('#1')
  })

  it('moves a node into the 独立工单 grid when refresh removes its last in-graph edge', async () => {
    const items = [item('1'), item('2', { blocked_by: ['demo#1'] })]
    const { container, rerender } = render(
      <DependencyGraph items={items} error={null} stale={false} loading={false} now={1_000_000} onOpenIssue={vi.fn()} onOpenTeam={vi.fn()} />,
    )
    expect(screen.getByTestId('graph-summary')).toBeTruthy()
    fireEvent.click(screen.getByTestId('node-select-demo#1'))
    expect(screen.getByTestId('detail-id').textContent).toBe('#1')

    rerender(
      <DependencyGraph
        items={[item('1'), item('2', { blocked_by: ['demo#1'] }), item('3')]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
        onOpenTeam={vi.fn()}
      />,
    )
    rerender(
      <DependencyGraph
        items={[item('2')]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
        onOpenTeam={vi.fn()}
      />,
    )
    await waitFor(() => expect(screen.queryByTestId('graph-detail')).toBeNull())
    // All-independent now: flat grid, no tree summary.
    expect(screen.queryByTestId('graph-summary')).toBeNull()
    expect(screen.getByTestId('graph-flat')).toBeTruthy()
    expect(nodeIds(container)).toEqual(['demo#2'])
  })

  it('reports a failed refresh as stale data instead of a zero-dependency graph', () => {
    const items = [item('1'), item('2', { blocked_by: ['demo#1'] })]
    const { container } = renderGraph(items, { error: 'items fetch failed', stale: true })
    expect(screen.getByTestId('graph-error').textContent).toContain('刷新失败')
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
    // The last good result keeps its tree, counts and edges.
    expect(screen.getByTestId('graph-summary').textContent).toContain('1 条依赖边')
    expect(container.querySelector('[data-edge-from="demo#1"]')).toBeTruthy()
  })
})

describe('dependency graph layout contract (#960)', () => {
  it('keeps multiple parents and shared prerequisites as single nodes with all edges', () => {
    const items = [
      item('1', { status: 'done' }),
      item('2', { status: 'done' }),
      item('3', { status: 'done', blocked_by: ['demo#1', 'demo#2'] }),
    ]
    const model = buildGraphModel(items)
    const layout = buildGraphLayout(model)
    expect(layout.groups).toHaveLength(1)
    expect(layout.groups[0].nodes).toHaveLength(3)
    expect(layout.groups[0].edges).toHaveLength(2)
    expect(layout.isolated).toHaveLength(0)
  })
})
