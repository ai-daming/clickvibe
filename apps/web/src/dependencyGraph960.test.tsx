import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import DependencyGraph from './components/ops/DependencyGraph'
import TeamDialog from './components/team/TeamDialog'
import { makeTeamData } from './components/team/testFixtures'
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

describe('dependency graph trace style contract (#960 follow-up)', () => {
  // One known edge (1→2) and one actual-wait edge (3→4, waiting_for) in the
  // same chain: tracing must keep solid vs orange-dashed distinguishable.
  const mixed = [
    item('1', { status: 'done' }),
    item('2', { status: 'done', blocked_by: ['demo#1'] }),
    item('3', { status: 'done', blocked_by: ['demo#2'] }),
    item('4', { status: 'done', blocked_by: ['demo#3'], waiting_for: ['demo#3'] }),
    item('5', { status: 'done', blocked_by: ['demo#4'] }),
    item('6', { status: 'done' }),
    item('7', { status: 'done', blocked_by: ['demo#6'] }),
  ]

  const edge = (c: HTMLElement, from: string, to: string) =>
    c.querySelector(`[data-edge-from="demo#${from}"][data-edge-to="demo#${to}"]`)!

  it('keeps known edges solid and waiting edges orange dashed while traced', () => {
    const { container } = renderGraph(mixed)
    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#2'))

    const known = edge(container, '1', '2') as SVGPathElement
    expect(known.getAttribute('data-edge-state')).toBe('up')
    expect(known.getAttribute('stroke-dasharray')).toBeNull()
    expect(known.getAttribute('stroke-width')).toBe('3')

    const waiting = edge(container, '3', '4') as SVGPathElement
    expect(waiting.getAttribute('data-edge-state')).toBe('down')
    expect(waiting.getAttribute('stroke-dasharray')).toBe('6 4')
    expect(waiting.getAttribute('stroke')).toBe('#ea8a1e')
    expect(waiting.getAttribute('stroke-width')).toBe('3')

    // Unrelated line stays thin and dimmed.
    const dim = edge(container, '6', '7') as SVGPathElement
    expect(dim.getAttribute('data-edge-state')).toBe('dim')
    expect(dim.getAttribute('stroke-width')).toBe('1.5')

    // Leaving restores the plain styles.
    fireEvent.mouseLeave(screen.getByTestId('graph-node-demo#2'))
    expect((edge(container, '3', '4') as SVGPathElement).getAttribute('stroke')).toBe('#ea8a1e')
    expect((edge(container, '3', '4') as SVGPathElement).getAttribute('stroke-width')).toBe('2')
    expect((edge(container, '1', '2') as SVGPathElement).getAttribute('stroke-width')).toBe('1.5')
  })

  it('never renders raw // comment text inside the grids', () => {
    const { container } = renderGraph([item('1'), item('2'), item('3')])
    expect(screen.getByTestId('graph-flat')).toBeTruthy()
    expect(container.textContent).not.toContain('//')
  })

  it('keeps the keyboard lineage when the pointer leaves, and the hovered lineage on blur', () => {
    renderGraph(mixed)
    const node2 = screen.getByTestId('graph-node-demo#2')
    const node3 = screen.getByTestId('graph-node-demo#3')

    // Focus #3, then hover #2, then move the pointer away: #3 keeps its trace.
    fireEvent.focus(node3)
    fireEvent.mouseEnter(node2)
    expect(screen.getByTestId('graph-node-demo#1').getAttribute('data-hl')).toBe('up')
    fireEvent.mouseLeave(node2)
    // #3 still holds the trace: its ancestors (#1, #2) stay highlighted.
    expect(screen.getByTestId('graph-node-demo#1').getAttribute('data-hl')).toBe('up')
    expect(screen.getByTestId('graph-node-demo#2').getAttribute('data-hl')).toBe('up')
    expect(screen.getByTestId('graph-node-demo#7').getAttribute('data-hl')).toBe('dim')

    // Blur #3 while the pointer still rests on #2: the hover trace survives.
    fireEvent.mouseEnter(node2)
    fireEvent.blur(node3)
    expect(screen.getByTestId('graph-node-demo#4').getAttribute('data-hl')).toBe('down')

    // Only when both are gone does the highlight fully clear.
    fireEvent.mouseLeave(node2)
    expect(screen.getByTestId('graph-node-demo#4').getAttribute('data-hl')).toBeNull()
  })

  it('clears the trace when a refresh removes the traced node or its last edge, without residual dimming', async () => {
    const base = [item('1', { status: 'done' }), item('2', { status: 'done', blocked_by: ['demo#1'] }), item('3', { status: 'done' })]
    const { container, rerender } = render(
      <DependencyGraph items={base} error={null} stale={false} loading={false} now={1_000_000} onOpenIssue={vi.fn()} onOpenTeam={vi.fn()} />,
    )
    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#2'))
    expect(screen.getByTestId('graph-node-demo#3').getAttribute('data-hl')).toBe('dim')

    // Refresh removes the traced node: the temporary trace must vanish —
    // nothing stays dimmed and the remaining tree stays fully visible.
    rerender(
      <DependencyGraph
        items={[item('1', { status: 'done' }), item('3', { status: 'done' })]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
        onOpenTeam={vi.fn()}
      />,
    )
    await waitFor(() => {
      expect([...container.querySelectorAll('[data-hl="dim"]')]).toHaveLength(0)
      expect([...container.querySelectorAll('[data-hl="up"], [data-hl="down"], [data-hl="self"]')]).toHaveLength(0)
    })

    // Traced node survives but loses its last in-graph edge: same cleanup.
    rerender(
      <DependencyGraph
        items={[item('1', { status: 'done' }), item('2', { status: 'done', blocked_by: ['demo#1'] }), item('3', { status: 'done' })]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
        onOpenTeam={vi.fn()}
      />,
    )
    fireEvent.mouseEnter(screen.getByTestId('graph-node-demo#2'))
    expect(screen.getByTestId('graph-node-demo#1').getAttribute('data-hl')).toBe('up')
    rerender(
      <DependencyGraph
        items={[item('1', { status: 'done' }), item('2', { status: 'done' }), item('3', { status: 'done' })]}
        error={null}
        stale={false}
        loading={false}
        now={1_000_000}
        onOpenIssue={vi.fn()}
        onOpenTeam={vi.fn()}
      />,
    )
    await waitFor(() => {
      expect([...container.querySelectorAll('[data-hl="dim"]')]).toHaveLength(0)
      expect(screen.getByTestId('graph-flat')).toBeTruthy()
    })
  })
})

describe('dependency graph Escape vs open TeamDialog (#960 follow-up)', () => {
  /** Wired like OpsOverview/ProjectPage: the graph's onOpenTeam mounts a
   *  TeamDialog whose window keydown listener closes it on Escape. */
  function GraphWithTeamDialog({ items }: { items: Item[] }) {
    const [teamDialog, setTeamDialog] = useState<{ project: string; issue: string } | null>(null)
    return (
      <>
        <DependencyGraph
          items={items}
          error={null}
          stale={false}
          loading={false}
          now={1_000_000}
          onOpenIssue={vi.fn()}
          onOpenTeam={(project, id) => setTeamDialog({ project, issue: id })}
        />
        {teamDialog && (
          <TeamDialog
            project={teamDialog.project}
            issue={teamDialog.issue}
            data={makeTeamData({ project: teamDialog.project, issue: teamDialog.issue })}
            loading={false}
            error={null}
            onClose={() => setTeamDialog(null)}
          />
        )}
      </>
    )
  }

  it('Escape on the focused 团队 trigger closes the dialog and keeps the selection', () => {
    const items = [
      item('21', { status: 'running' }),
      item('22', { status: 'done', blocked_by: ['demo#21'] }),
    ]
    render(<GraphWithTeamDialog items={items} />)
    fireEvent.click(screen.getByTestId('node-select-demo#21'))
    expect(screen.getByTestId('detail-id').textContent).toBe('#21')

    const teamTrigger = screen.getByTestId('node-team-button-demo#22')
    fireEvent.click(teamTrigger)
    expect(screen.getByTestId('team-dialog')).toBeTruthy()

    // Escape from the actually focused trigger (not a direct window dispatch):
    // it must reach TeamDialog's window listener instead of being swallowed
    // by the graph card, and the graph selection must survive the close.
    teamTrigger.focus()
    expect(document.activeElement).toBe(teamTrigger)
    fireEvent.keyDown(teamTrigger, { key: 'Escape' })
    expect(screen.queryByTestId('team-dialog')).toBeNull()
    expect(screen.getByTestId('detail-id').textContent).toBe('#21')
  })

  it('Escape on the card itself still clears the selection when no dialog is involved', () => {
    const items = [
      item('21', { status: 'running' }),
      item('22', { status: 'done', blocked_by: ['demo#21'] }),
    ]
    render(<GraphWithTeamDialog items={items} />)
    fireEvent.click(screen.getByTestId('node-select-demo#21'))
    fireEvent.keyDown(screen.getByTestId('graph-node-demo#21'), { key: 'Escape' })
    expect(screen.queryByTestId('graph-detail')).toBeNull()
    expect(screen.queryByTestId('team-dialog')).toBeNull()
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
