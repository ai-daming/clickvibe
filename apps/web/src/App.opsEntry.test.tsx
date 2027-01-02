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
  default: ({
    onLocate,
    focusIssue,
  }: {
    onLocate?: (t: OpsLocateTarget) => void
    focusIssue?: { project: string; issue: string } | null
  }) => (
    <>
      <button type="button" onClick={() => onLocate?.({ view: 'logs', locate: { project: 'demo', issue: '42' } })}>
        复盘内定位日志
      </button>
      <button type="button" onClick={() => onLocate?.({ view: 'usage', locate: { project: 'demo', issue: '42' } })}>
        复盘内定位用量
      </button>
      <button type="button" onClick={() => onLocate?.({ view: 'collab', project: 'demo', issue: '42' })}>
        复盘内定位协作
      </button>
      <span data-testid="focus-issue">{focusIssue ? `${focusIssue.project}#${focusIssue.issue}` : ''}</span>
    </>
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
    if (base === '/api/usage') return jsonResponse({ generated: '2025-01-01T00:00:00Z', time_zone: 'UTC', rows: [], details: [], gaps: [] })
    if (base === '/api/model-quota-plans') return jsonResponse({ revision: 0, plans: [] })
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return calls
}

const logCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs?'))
const usageCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/usage?'))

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
    await user.click(screen.getByRole('tab', { name: '工作台' }))
    // Manually enter 运维与观察: the old entry must be gone — the shell
    // lands on 工单总览 and never re-fires the locate query.
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    expect(logCalls(calls)).toEqual([LOG_QUERY])
    expect(screen.queryByText(/协作与审查复盘/)).toBeNull()
  })

  it('a usage locate lands on 模型用量 in 系统与管理 and a manual re-entry does not replay it', async () => {
    const calls = stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByRole('button', { name: '复盘内定位用量' })

    await user.click(screen.getByRole('button', { name: '复盘内定位用量' }))
    await waitFor(() => expect(usageCalls(calls)).toHaveLength(1))
    expect(usageCalls(calls)[0]).toContain('project=demo')
    expect(usageCalls(calls)[0]).toContain('issue=42')
    expect(screen.getByRole('tab', { name: '模型用量', selected: true })).toBeTruthy()
    expect(screen.getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
    expect(screen.getByRole('button', { name: '用量明细', pressed: true })).toBeVisible()
    expect(screen.getByLabelText('用量项目筛选')).toBeEnabled()
    expect(calls).not.toContain('/api/model-quota-plans')
    await user.click(screen.getByRole('button', { name: '运行与额度' }))
    expect(await screen.findByText('暂无套餐或凭据上报。')).toBeVisible()
    expect(calls.filter((path) => path.startsWith('/api/model-quota-plans'))).toEqual(['/api/model-quota-plans'])
    await user.click(screen.getByRole('button', { name: '用量明细' }))
    expect(screen.getByLabelText('用量项目筛选')).toHaveValue('demo')
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('42')
    expect(usageCalls(calls)).toHaveLength(1)

    await user.click(screen.getByRole('tab', { name: '工作台' }))
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    expect(usageCalls(calls)).toHaveLength(1)
  })

  it('a collab locate resolves through the workbench issue jump instead of an ops entry', async () => {
    stubFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByRole('button', { name: '复盘内定位协作' })

    await user.click(screen.getByRole('button', { name: '复盘内定位协作' }))
    expect(screen.getByTestId('focus-issue')).toHaveTextContent('demo#42')
    expect(screen.getByRole('tab', { name: '工作台', selected: true })).toBeTruthy()
    expect(screen.queryByLabelText('运维与观察')).toBeNull()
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
    await user.click(screen.getByRole('tab', { name: '工作台' }))
    await user.click(screen.getByRole('button', { name: '复盘内定位日志' }))
    expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy()
    await waitFor(() => expect(logCalls(calls)).toEqual([LOG_QUERY, LOG_QUERY]))
  })
})
