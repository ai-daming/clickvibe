import { afterEach, describe, expect, it, vi } from 'vitest'
import { useState } from 'react'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import OpsOverview from './components/ops/OpsOverview'
import { sortOpenItems } from './components/ops/overviewModel'
import type { Item } from './api/types'
import type { ProjectScope } from './components/ProjectNav'
import { jsonResponse, makeItem, itemsResponse } from './test/helpers'

// Issue #959: open items sort by the shared five-tier handling priority,
// newest-created first within a tier, in both entries (project 工单列表 and
// 运维 工单总览). Missing/invalid timestamps and unknown statuses stay
// visible and stable; the dependency graph's input is preserved.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

function item(project: string, id: string, status: string, createdAt?: string, extra: Partial<Item> = {}): Item {
  return makeItem({
    project,
    issue: { id, title: `工单 ${id}`, body: '', ...(createdAt ? { created_at: createdAt } : {}) },
    status,
    ...extra,
  })
}

function scopeOf(project = 'demo'): ProjectScope {
  return { project } as unknown as ProjectScope
}

function renderedIds(container: HTMLElement): string[] {
  return Array.from(container.querySelectorAll('[data-testid^="ops-item-"]')).map(
    (el) => (el.getAttribute('data-testid') ?? '').replace(/^ops-item-/, ''),
  )
}

describe('sortOpenItems (#959 model)', () => {
  // Created oldest → newest: paused, blocked-CI, available, running,
  // approval, needs_input. Expected display: approval, needs_input,
  // running, available, blocked, paused.
  const mixed = [
    item('demo', '1', 'paused', '2025-01-01T00:00:00Z'),
    item('demo', '2', 'blocked', '2025-01-02T00:00:00Z', { wait_kind: 'checks' }),
    item('demo', '3', 'available', '2025-01-03T00:00:00Z'),
    item('demo', '4', 'running', '2025-01-04T00:00:00Z'),
    item('demo', '5', 'approval', '2025-01-05T00:00:00Z'),
    item('demo', '6', 'needs_input', '2025-01-06T00:00:00Z'),
  ]
  // Same-tier newest-first: needs_input (01-06) leads approval (01-05).
  const expected = ['demo-6', 'demo-5', 'demo-4', 'demo-3', 'demo-2', 'demo-1']

  it('orders the five tiers with approval and needs_input first and paused last', () => {
    expect(sortOpenItems(mixed).map((it) => `${it.project}-${it.issue.id}`)).toEqual(expected)
  })

  it('does not mutate the input array', () => {
    const copy = [...mixed]
    sortOpenItems(mixed)
    expect(mixed).toEqual(copy)
  })

  it('puts a running item with a live question into the 待回复 tier first', () => {
    const questioned = item('demo', '7', 'running', '2025-01-04T00:00:00Z', { question_id: 'q1' })
    expect(sortOpenItems([mixed[3], questioned]).map((it) => it.issue.id)).toEqual(['7', '4'])
  })

  it('sorts same-tier items newest-created first, independent of issue number', () => {
    const older = item('demo', '900', 'running', '2025-02-01T00:00:00Z')
    const newer = item('demo', '12', 'running', '2025-03-01T00:00:00Z')
    expect(sortOpenItems([older, newer]).map((it) => it.issue.id)).toEqual(['12', '900'])
  })

  it('keeps input order for equal, missing or unparseable timestamps and stays stable', () => {
    const cases: [string, Item[]][] = [
      ['equal', [item('demo', 'a', 'running', '2025-02-01T00:00:00Z'), item('demo', 'b', 'running', '2025-02-01T00:00:00Z')]],
      ['missing', [item('demo', 'c', 'running'), item('demo', 'd', 'running')]],
      ['invalid', [item('demo', 'e', 'running', 'not-a-time'), item('demo', 'f', 'running', 'also-bad')]],
    ]
    for (const [, group] of cases) {
      expect(sortOpenItems(group).map((it) => it.issue.id)).toEqual(group.map((it) => it.issue.id))
      expect(sortOpenItems([...group].reverse()).map((it) => it.issue.id)).toEqual(
        [...group].reverse().map((it) => it.issue.id),
      )
    }
  })

  it('orders a mixed valid/missing same-tier group transitively: newest, older, missing last', () => {
    // The total order must be consistent for every pair: valid times
    // newest-first, then all missing/unparseable rows in input order. The
    // earlier "input order whenever either side lacks a time" rule was
    // non-transitive and could leave [older, missing, newer] unchanged.
    const older = item('demo', '1', 'running', '2025-01-01T00:00:00Z')
    const missing = item('demo', '2', 'running')
    const newer = item('demo', '3', 'running', '2025-01-03T00:00:00Z')
    expect(sortOpenItems([older, missing, newer]).map((it) => it.issue.id)).toEqual(['3', '1', '2'])
    // Stable under reversal of the unavailable rows' positions.
    expect(sortOpenItems([missing, newer, older]).map((it) => it.issue.id)).toEqual(['3', '1', '2'])
  })

  it('honors distinct real creation instants below one second (RFC3339 fractional seconds)', () => {
    // The Go protocol serialises time.Time as RFC3339 with fractional
    // seconds; two creations 800 ms apart must keep their real order.
    const early = item('demo', '1', 'running', '2025-01-01T00:00:00.100Z')
    const late = item('demo', '2', 'running', '2025-01-01T00:00:00.900Z')
    expect(sortOpenItems([early, late]).map((it) => it.issue.id)).toEqual(['2', '1'])
  })

  it('honors distinct creation instants below one millisecond (RFC3339Nano digits)', () => {
    // Regression for the reproduced Date.parse defect: the whole-ms epoch
    // collapses .123000001Z and .123000002Z, so the fractional digits must
    // be compared beyond Date.parse resolution. Newest instant first.
    const early = item('demo', '1', 'running', '2025-01-01T00:00:00.123000001Z')
    const late = item('demo', '2', 'running', '2025-01-01T00:00:00.123000002Z')
    expect(sortOpenItems([early, late]).map((it) => it.issue.id)).toEqual(['2', '1'])
    // Stable under reversal of the input positions.
    expect(sortOpenItems([late, early]).map((it) => it.issue.id)).toEqual(['2', '1'])
  })

  it('compares mixed RFC3339 and fallback formats on one epoch-ms scale', () => {
    // Regression: the RFC3339 branch once stored the seconds-part epoch
    // while the Date.parse fallback stored whole-ms epoch, so a fallback
    // 08:00:00.124 wrongly ranked ahead of RFC3339 08:00:00.900000001. Both
    // keys now share epoch milliseconds as the primary unit.
    const rfcLate = item('demo', '1', 'running', '2026-12-26T08:00:00.900000001Z')
    const fallbackEarly = item('demo', '2', 'running', 'Sat, 26 Dec 2026 08:00:00.124 GMT')
    expect(sortOpenItems([fallbackEarly, rfcLate]).map((it) => it.issue.id)).toEqual(['1', '2'])
    expect(sortOpenItems([rfcLate, fallbackEarly]).map((it) => it.issue.id)).toEqual(['1', '2'])
    // Equal instants across formats tie in input order, both directions.
    const rfc = item('demo', 'a', 'running', '2025-01-01T00:00:00.123Z')
    const legacy = item('demo', 'b', 'running', 'Wed, 01 Jan 2025 00:00:00.123 GMT')
    expect(sortOpenItems([rfc, legacy]).map((it) => it.issue.id)).toEqual(['a', 'b'])
    expect(sortOpenItems([legacy, rfc]).map((it) => it.issue.id)).toEqual(['b', 'a'])
  })

  it('keeps input order for the same instant written with different fractional digits', () => {
    // .123Z and .123000Z are the same moment (Go RFC3339Nano trims trailing
    // zeros): equal instants keep the caller's input order, both directions.
    const a = item('demo', 'a', 'running', '2025-01-01T00:00:00.123Z')
    const b = item('demo', 'b', 'running', '2025-01-01T00:00:00.123000Z')
    expect(sortOpenItems([a, b]).map((it) => it.issue.id)).toEqual(['a', 'b'])
    expect(sortOpenItems([b, a]).map((it) => it.issue.id)).toEqual(['b', 'a'])
  })

  it('shares one tier for 等待依赖 and 等待 CI, ordered by creation time', () => {
    // blocked with wait_kind dependency and blocked with wait_kind checks
    // are the same handling tier (#959): the newer-created CI wait leads.
    const dep = item('demo', '1', 'blocked', '2025-01-01T00:00:00Z', { wait_kind: 'dependency' })
    const ci = item('demo', '2', 'blocked', '2025-01-02T00:00:00Z', { wait_kind: 'checks' })
    expect(sortOpenItems([dep, ci]).map((it) => it.issue.id)).toEqual(['2', '1'])
  })

  it('places an unknown status last and keeps it sortable by creation time', () => {
    const weird = item('demo', 'u', 'teleported', '2025-01-07T00:00:00Z')
    expect(sortOpenItems([weird, ...mixed]).map((it) => it.issue.id)).toEqual([
      '6', '5', '4', '3', '2', '1', 'u',
    ])
  })
})

// #1135: the 工单列表 route owns the list/graph view; the fixture mirrors
// that contract with a controlled view so the toggle is a real view report.
function IssuesListFixture({ items, ...props }: { items: Item[] } & Record<string, unknown>) {
  const [view, setView] = useState<'list' | 'graph'>('list')
  return (
    <ProjectPage
      page="list"
      scope={scopeOf()}
      items={items}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={vi.fn()}
      view={view}
      onViewChange={setView}
      {...props}
    />
  )
}

describe('project 工单列表 order (#959)', () => {
  const demo = [
    item('demo', '1', 'paused', '2025-01-01T00:00:00Z'),
    item('demo', '2', 'blocked', '2025-01-02T00:00:00Z', { wait_kind: 'checks' }),
    item('demo', '3', 'available', '2025-01-03T00:00:00Z'),
    item('demo', '4', 'running', '2025-01-04T00:00:00Z'),
    item('demo', '5', 'approval', '2025-01-05T00:00:00Z'),
  ]

  // #1135: the 工单列表 route owns the list/graph view; the fixture mirrors
  // that contract with a controlled view so the toggle is a real view report.
  function renderList(items: Item[], props: Partial<Parameters<typeof ProjectPage>[0]> = {}) {
    return render(<IssuesListFixture items={items} {...props} />)
  }

  it('renders the five tiers in priority order from creation-oldest input', () => {
    const { container } = renderList(demo)
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4', 'demo-3', 'demo-2', 'demo-1'])
  })

  it('keeps the same rule after search and status filtering', async () => {
    const user = userEvent.setup()
    const blockedNew = item('demo', '20', 'blocked', '2025-02-02T00:00:00Z')
    const { container } = renderList([...demo, blockedNew])
    await user.type(screen.getByRole('searchbox'), '工单')
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4', 'demo-3', 'demo-20', 'demo-2', 'demo-1'])
    await user.selectOptions(screen.getByLabelText('状态筛选'), 'blocked')
    expect(renderedIds(container)).toEqual(['demo-20', 'demo-2'])
    await user.selectOptions(screen.getByLabelText('状态筛选'), '')
  })

  it('re-sorts after a refresh moves a running item in and out of 待回复, and keeps rows on a failed refresh', async () => {
    // Start: both running — the newer-created peer (01-05) leads demo-4.
    const peer = item('demo', '5', 'running', '2025-01-05T00:00:00Z')
    const { container, rerender } = renderList([demo[3], peer])
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4'])
    // Refresh: the running item gains a live question_id — it becomes 待回复
    // (tier 0) and, being newer, visibly overtakes the running peer.
    const questioned = item('demo', '4', 'running', '2025-01-04T00:00:00Z', { question_id: 'q1' })
    rerender(
      <ProjectPage
        page="list"
        scope={scopeOf()}
        items={[questioned, peer]}
        error={null}
        stale={false}
        loading={false}
        refresh={() => {}}
        openIssue={vi.fn()}
      />,
    )
    expect(renderedIds(container)).toEqual(['demo-4', 'demo-5'])
    // Refresh again: the question is answered, the item falls back to 进行中
    // behind the newer-created running peer.
    const answered = item('demo', '4', 'running', '2025-01-04T00:00:00Z')
    rerender(
      <ProjectPage
        page="list"
        scope={scopeOf()}
        items={[answered, peer]}
        error={null}
        stale={false}
        loading={false}
        refresh={() => {}}
        openIssue={vi.fn()}
      />,
    )
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4'])
    // Refresh failure: stale rows stay, with the failure reason visible.
    rerender(
      <ProjectPage
        page="list"
        scope={scopeOf()}
        items={[answered, peer]}
        error="网络中断"
        stale
        loading={false}
        refresh={() => {}}
        openIssue={vi.fn()}
      />,
    )
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4'])
    expect(screen.getByRole('alert')).toHaveTextContent('刷新失败，显示的是上次结果：网络中断')
  })

  it('keeps the sorted list order across a list/graph toggle and leaves the graph untouched', async () => {
    const user = userEvent.setup()
    const { container } = renderList(demo)
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4', 'demo-3', 'demo-2', 'demo-1'])
    await user.click(screen.getByTestId('project-toggle-graph'))
    expect(screen.getByTestId('dependency-graph')).toBeInTheDocument()
    await user.click(screen.getByTestId('project-toggle-list'))
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-4', 'demo-3', 'demo-2', 'demo-1'])
  })

  it('keeps 历史 scope in exact server record order (no priority sorting)', async () => {
    const user = userEvent.setup()
    // Server history order: paused (newest creation) first, then an older
    // approval — priority sorting would swap them; the 历史 scope must not.
    const records = [item('demo', '1', 'paused', '2025-02-01T00:00:00Z'), item('demo', '2', 'approval', '2025-01-01T00:00:00Z')]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ items: records, next_cursor: '' })))
    const { container } = renderList([])
    await user.click(screen.getByTestId('scope-history'))
    await screen.findByTestId('ops-item-demo-1')
    expect(renderedIds(container)).toEqual(['demo-1', 'demo-2'])
  })

  it('keeps 全部 scope in the merged open-then-history record order (no priority sorting)', async () => {
    const user = userEvent.setup()
    const open = [item('demo', '5', 'approval', '2025-01-05T00:00:00Z')]
    // History contributes a newest-created paused record; merged order must
    // stay open-first then history, not the priority order.
    const records = [item('demo', '1', 'paused', '2025-02-01T00:00:00Z'), item('demo', '2', 'available', '2025-01-01T00:00:00Z')]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ items: records, next_cursor: '' })))
    const { container } = renderList(open)
    await user.click(screen.getByTestId('scope-all'))
    await screen.findByTestId('ops-item-demo-1')
    expect(renderedIds(container)).toEqual(['demo-5', 'demo-1', 'demo-2'])
  })
})

describe('运维 工单总览 order (#959)', () => {
  it('ranks across projects by priority, not project name', async () => {
    // 'aaa' holds a paused item created newest; 'zzz' holds an approval —
    // the approval must lead despite the later project name.
    const items = [
      item('aaa', '1', 'paused', '2025-01-09T00:00:00Z'),
      item('zzz', '2', 'approval', '2025-01-05T00:00:00Z'),
      item('aaa', '3', 'running', '2025-01-06T00:00:00Z'),
    ]
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(itemsResponse(items))),
    )
    const { container } = render(
      <OpsOverview projects={['aaa', 'zzz']} project="" onProjectChange={vi.fn()} onOpenIssue={vi.fn()} />,
    )
    await within(await screen.findByTestId('ops-item-zzz-2')).findByText('待批准')
    expect(renderedIds(container)).toEqual(['zzz-2', 'aaa-3', 'aaa-1'])
  })

  it('feeds the dependency graph the original project-filtered order while only the list is sorted', async () => {
    const user = userEvent.setup()
    // demo-1 paused (newer), demo-2 approval (older): the list sorts to
    // [demo-2, demo-1]; the graph must keep receiving the original order
    // (its nodes preserve the input order), with the same relationship data.
    const items = [
      item('demo', '1', 'paused', '2025-01-02T00:00:00Z'),
      item('demo', '2', 'approval', '2025-01-01T00:00:00Z'),
    ]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(itemsResponse(items))))
    const { container } = render(
      <OpsOverview projects={['demo']} project="" onProjectChange={vi.fn()} onOpenIssue={vi.fn()} />,
    )
    await within(await screen.findByTestId('ops-item-demo-2')).findByText('待批准')
    expect(renderedIds(container)).toEqual(['demo-2', 'demo-1'])
    await user.click(screen.getByTestId('overview-toggle-graph'))
    const nodeIds = Array.from(container.querySelectorAll('[data-testid^="graph-node-"]')).map((el) =>
      (el.getAttribute('data-testid') ?? '').replace(/^graph-node-/, ''),
    )
    expect(nodeIds).toEqual(['demo#1', 'demo#2'])
    await user.click(screen.getByTestId('overview-toggle-list'))
    expect(renderedIds(container)).toEqual(['demo-2', 'demo-1'])
  })

  it('keeps the previous sorted result and the failure reason when a refresh fails', async () => {
    const items = [
      item('demo', '1', 'available', '2025-01-03T00:00:00Z'),
      item('demo', '2', 'approval', '2025-01-05T00:00:00Z'),
    ]
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        calls++
        if (calls === 1) return jsonResponse(itemsResponse(items))
        throw new Error('读取工单失败')
      }),
    )
    const { container } = render(
      <OpsOverview projects={['demo']} project="" onProjectChange={vi.fn()} onOpenIssue={vi.fn()} />,
    )
    await within(await screen.findByTestId('ops-item-demo-2')).findByText('待批准')
    expect(renderedIds(container)).toEqual(['demo-2', 'demo-1'])
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: '刷新' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('刷新失败，显示的是上次结果')
    expect(renderedIds(container)).toEqual(['demo-2', 'demo-1'])
  })
})

describe('运维 工单总览 identity and refresh order (#959 follow-up)', () => {
  it('keeps same issue IDs across projects distinct and opens the clicked project', async () => {
    // Cross-project same ID: 'aaa' and 'zzz' both carry issue 7. The list
    // ranks by priority, and each click must route to that card's project,
    // not the first match.
    const onOpenIssue = vi.fn()
    const items = [
      item('aaa', '7', 'paused', '2025-01-02T00:00:00Z'),
      item('zzz', '7', 'approval', '2025-01-01T00:00:00Z'),
    ]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(itemsResponse(items))))
    const { container } = render(
      <OpsOverview projects={['aaa', 'zzz']} project="" onProjectChange={vi.fn()} onOpenIssue={onOpenIssue} />,
    )
    await within(await screen.findByTestId('ops-item-zzz-7')).findByText('待批准')
    expect(renderedIds(container)).toEqual(['zzz-7', 'aaa-7'])
    const user = userEvent.setup()
    await user.click(screen.getByTestId('ops-item-zzz-7'))
    expect(onOpenIssue).toHaveBeenCalledWith('zzz', '7')
    await user.click(screen.getByTestId('ops-item-aaa-7'))
    expect(onOpenIssue).toHaveBeenCalledWith('aaa', '7')
  })

  it('keeps the same rule after selecting a project out of the global order', async () => {
    // Global order ranks zzz approval first; selecting project aaa must
    // show only aaa's rows, still in the same priority order.
    const onProjectChange = vi.fn()
    const items = [
      item('aaa', '1', 'paused', '2025-01-09T00:00:00Z'),
      item('zzz', '2', 'approval', '2025-01-05T00:00:00Z'),
      item('aaa', '3', 'running', '2025-01-06T00:00:00Z'),
    ]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(itemsResponse(items))))
    const { container, rerender } = render(
      <OpsOverview projects={['aaa', 'zzz']} project="" onProjectChange={onProjectChange} onOpenIssue={vi.fn()} />,
    )
    await within(await screen.findByTestId('ops-item-zzz-2')).findByText('待批准')
    expect(renderedIds(container)).toEqual(['zzz-2', 'aaa-3', 'aaa-1'])
    const user = userEvent.setup()
    await user.selectOptions(screen.getByLabelText('项目筛选'), 'aaa')
    expect(onProjectChange).toHaveBeenCalledWith('aaa')
    // The parent owns the filter state; it re-renders with the new scope.
    rerender(
      <OpsOverview projects={['aaa', 'zzz']} project="aaa" onProjectChange={onProjectChange} onOpenIssue={vi.fn()} />,
    )
    await screen.findByTestId('ops-item-aaa-3')
    expect(renderedIds(container)).toEqual(['aaa-3', 'aaa-1'])
    await user.selectOptions(screen.getByLabelText('项目筛选'), '')
    expect(onProjectChange).toHaveBeenCalledWith('')
  })

  it('reorders through real refresh responses as a running item gains then loses its question', async () => {
    // Actual /api/items responses: newer-created running r1 leads older
    // running r2; when r2 gains a live question_id it visibly jumps ahead,
    // and after the question is answered it drops back behind r1.
    const r1 = item('demo', '1', 'running', '2025-01-05T00:00:00Z')
    const r2Plain = item('demo', '2', 'running', '2025-01-04T00:00:00Z')
    const r2Question = { ...r2Plain, question_id: 'q9' }
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        calls++
        if (calls === 1) return jsonResponse(itemsResponse([r2Plain, r1]))
        if (calls === 2) return jsonResponse(itemsResponse([r2Question, r1]))
        return jsonResponse(itemsResponse([r2Plain, r1]))
      }),
    )
    const { container } = render(
      <OpsOverview projects={['demo']} project="" onProjectChange={vi.fn()} onOpenIssue={vi.fn()} />,
    )
    await within(await screen.findByTestId('ops-item-demo-1')).findByText('进行中')
    expect(renderedIds(container)).toEqual(['demo-1', 'demo-2'])
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByTestId('ops-item-demo-2')).toBeInTheDocument()
    expect(renderedIds(container)).toEqual(['demo-2', 'demo-1'])
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(renderedIds(container)).toEqual(['demo-1', 'demo-2'])
    expect(calls).toBe(3)
  })
})
