import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsArea from './OpsArea'
import { jsonResponse } from '../../test/helpers'
import type { OpsLocateTarget } from './contracts'

// Issue #646 cross-entry navigation, resolved by the shell (OpsArea):
// - a collab entry (from the usage / replay entry) opens the specified
//   issue's replay — closed issues included — on the logs subview's
//   inline CollabView;
// - a logs entry lands on 原始日志 and runs exactly one locate query;
// - switching sub-tabs or the shared project never revives the old
//   locate and never re-fires its query.

const collabReport = {
  project: 'demo',
  issue: '42',
  members: [
    { id: 'shell', role: 'worker', name: 'shell', rounds: [{ round: 1, task: '复盘' }] },
  ],
  review: { rounds: [{ round: 1, reviewer: 'review', decision: 'approve' }], ready: false, reasons: ['等待合并'] },
}

function stubFetch() {
  const calls: string[] = []
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    calls.push(path)
    const base = path.split('?')[0]
    if (base === '/api/projects') return jsonResponse({ projects: ['demo', 'other'] })
    if (base === '/api/logs/collaboration') return jsonResponse(collabReport)
    if (base === '/api/logs') return jsonResponse({ events: [] })
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return calls
}

const logCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs?'))
const collabCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs/collaboration'))

async function renderArea(entry?: { target: OpsLocateTarget; nonce: number }) {
  const calls = stubFetch()
  const user = userEvent.setup()
  const view = render(<OpsArea onOpenIssue={vi.fn()} entry={entry} />)
  return { calls, user, ...view }
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('OpsArea cross-entry navigation', () => {
  it('a collab entry opens the specified issue replay on the logs subview', async () => {
    const { calls } = await renderArea({
      target: { view: 'collab', project: 'demo', issue: '42' },
      nonce: 1,
    })
    // The replay is fetched for the requested project+issue (works for a
    // closed issue: CollabView reads /api/logs/collaboration directly).
    await waitFor(() =>
      expect(collabCalls(calls)).toEqual(['/api/logs/collaboration?project=demo&issue=42']),
    )
    expect(screen.getByText(/协作与审查复盘 · demo #42/)).toBeTruthy()
  })

  it('a logs entry runs exactly one locate query', async () => {
    const { calls } = await renderArea({
      target: { view: 'logs', locate: { project: 'demo', issue: '42' } },
      nonce: 1,
    })
    await waitFor(() => expect(logCalls(calls)).toEqual(['/api/logs?project=demo&issue=42&page=1']))
  })

  it('switching sub-tabs away and back does not revive the locate', async () => {
    const { calls, user } = await renderArea({
      target: { view: 'logs', locate: { project: 'demo', issue: '42' } },
      nonce: 1,
    })
    await waitFor(() => expect(logCalls(calls)).toHaveLength(1))
    await user.click(screen.getByRole('tab', { name: '工单总览' }))
    await user.click(screen.getByRole('tab', { name: '原始日志' }))
    // The locate is gone with the remount, so no located query is re-fired —
    // still the single original call, and the inherited filters are empty.
    expect(logCalls(calls)).toEqual(['/api/logs?project=demo&issue=42&page=1'])
    expect(screen.getByLabelText('日志工单号筛选')).toHaveProperty('value', '')
  })

  it('switching the shared project does not re-fire the old locate query', async () => {
    const { calls, user } = await renderArea({
      target: { view: 'logs', locate: { project: 'demo', issue: '42' } },
      nonce: 1,
    })
    await waitFor(() => expect(logCalls(calls)).toHaveLength(1))
    await waitFor(() => expect(screen.getByLabelText('日志项目筛选')).toContainHTML('other'))
    await user.selectOptions(screen.getByLabelText('日志项目筛选'), 'other')
    // The locate is cleared without any follow-up fetch: still one query,
    // and the inherited issue filter was dropped with the old scope.
    expect(logCalls(calls)).toEqual(['/api/logs?project=demo&issue=42&page=1'])
    expect(screen.getByLabelText('日志工单号筛选')).toHaveProperty('value', '')
  })

  it('a collab entry re-fired with the same target reopens the replay once', async () => {
    const { calls, rerender } = await renderArea({
      target: { view: 'collab', project: 'demo', issue: '42' },
      nonce: 1,
    })
    await waitFor(() => expect(collabCalls(calls)).toHaveLength(1))
    rerender(
      <OpsArea
        onOpenIssue={vi.fn()}
        entry={{ target: { view: 'collab', project: 'demo', issue: '42' }, nonce: 2 }}
      />,
    )
    await waitFor(() => expect(collabCalls(calls)).toHaveLength(2))
    expect(screen.getAllByText(/协作与审查复盘 · demo #42/)).toHaveLength(1)
  })
})
