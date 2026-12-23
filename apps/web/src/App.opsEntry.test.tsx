import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse } from './test/helpers'
import type { OpsLocateTarget } from './components/ops/contracts'

// Issue #646 App-layer regression: a cross-half entry delivered to the ops
// half is consumed exactly once. After the workbench fires a locate and the
// user returns to the workspace through the main navigation (or openIssue),
// manually entering 运维与观察 again must not replay the old target or
// re-fire its query — only a fresh locate (new nonce) ever re-fires.

// The real workbench needs a selected conversation to reach CollabView's
// locate; the shell contract under test here is just "onLocate delivers a
// nonce-stamped entry to the ops half", so Workspace is stood in by a
// button firing the locate target directly.
vi.mock('./components/Workspace', () => ({
  default: ({ onLocate }: { onLocate?: (t: OpsLocateTarget) => void }) => (
    <button type="button" onClick={() => onLocate?.({ view: 'logs', locate: { project: 'demo', issue: '42' } })}>
      复盘内定位日志
    </button>
  ),
}))

const LOG_QUERY = '/api/logs?project=demo&issue=42&page=1'

function stubFetch() {
  const calls: string[] = []
  const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
    const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
    calls.push(path)
    const base = path.split('?')[0]
    if (base === '/api/projects') return jsonResponse({ projects: ['demo'] })
    if (base === '/api/logs') return jsonResponse({ events: [] })
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return calls
}

const logCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs?'))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('App ops entry consumption', () => {
  it('a manual re-entry after navigating away does not replay the old locate', async () => {
    const calls = stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByRole('button', { name: '复盘内定位日志' })

    await user.click(screen.getByRole('button', { name: '复盘内定位日志' }))
    // The locate lands on 原始日志 and runs exactly one query.
    await waitFor(() => expect(logCalls(calls)).toEqual([LOG_QUERY]))
    expect(screen.getByLabelText('日志工单号筛选')).toHaveProperty('value', '42')

    // Back to the workspace via the main navigation: the ops half unmounts.
    await user.click(screen.getByRole('tab', { name: '需求工作台' }))
    // Manually enter 运维与观察: the old entry must be gone — the shell
    // lands on 工单总览 and never re-fires the locate query.
    await user.click(screen.getByRole('tab', { name: '运维与观察' }))
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    expect(logCalls(calls)).toEqual([LOG_QUERY])
    expect(screen.queryByText(/协作与审查复盘/)).toBeNull()
  })

  it('firing the same target again from the workbench re-locates once more', async () => {
    const calls = stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByRole('button', { name: '复盘内定位日志' })

    await user.click(screen.getByRole('button', { name: '复盘内定位日志' }))
    await waitFor(() => expect(logCalls(calls)).toEqual([LOG_QUERY]))
    // Deliberate re-locate: back to the workspace and fire the same target
    // again — a fresh nonce, exactly one additional query.
    await user.click(screen.getByRole('tab', { name: '需求工作台' }))
    await user.click(screen.getByRole('button', { name: '复盘内定位日志' }))
    expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy()
    await waitFor(() => expect(logCalls(calls)).toEqual([LOG_QUERY, LOG_QUERY]))
  })
})
