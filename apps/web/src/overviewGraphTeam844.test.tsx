import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import OpsOverview from './components/ops/OpsOverview'
import type { Item } from './api/types'
import { jsonResponse, makeItem } from './test/helpers'

// Issue #844 rework: the system 工单总览 graph opens the shared team dialog
// in place (production TeamDialog + useTeamDetail) without navigating away
// or moving the graph selection, a failed same-scope refresh preserves the
// verified data behind a scoped stale/error mark, and a project change
// never lends the old scope's data or error to the new one.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

function item(id: string, patch: Partial<Item> = {}): Item {
  return makeItem({
    issue: { id, title: `工单 ${id}`, body: '' },
    status: 'running',
    ...patch,
  })
}

const collab = (project: string, issue: string) => ({
  project,
  issue,
  members: [],
  review: { rounds: [], ready: false },
})

function mount(props: Partial<Parameters<typeof OpsOverview>[0]> = {}) {
  const onOpenIssue = vi.fn()
  const onProjectChange = vi.fn()
  const utils = render(
    <OpsOverview
      projects={['demo', 'beta']}
      project="demo"
      onProjectChange={onProjectChange}
      onOpenIssue={onOpenIssue}
      {...props}
    />,
  )
  return { ...utils, onOpenIssue, onProjectChange }
}

async function toggleGraph() {
  fireEvent.click(screen.getByTestId('overview-toggle-graph'))
  await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
}

describe('OpsOverview graph team entry (#844 rework)', () => {
  it('shares the issue clock between the graph and dialog, retaining it on refresh failure', async () => {
    const now = Date.parse('2026-03-01T02:03:00Z')
    vi.spyOn(Date, 'now').mockReturnValue(now)
    let fail = false
    let current = item('a', {
      run_seconds: 600,
      run_started_at: '2026-03-01T02:02:00Z',
      run_until: '2026-03-01T02:04:00Z',
    })
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      switch (path.split('?')[0]) {
        case '/api/items': return fail ? jsonResponse({}, 503) : jsonResponse({ items: [current] })
        case '/api/logs/collaboration':
          return jsonResponse({
            ...collab('demo', 'a'),
            runtime: { runs: [{ session: 'historical' }, { session: 'measured', seconds: 0 }] },
          })
        case '/api/status': return jsonResponse({ projects: ['demo'] })
        default: throw new Error(`unexpected fetch: ${path}`)
      }
    }))
    mount()
    await toggleGraph()
    const node = await screen.findByTestId('graph-node-demo#a')
    expect(node).toHaveTextContent('时长 11m')
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    const summary = await screen.findByTestId('team-dialog-summary')
    await waitFor(() => expect(summary).toHaveTextContent('11 分钟'))
    const dialog = screen.getByTestId('team-dialog')
    expect(within(dialog).getByText(/时长 未记录/)).toBeInTheDocument()
    expect(within(dialog).getByText(/时长 0 秒/)).toBeInTheDocument()

    current = item('a', { question_id: 'ask', run_seconds: 660 })
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(node).toHaveTextContent('等待你答复'))
    vi.mocked(Date.now).mockReturnValue(now + 120_000)
    fail = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toHaveTextContent('上次结果'))
    expect(node).toHaveTextContent('时长 11m')
    expect(summary).toHaveTextContent('11 分钟')
  })

  it('opens the team dialog in place from a node card without navigating or moving the selection', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') return jsonResponse({ items: [item('a'), item('b')] })
      if (base === '/api/logs/collaboration') {
        const q = new URLSearchParams(path.split('?')[1] ?? '')
        return jsonResponse(collab(q.get('project') ?? '', q.get('issue') ?? ''))
      }
      if (base === '/api/status') return jsonResponse({ projects: ['demo', 'beta'] })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { onOpenIssue } = mount()

    await toggleGraph()
    // Select A, then open B's team from B's card.
    fireEvent.click(screen.getByTestId('graph-node-demo#a'))
    expect(screen.getByTestId('detail-id').textContent).toContain('a')
    fireEvent.click(screen.getByTestId('node-team-button-demo#b'))
    const dialog = await screen.findByTestId('team-dialog')
    expect(dialog.textContent).toContain('#b')
    // No workspace jump happened and the graph selection is still A.
    expect(onOpenIssue).not.toHaveBeenCalled()
    expect(screen.getByTestId('detail-id').textContent).toContain('a')
    // The production hook fetched the exact B scope.
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([p]) => String(p).includes('project=demo&issue=b'))).toBe(
        true,
      ),
    )
    // Closing the dialog returns to the graph with the selection intact.
    fireEvent.mouseDown(screen.getByTestId("team-dialog-backdrop"))
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
    expect(screen.getByTestId('detail-id').textContent).toContain('a')
  })

  it('does not fetch team data while no dialog is open', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') return jsonResponse({ items: [item('a')] })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    expect(fetchMock.mock.calls.some(([p]) => String(p).includes('collaboration'))).toBe(false)
  })

  it('a failed same-scope refresh keeps the verified graph behind a scoped stale mark', async () => {
    let fail = false
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') {
        if (fail) throw new Error('读取工单失败')
        return jsonResponse({ items: [item('a')] })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    fail = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
    // The previously verified node data is preserved, not blanked.
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
  })

  it('a missing items array is not an empty refresh: previous data and stale mark stay', async () => {
    let malformed = false
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') {
        if (malformed) return jsonResponse({})
        return jsonResponse({ items: [item('a')] })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    malformed = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    expect(screen.getByTestId('graph-error').textContent).toContain('items')
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
    // The verified node stays on screen — no silent blanking.
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
    // Recovery clears the failure and refreshes the data.
    malformed = false
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('graph-error')).toBeNull())
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
  })

  it('a team dialog closes when its item is removed by a refresh or leaves the scope', async () => {
    let items: Item[] = [item('a'), item('b')]
    let project = 'demo'
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') {
        const q = new URLSearchParams(path.split('?')[1] ?? '')
        if (q.get('project') === 'beta') return jsonResponse({ items: [item('k1', { project: 'beta' })] })
        return jsonResponse({ items: items.filter((it) => it.project === project) })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { rerender } = mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    await screen.findByTestId('team-dialog')
    // Removal: the refresh no longer carries demo#a.
    items = [item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
    // Scope filter change likewise closes any open dialog.
    items = [item('a'), item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    await screen.findByTestId('team-dialog')
    rerender(
      <OpsOverview projects={['demo', 'beta']} project="beta" onProjectChange={vi.fn()} onOpenIssue={vi.fn()} />,
    )
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
  })

  it('a project change never lends the old scope’s data or error to the new scope', async () => {
    let betaFail = false
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      const q = new URLSearchParams(path.split('?')[1] ?? '')
      if (base === '/api/items') {
        if (q.get('project') === 'beta') {
          if (betaFail) throw new Error('beta 读取失败')
          return jsonResponse({ items: [item('b1', { project: 'beta' })] })
        }
        return jsonResponse({ items: [item('a')] })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { rerender } = mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy(), { timeout: 5000 })
    // Switch to beta while its read fails: no demo node or demo error text remains.
    betaFail = true
    rerender(
      <OpsOverview
        projects={['demo', 'beta']}
        project="beta"
        onProjectChange={vi.fn()}
        onOpenIssue={vi.fn()}
      />,
    )
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    // The new scope's own failure is not marked stale: no retained result exists.
    expect(screen.getByTestId('graph-error').textContent).not.toContain('上次结果')
    expect(screen.queryByTestId('graph-node-demo#a')).toBeNull()
    // And once beta succeeds, only beta nodes show.
    betaFail = false
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-node-beta#b1')).toBeTruthy())
    expect(screen.queryByTestId('graph-error')).toBeNull()
  })

  it('a failed refresh before any verified result never claims a retained result', async () => {
    let fail = true
    const fetchMock = vi.fn(async (path: string) => {
      if (path.split('?')[0] === '/api/items') {
        if (fail) throw new Error('读取工单失败')
        return jsonResponse({ items: [item('a')] })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    // Initial read failed: plain error, no stale wording — nothing was kept.
    expect(screen.getByTestId('graph-error').textContent).not.toContain('上次结果')
    // A manual refresh that fails again must not suddenly claim one either.
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    expect(screen.getByTestId('graph-error').textContent).not.toContain('上次结果')
    // First verified result (here: an empty open list counts too) clears it.
    fail = false
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('graph-error')).toBeNull())
    // A later failure then correctly marks the retained (empty) result stale.
    fail = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
  })

  it('a graph team dialog closes when its target is still listed but now closed (open predicate, not mere presence)', async () => {
    let rows = [item('a'), item('b')]
    const fetchMock = vi.fn(async (path: string) => {
      const base = path.split('?')[0]
      if (base === '/api/items') return jsonResponse({ items: rows })
      if (base === '/api/logs/collaboration') {
        const q = new URLSearchParams(path.split('?')[1] ?? '')
        return jsonResponse(collab(q.get('project') ?? '', q.get('issue') ?? ''))
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    mount()
    await toggleGraph()
    await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    await screen.findByTestId('team-dialog')
    // The row stays in the response but closed/delivered: the dialog must
    // not keep operating on it.
    rows = [item('a', { status: 'closed' }), item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
  })
})
