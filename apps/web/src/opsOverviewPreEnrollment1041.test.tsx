import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import OpsOverview from './components/ops/OpsOverview'
import type { Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #1041 (with the #1042 follow-up): the system-center 工单总览 applies
// ProjectPage's server pre_enrollment judgment at its own presentation
// boundary — the visible set feeds the card list, the dependency graph, the
// downstream counts and the empty states alike, and the scoped flagged rows'
// keys are passed as excludedItemKeys so a reference to a hidden upstream
// leaves the upstream count and the 状态未确认 bucket while a live
// waiting_for on it still surfaces. The shared data contract keeps the flag
// optional: absent or false keeps the original visibility.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function item(id: string, patch: Partial<Item> = {}): Item {
  return makeItem({
    issue: { id, title: `工单 ${id}`, body: '' },
    status: 'available',
    ...patch,
  })
}

function mount(props: Partial<Parameters<typeof OpsOverview>[0]> = {}) {
  const onOpenIssue = vi.fn()
  const onProjectChange = vi.fn()
  const view = render(
    <OpsOverview
      projects={['demo', 'beta']}
      project=""
      onProjectChange={onProjectChange}
      onOpenIssue={onOpenIssue}
      {...props}
    />,
  )
  const rerender = (patch: Partial<Parameters<typeof OpsOverview>[0]> = {}) =>
    view.rerender(
      <OpsOverview
        projects={['demo', 'beta']}
        project=""
        onProjectChange={onProjectChange}
        onOpenIssue={onOpenIssue}
        {...props}
        {...patch}
      />,
    )
  return { onOpenIssue, onProjectChange, rerender }
}

async function toggleGraph() {
  fireEvent.click(screen.getByTestId('overview-toggle-graph'))
  await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
}

// One fetch stub over the whole test: responses are returned as awaited
// promises so a caller's refresh cannot read a stale closure, and each
// served GET /api/items call is recorded.
function stubItems(sources: Array<() => Item[] | Error>) {
  let call = 0
  const fetchMock = vi.fn(async () => {
    const source = sources[Math.min(call, sources.length - 1)]
    call++
    const result = source()
    if (result instanceof Error) throw result
    return jsonResponse({ items: result })
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

describe('OpsOverview pre_enrollment filtering (#1041)', () => {
  it('hides flagged rows from the list under 全部项目 and per project, same ids across projects do not interfere', async () => {
    stubItems([
      () => [item('10', { pre_enrollment: true }), item('10', { project: 'beta' })],
    ])

    const { rerender } = mount()

    // 全部项目: demo#10 hidden, beta#10 (same number, no flag) visible.
    await waitFor(() => expect(screen.getByTestId('ops-item-beta-10')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    // Single-project demo: only the old row existed → empty state.
    rerender({ project: 'demo' })
    await waitFor(() => expect(screen.getByText('暂无开放工单')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    // Single-project beta: the unflagged same-number row is visible.
    rerender({ project: 'beta' })
    await waitFor(() => expect(screen.getByTestId('ops-item-beta-10')).toBeTruthy())
  })

  it('an explicit false behaves like an omitted flag: the row stays visible', async () => {
    stubItems([
      () => [
        item('30', { pre_enrollment: false }),
        item('31'),
      ],
    ])
    mount()
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-30')).toBeTruthy())
    expect(screen.getByTestId('ops-item-demo-31')).toBeTruthy()
  })

  it('excludes hidden rows from downstream counts, graph nodes, edges, summary counts and the independent-ticket count', async () => {
    stubItems([
      () => [
        item('11'),
        item('12', { blocked_by: ['demo#11'], pre_enrollment: true }),
        item('13', { blocked_by: ['demo#11'] }),
        item('14'),
      ],
    ])
    mount()

    await waitFor(() => expect(screen.getByTestId('ops-item-demo-11')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-12')).toBeNull()
    // Card downstream count counts only the visible #13 (↓1 on the card).
    expect(screen.getByTestId('ops-item-demo-11').textContent).toContain('↓1')

    await toggleGraph()
    expect(screen.getByTestId('graph-node-demo#11')).toBeTruthy()
    expect(screen.queryByTestId('graph-node-demo#12')).toBeNull()
    expect(screen.getByTestId('graph-node-demo#13')).toBeTruthy()
    // 2 tree-grouped tickets (the hidden #12 never counts), 1 edge, and
    // the #14 row lands in the independent-ticket count.
    const summary = screen.getByTestId('graph-summary').textContent ?? ''
    expect(summary).toContain('2 个关联工单')
    expect(summary).toContain('1 条依赖边')
    expect(summary).toContain('1 个独立工单')
    // The visible downstream keeps only the confirmed edge to #13.
    expect(screen.getByTestId('node-degrees-demo#11').getAttribute('title')).toContain('阻塞后续 1 项')
  })

  it('a scope whose rows are all flagged shows the graph empty state, not an empty graph with nodes', async () => {
    stubItems([
      () => [item('10', { pre_enrollment: true })],
    ])
    mount()
    await waitFor(() => expect(screen.getByText('暂无开放工单')).toBeTruthy())
    await toggleGraph()
    expect(screen.getByText('当前范围暂无开放工单')).toBeTruthy()
    expect(screen.queryByTestId('graph-node-demo#10')).toBeNull()
    expect(screen.queryByTestId('graph-summary')).toBeNull()
  })

  it('a visible item waits on a hidden upstream without mislabelling it 状态未确认 or counting it upstream', async () => {
    stubItems([
      () => [
        item('11', { blocked_by: ['demo#10'], waiting_for: ['demo#10'] }),
        item('10', { pre_enrollment: true }),
      ],
    ])
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#11')).toBeTruthy())
    expect(screen.queryByTestId('graph-node-demo#10')).toBeNull()
    fireEvent.click(screen.getByTestId('node-select-demo#11'))
    // The excluded key removes the reference from the unconfirmed bucket.
    await waitFor(() =>
      expect(screen.queryByTestId('detail-unconfirmed-demo#10')).toBeNull(),
    )
    // The live wait survives through 正在等待; absence never proves closed.
    expect(screen.getByTestId('detail-waiting').textContent).toContain('demo#10')
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('已关闭')
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('状态未确认')
  })

  it('refresh: a still-flagged row stays hidden, a failed refresh keeps the filtered last result, recovery clears the alert', async () => {
    const old = item('10', { pre_enrollment: true })
    const fresh = item('20')
    stubItems([
      () => [old, fresh],
      () => [old, fresh],
      () => new Error('网络中断'),
      () => [old, fresh],
    ])
    mount()
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    // Refresh that still flags the old row: it stays hidden.
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByRole('button', { name: '刷新' })).not.toHaveProperty('disabled', true))
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()
    expect(screen.queryByRole('alert')).toBeNull()

    // Failing refresh: the retained, filtered last result stays on screen
    // behind the bounded alert.
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('刷新失败，显示的是上次结果')
    expect(alert.textContent).toContain('网络异常')
    expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy()
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    // Recovery clears the alert; the hidden row never reappears.
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
    expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy()
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()
  })

  it('a scope change after a failed refresh never inherits the old scope’s data or stale mark', async () => {
    stubItems([
      () => [item('20'), item('10', { project: 'beta', pre_enrollment: true })],
      () => new Error('网络中断'),
      () => [item('21', { project: 'beta' })],
    ])
    const { rerender } = mount()
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy())

    // Failed refresh in demo scope.
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('上次结果')

    // Switching to beta clears both the alert and demo's retained rows.
    rerender({ project: 'beta' })
    await waitFor(() => expect(screen.getByTestId('ops-item-beta-21')).toBeTruthy())
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByTestId('ops-item-demo-20')).toBeNull()
    // beta's flagged row stays hidden in its own scope.
    expect(screen.queryByTestId('ops-item-beta-10')).toBeNull()
  })
})
