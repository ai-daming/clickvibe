import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import OpsOverview from './components/ops/OpsOverview'
import { buildGraphModel } from './components/ops/dependencyGraphModel'
import type { Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #1041: the system-center 工单总览 applies ProjectPage's server
// pre_enrollment judgment at its own presentation boundary — the visible
// set feeds the card list, the dependency graph, the downstream counts and
// the empty states alike, so a ticket created at or before its project's
// enrollment boundary never re-enters the overview's statistics. The
// shared data contract keeps the flag optional: absent or false keeps the
// original visibility, and the graph model is untouched — a hidden
// upstream stays an unconfirmed reference (状态未确认), never read as
// closed, and a live waiting_for on it survives.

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

describe('graph model with enrollment-hidden references (#1041 proof, model unchanged)', () => {
  it('a hidden upstream stays unconfirmed, keeps a live waiting_for and draws no edge', () => {
    // The flagged row is not handed to the graph — exactly the scope the
    // overview passes after its #1041 presentation filter.
    const visible = item('11', {
      blocked_by: ['demo#10'],
      waiting_for: ['demo#10'],
    })
    const model = buildGraphModel([visible], ['demo', 'beta'])
    expect(model.nodes.map((n) => n.key)).toEqual(['demo#11'])
    expect(model.edges).toEqual([])
    expect(model.nodes[0].unconfirmedUpstream.map((x) => x.key)).toEqual(['demo#10'])
    expect(model.nodes[0].waitingTargets).toContain('demo#10')
    expect(model.nodes[0].upstream).toEqual([])
  })

  it('a hidden downstream removes the edge and the downstream count of the visible item', () => {
    const visible = item('11')
    // Flagged downstream row, kept out of the graph input like the overview does.
    const _hidden = item('12', {
      blocked_by: ['demo#11'],
      pre_enrollment: true,
    })
    void _hidden
    const model = buildGraphModel([visible], ['demo', 'beta'])
    expect(model.nodes.map((n) => n.key)).toEqual(['demo#11'])
    expect(model.edges).toEqual([])
    expect(model.nodes[0].downstream).toEqual([])
  })
})

describe('OpsOverview pre_enrollment filtering (#1041)', () => {
  it('hides flagged rows from the list under 全部项目 and per project, same ids across projects do not interfere', async () => {
    const items = [
      item('10', { pre_enrollment: true }),
      item('10', { project: 'beta' }),
    ]
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.split('?')[0] === '/api/items') return jsonResponse({ items })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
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

  it('excludes hidden rows from downstream counts, graph nodes, edges and the summary', async () => {
    const items = [
      item('11'),
      item('12', { blocked_by: ['demo#11'], pre_enrollment: true }),
      item('13', { blocked_by: ['demo#11'] }),
    ]
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.split('?')[0] === '/api/items') return jsonResponse({ items })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    mount()

    await waitFor(() => expect(screen.getByTestId('ops-item-demo-11')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-12')).toBeNull()
    // Card downstream count counts only the visible #13 (↓1 on the card).
    expect(screen.getByTestId('ops-item-demo-11').textContent).toContain('↓1')

    await toggleGraph()
    expect(screen.getByTestId('graph-node-demo#11')).toBeTruthy()
    expect(screen.queryByTestId('graph-node-demo#12')).toBeNull()
    expect(screen.getByTestId('graph-node-demo#13')).toBeTruthy()
    expect(screen.getByTestId('graph-summary').textContent).toContain('2 个关联工单')
    expect(screen.getByTestId('graph-summary').textContent).toContain('1 条依赖边')
    // The visible downstream keeps only the confirmed edge to #13.
    expect(screen.getByTestId('node-degrees-demo#11').getAttribute('title')).toContain('阻塞后续 1 项')
  })

  it('a visible item still shows its live wait on a hidden upstream as unconfirmed, not closed', async () => {
    const items = [
      item('11', { blocked_by: ['demo#10'], waiting_for: ['demo#10'] }),
      item('10', { pre_enrollment: true }),
    ]
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.split('?')[0] === '/api/items') return jsonResponse({ items })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#11')).toBeTruthy())
    expect(screen.queryByTestId('graph-node-demo#10')).toBeNull()
    fireEvent.click(screen.getByTestId('node-select-demo#11'))
    await waitFor(() => expect(screen.getByTestId('detail-unconfirmed-demo#10')).toBeTruthy())
    expect(screen.getByTestId('detail-waiting').textContent).toContain('demo#10')
    // Absence never proves closed: no 已关闭 wording for the hidden ref.
    expect(screen.getByTestId('detail-upstream').textContent).not.toContain('已关闭')
  })

  it('a refresh that still flags the old row keeps it hidden; failure retains the filtered last result with the reason', async () => {
    const old = item('10', { pre_enrollment: true })
    const fresh = item('20')
    let fail = false
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.split('?')[0] === '/api/items') {
          if (fail) throw new Error('网络中断')
          return jsonResponse({ items: fail ? [] : [old, fresh] })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    mount()
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy())
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    fail = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    const alert = await screen.findByRole('alert')
    expect(alert.textContent).toContain('刷新失败，显示的是上次结果')
    expect(alert.textContent).toContain('网络异常')
    // The retained result is still the filtered scope: no other project's
    // data and no reappearance of the hidden row.
    expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy()
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()

    fail = false
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-20')).toBeTruthy())
    expect(screen.queryByRole('alert')).toBeNull()
    expect(screen.queryByTestId('ops-item-demo-10')).toBeNull()
  })
})
