import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import Workspace from './components/Workspace'
import type { Item } from './api/types'
import { flushInitialLoad, jsonResponse, makeItem } from './test/helpers'

// Workspace regressions for #844: a missing/invalid items array is never
// accepted as an empty refresh (the previous same-scope result stays behind
// a bounded failure mark), and the shared team dialog cannot keep operating
// on an item that a refresh has removed.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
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

async function openGraph(itemsState: { list: Item[]; malformed: boolean }) {
  const fetchMock = vi.fn(async (path: string) => {
    const base = path.split('?')[0]
    const q = new URLSearchParams(path.split('?')[1] ?? '')
    if (base === '/api/projects') return jsonResponse({ projects: ['demo'] })
    if (base === '/api/conversations') return jsonResponse({ conversations: [] })
    if (base === '/api/items') {
      if (itemsState.malformed) return jsonResponse({})
      return jsonResponse({ items: itemsState.list })
    }
    if (base === '/api/logs/collaboration') return jsonResponse(collab(q.get('project') ?? '', q.get('issue') ?? ''))
    if (base === '/api/status') return jsonResponse({ projects: ['demo'] })
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  render(<Workspace />)
  await flushInitialLoad()
  fireEvent.click(screen.getByRole('button', { name: '工单列表' }))
  await waitFor(() => expect(screen.getByTestId('project-toggle-graph')).toBeTruthy())
  fireEvent.click(screen.getByTestId('project-toggle-graph'))
  await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
  await waitFor(() => expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy())
  return fetchMock
}

describe('Workspace items loader (#844)', () => {
  it('a missing items array is not an empty refresh: previous graph data stays with a bounded failure, then recovers', async () => {
    const state = { list: [item('a')], malformed: false }
    await openGraph(state)
    state.malformed = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('graph-error')).toBeTruthy())
    expect(screen.getByTestId('graph-error').textContent).toContain('items')
    expect(screen.getByTestId('graph-error').textContent).toContain('上次结果')
    // The verified node is preserved, not blanked into an "empty" graph.
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
    state.malformed = false
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('graph-error')).toBeNull())
    expect(screen.getByTestId('graph-node-demo#a')).toBeTruthy()
  })

  it('a team dialog for a removed item closes instead of continuing to operate on it', async () => {
    const state = { list: [item('a'), item('b')], malformed: false }
    await openGraph(state)
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    const dialog = await screen.findByTestId('team-dialog')
    expect(dialog.textContent).toContain('#a')
    state.list = [item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
  })

  it('a graph dialog also closes when its target is still listed but now closed (same open predicate as the graph)', async () => {
    const state = { list: [item('a'), item('b')], malformed: false }
    await openGraph(state)
    fireEvent.click(screen.getByTestId('node-team-button-demo#a'))
    await screen.findByTestId('team-dialog')
    // The row is present but closed/delivered: not an open node any more.
    state.list = [item('a', { status: 'closed' }), item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.queryByTestId('team-dialog')).toBeNull())
  })

  it('a historical list team dialog is not closed by the open-membership guard when its item leaves the list', async () => {
    const state = { list: [item('a'), item('b')], malformed: false }
    const fetchMock = await openGraph(state)
    // Back to the list view; open the pre-existing list entry's team.
    fireEvent.click(screen.getByTestId('project-toggle-list'))
    await waitFor(() => expect(screen.getByTestId('ops-item-demo-a')).toBeTruthy())
    fireEvent.click(within(screen.getByTestId('ops-item-demo-a')).getByTestId('open-team'))
    const dialog = await screen.findByTestId('team-dialog')
    expect(dialog.textContent).toContain('#a')
    // The item disappears from /api/items entirely (history/ignored): the
    // list entry's dialog keeps operating — the #844 guard is scoped to
    // graph-originated dialogs only.
    state.list = [item('b')]
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => expect(screen.getByTestId('team-dialog')).toBeTruthy())
    expect(screen.getByTestId('team-dialog').textContent).toContain('#a')
    void fetchMock
  })
})
