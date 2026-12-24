import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import DependencyGraph from './components/ops/DependencyGraph'
import { buildGraphModel, parseGraphRef } from './components/ops/dependencyGraphModel'
import type { Item } from './api/types'
import { makeItem } from './test/helpers'

// Issue #844: the shared dependency graph draws only the current scope's
// open items, connects them by dependency direction (solid known, orange
// dashed actual wait, arrow pointing downstream), keeps off-scope
// cross-project references as detail-only sources, suppresses references
// into the scope whose target is known closed (historical declarations),
// shows list-consistent facts plus a separate team control on every node
// card, preserves the selection when another node's team opens, and marks
// unknown or failed dependency information instead of showing it as
// "no dependency".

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

  it('suppresses a reference whose same-scope target is known closed instead of re-adding it', () => {
    // The Server deliberately retains historical declarations in blocked_by
    // (waitingfor_677_test.go); the open list is complete for the scope, so
    // demo#2 below is a closed target — no chip, no edge.
    const model = buildGraphModel([
      item('1'),
      item('2', { status: 'closed' }),
      item('3', { blocked_by: ['demo#2'], waiting_for: ['demo#2'] }),
    ])
    expect(model.nodes.map((n) => n.item.issue.id)).toEqual(['1', '3'])
    expect(model.edges).toEqual([])
    expect(model.externals).toEqual([])
    expect(model.nodes.find((n) => n.item.issue.id === '3')!.externalUpstream).toEqual([])
  })

  it('honours the historical issue.closed flag as closed', () => {
    const model = buildGraphModel([
      item('1'),
      { ...item('4'), issue: { id: '4', title: '旧工单', body: '', closed: true } },
      item('5', { blocked_by: ['demo#4'] }),
    ])
    expect(model.nodes.map((n) => n.item.issue.id)).toEqual(['1', '5'])
    expect(model.edges).toEqual([])
    expect(model.externals).toEqual([])
  })

  it('keeps an off-scope cross-project reference out of edges and records its source', () => {
    const model = buildGraphModel([item('844'), item('x', { blocked_by: ['other#844'] })])
    expect(model.nodes.map((n) => n.item.issue.id)).toEqual(['844', 'x'])
    // No edge: the unconfirmed external target is never an open node/edge end.
    expect(model.edges).toEqual([])
    expect(model.nodes.every((n) => n.key !== 'other#844')).toBe(true)
    expect(model.externals).toHaveLength(1)
    expect(model.externals[0]).toMatchObject({ ref: { project: 'other', id: '844' } })
    expect(model.nodes.find((n) => n.item.issue.id === 'x')!.externalUpstream).toEqual([
      { key: 'other#844', ref: { project: 'other', id: '844' }, waiting: false },
    ])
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
  it('renders open nodes with list-consistent facts and a per-card team control', () => {
    const now = Date.now()
    const rich = item('836', {
      status: 'blocked',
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
    renderGraph([rich], { now })
    const facts = screen.getByTestId('node-facts-demo#836')
    expect(facts.textContent).toContain('1 名成员在岗')
    expect(facts.textContent).toContain('Runner')
    expect(facts.textContent).toContain('已报')
    expect(screen.getByTestId('node-tokens-demo#836').textContent).toContain('30')
    // A separate team control exists on the card itself, independent of selection.
    expect(screen.getByTestId('node-team-button-demo#836')).toBeTruthy()
  })

  it('draws edges between open nodes only, with direction and waiting style', () => {
    renderGraph([
      item('a'),
      item('b', { blocked_by: ['demo#a'] }),
      item('w', { blocked_by: ['demo#a'], waiting_for: ['demo#a'] }),
    ])
    // The waiting pair draws exactly one edge and it is the dashed one.
    const waitingEdges = document.querySelectorAll('[data-edge-waiting="true"]')
    expect(waitingEdges).toHaveLength(1)
    expect(waitingEdges[0].getAttribute('data-edge-to')).toBe('demo#w')
    // Direction: the arrow marker sits on the downstream end of each edge.
    const known = document.querySelector('[data-edge-from="demo#a"][data-edge-to="demo#b"]')
    expect(known?.getAttribute('marker-end')).toBeTruthy()
  })

  it('does not render closed references or off-scope targets as chips or edges', () => {
    renderGraph([
      item('2', { status: 'closed' }),
      item('3', { blocked_by: ['demo#2'] }),
      item('x', { blocked_by: ['other#844'] }),
    ])
    expect(screen.getByTestId('graph-node-demo#3')).toBeTruthy()
    expect(screen.queryByTestId('graph-external-demo#2')).toBeNull()
    expect(screen.queryByTestId('graph-external-other#844')).toBeNull()
    expect(document.querySelectorAll('[data-edge-from]')).toHaveLength(0)
  })

  it('shows off-scope references with their source in the selected detail', () => {
    renderGraph([item('844'), item('x', { blocked_by: ['other#844'], waiting_for: ['other#844'] })])
    fireEvent.click(screen.getByTestId('graph-node-demo#x'))
    const ext = screen.getByTestId('detail-external-other#844')
    expect(ext.textContent).toContain('外部引用')
    expect(ext.textContent).toContain('other')
    expect(ext.textContent).toContain('实际等待')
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
    fireEvent.click(screen.getByTestId('graph-node-demo#830'))
    expect(screen.getByTestId('detail-downstream')?.textContent).toContain('demo#836')
  })

  it('opening another node’s team from its card keeps the original selection', () => {
    const onOpenTeam = vi.fn()
    const onOpenIssue = vi.fn()
    renderGraph([item('a'), item('b')], { onOpenTeam, onOpenIssue })
    // Select A, then use B's card team control.
    fireEvent.click(screen.getByTestId('graph-node-demo#a'))
    expect(screen.getByTestId('detail-id').textContent).toContain('a')
    fireEvent.click(screen.getByTestId('node-team-button-demo#b'))
    expect(onOpenTeam).toHaveBeenCalledWith('demo', 'b')
    // Selection stays on A: the detail panel still shows A.
    expect(screen.getByTestId('detail-id').textContent).toContain('a')
    expect(onOpenIssue).not.toHaveBeenCalled()
  })

  it('the detail team action does not change the selection', () => {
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

  it('without a team entry the card team control falls back to opening the issue', () => {
    const onOpenIssue = vi.fn()
    renderGraph([item('1')], { onOpenIssue })
    fireEvent.click(screen.getByTestId('node-team-button-demo#1'))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '1')
  })

  it('keyboard Enter on the team button does not toggle the selection', () => {
    const onOpenTeam = vi.fn()
    renderGraph([item('1'), item('2')], { onOpenTeam })
    const select = screen.getByTestId('node-select-demo#1')
    fireEvent.keyDown(select, { key: 'Enter' })
    fireEvent.click(select)
    expect(screen.getByTestId('graph-detail')).toBeTruthy()
    const teamButton = screen.getByTestId('node-team-button-demo#2')
    fireEvent.keyDown(teamButton, { key: 'Enter' })
    fireEvent.click(teamButton)
    expect(onOpenTeam).toHaveBeenCalledWith('demo', '2')
    // The selection is still node #1 — the sibling team control never moves it.
    expect(screen.getByTestId('detail-id').textContent).toBe('#1')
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

  it('a null blocked_by is surfaced like an omitted empty Go field: 无已知依赖, not unknown', () => {
    const m = buildGraphModel([item('a', { blocked_by: null } as unknown as Partial<Item>)])
    expect(m.nodes[0].blockedByUnknown).toBe(false)
    expect(m.nodes[0].upstream).toHaveLength(0)
  })

  it('an object payload in a dependency field is unknown, never iterated as entries', () => {
    const m = buildGraphModel([
      item('u'),
      item('a', { blocked_by: { project: 'demo', id: 'u' } } as unknown as Partial<Item>),
    ])
    const a = m.nodes.find((n) => n.key === 'demo#a')!
    expect(a).toBeTruthy()
    expect(a.blockedByUnknown).toBe(true)
    // No garbage edges from iterating the object, and no crash.
    expect(m.edges).toHaveLength(0)
    expect(m.unparsed).toHaveLength(1)
  })

  it('a number payload is unknown without calling methods on the raw value', () => {
    const m = buildGraphModel([
      item('a', { waiting_for: 7 } as unknown as Partial<Item>),
    ])
    expect(m.nodes[0].blockedByUnknown).toBe(true)
    expect(m.edges).toHaveLength(0)
    expect(m.unparsed).toHaveLength(1)
  })

  it('a string payload is not iterated per character: one unknown mark, not one per char', () => {
    const m = buildGraphModel([
      item('a', { blocked_by: 'demo#b' } as unknown as Partial<Item>),
    ])
    expect(m.nodes[0].blockedByUnknown).toBe(true)
    expect(m.edges).toHaveLength(0)
    expect(m.unparsed).toHaveLength(1)
  })

  it('an array with non-string entries marks unknown, keeps verified edges, counts each bad entry', () => {
    const m = buildGraphModel([
      item('b'),
      item('a', { blocked_by: ['demo#b', 42, null] } as unknown as Partial<Item>),
    ])
    const a = m.nodes.find((n) => n.key === 'demo#a')!
    expect(a.blockedByUnknown).toBe(true)
    // The verified relation survives the malformed siblings.
    expect(m.edges.map((e) => `${e.from}->${e.to}`)).toEqual(['demo#b->demo#a'])
    expect(m.unparsed).toHaveLength(2)
  })

  it('describing a malformed ref with a throwing own toString never throws', () => {
    const evil = { toString() { throw new Error('boom') } }
    const m = buildGraphModel([
      item('a', { blocked_by: [evil] } as unknown as Partial<Item>),
    ])
    expect(m.nodes[0].blockedByUnknown).toBe(true)
    expect(m.unparsed[0]).toContain('demo#a')
  })

  it('an omitted blocked_by (omitempty) is 无已知依赖, not unknown', () => {
    const noField = item('1') as Item
    delete (noField as Partial<Item>).blocked_by
    renderGraph([noField])
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    expect(screen.getByTestId('detail-upstream').textContent).toContain('无已知依赖')
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('未知')
  })

  it('an empty blocked_by list on a successful read is 无已知依赖, not unknown', () => {
    renderGraph([item('1', { blocked_by: [] })])
    fireEvent.click(screen.getByTestId('graph-node-demo#1'))
    expect(screen.getByTestId('detail-upstream').textContent).toContain('无已知依赖')
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('未知')
  })

  it('a successful read never shows refresh-failure copy even with the stale mark set', () => {
    // ProjectPage passes Workspace itemsHadResult as stale; stale alone is
    // not a failure — the alert must gate on the actual error.
    renderGraph([item('1')], { error: null, stale: true })
    expect(screen.queryByTestId('graph-error')).toBeNull()
  })

  it('a malformed non-string ref marks the item unknown without throwing and keeps verified edges', () => {
    const bad = item('m', { blocked_by: ['demo#u', 42 as unknown as string] })
    const model = buildGraphModel([item('u'), bad])
    expect(model.edges.map((e) => `${e.from}->${e.to}`)).toEqual(['demo#u->demo#m'])
    const node = model.nodes.find((n) => n.item.issue.id === 'm')!
    expect(node.blockedByUnknown).toBe(true)
    renderGraph([item('u'), bad])
    fireEvent.click(screen.getByTestId('graph-node-demo#m'))
    const text = screen.getByTestId('detail-upstream').textContent
    expect(text).toContain('demo#u')
    expect(text).not.toContain('无已知依赖')
  })

  it('an absent same-scope target is 状态未确认, never verified closed', () => {
    // /api/items filters clickvibe:ignore rows, so absence does not prove
    // closed: the reference is surfaced unconfirmed, not suppressed as
    // closed and not mapped onto a node or an edge.
    const model = buildGraphModel([item('1'), item('2', { blocked_by: ['demo#gone'] })], ['demo'])
    expect(model.edges).toEqual([])
    expect(model.externals).toEqual([])
    const node = model.nodes.find((n) => n.item.issue.id === '2')!
    expect(node.unconfirmedUpstream).toEqual([
      { key: 'demo#gone', ref: { project: 'demo', id: 'gone' }, waiting: false },
    ])
    renderGraph([item('1'), item('2', { blocked_by: ['demo#gone'] })], { scopeProjects: ['demo'] })
    fireEvent.click(screen.getByTestId('graph-node-demo#2'))
    expect(screen.getByTestId('detail-unconfirmed-demo#gone').textContent).toContain('状态未确认')
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('无已知依赖')
  })

  it('an explicit closed row is still suppressed as verified closed', () => {
    const model = buildGraphModel(
      [item('1'), item('2', { status: 'closed' }), item('3', { blocked_by: ['demo#2'] })],
      ['demo'],
    )
    expect(model.edges).toEqual([])
    expect(model.externals).toEqual([])
    const node = model.nodes.find((n) => n.item.issue.id === '3')!
    expect(node.unconfirmedUpstream).toEqual([])
    expect(node.blockedByUnknown).toBe(false)
  })

  it('a configured project with zero open nodes stays in scope, not external', () => {
    const model = buildGraphModel([item('1', { blocked_by: ['beta#gone'] })], ['demo', 'beta'])
    expect(model.externals).toEqual([])
    expect(model.nodes[0].unconfirmedUpstream.map((x) => x.key)).toEqual(['beta#gone'])
  })

  it('a waiting_for string payload: card and detail derive from the model, no crash or per-char count', () => {
    // The reproduced production crash: waiting_for arrived as a bare string
    // next to a valid blocked_by. The card counted string.length and the
    // selected detail called waiting_for.join → the graph unmounted.
    const broken = item('101', {
      blocked_by: ['demo#103'],
      waiting_for: 'demo#103' as unknown as string[],
    })
    const model = buildGraphModel([item('103'), broken])
    const n = model.nodes.find((x) => x.key === 'demo#101')!
    expect(n.blockedByUnknown).toBe(true)
    expect(n.waitingTargets).toEqual([])
    expect(model.edges.map((e) => `${e.from}->${e.to}#${e.waiting}`)).toEqual(['demo#103->demo#101#false'])
    renderGraph([item('103'), broken])
    expect(screen.getByTestId('graph-node-demo#101').textContent).not.toContain('等待 9 项')
    fireEvent.click(screen.getByTestId('node-select-demo#101'))
    expect(screen.getByTestId('detail-id').textContent).toContain('101')
    expect(screen.queryByTestId('detail-waiting')).toBeNull()
    expect(screen.getByTestId('detail-unknown').textContent).toContain('依赖信息不完整')
    // The verified plain edge survives and stays selectable.
    fireEvent.click(screen.getByTestId('graph-node-demo#103'))
    expect(screen.getByTestId('detail-id').textContent).toContain('103')
  })

  it('a waiting_for array with mixed entries keeps verified waiting edges and counts only safe refs', () => {
    const mixed = item('a', {
      blocked_by: ['demo#b'],
      waiting_for: ['demo#b', 'demo#gone', 5, {}] as unknown as string[],
    })
    const model = buildGraphModel([item('b'), mixed], ['demo'])
    const n = model.nodes.find((x) => x.key === 'demo#a')!
    expect(n.blockedByUnknown).toBe(true)
    // Safe validated targets: the open node and the in-scope unconfirmed ref.
    expect(n.waitingTargets).toEqual(['demo#b', 'demo#gone'])
    expect(model.edges.map((e) => `${e.from}->${e.to}#${e.waiting}`)).toEqual(['demo#b->demo#a#true'])
    renderGraph([item('b'), mixed], { scopeProjects: ['demo'] })
    expect(screen.getByTestId('graph-node-demo#a').textContent).toContain('等待 2 项')
    fireEvent.click(screen.getByTestId('node-select-demo#a'))
    const waiting = screen.getByTestId('detail-waiting').textContent
    expect(waiting).toContain('demo#b')
    expect(waiting).toContain('demo#gone')
    expect(waiting).not.toContain('5')
    expect(screen.getByTestId('detail-unknown').textContent).toContain('依赖信息不完整')
  })
})
