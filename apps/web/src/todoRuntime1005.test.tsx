import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import Workspace from './components/Workspace'
import { jsonResponse, makeItem } from './test/helpers'
import { resetPendingWritesForTest } from './components/intakeOperation'

// Issue #1005 wave 2 (web): the execution statistics load independently of
// the list (GET /api/items?runtime=omit + GET /api/items/runtime), entering
// 「待我处理」 refreshes immediately, a statistics failure never blocks the
// list or the todo page, a successful statistics read only fills the runtime
// fields of the current project's rows, and a superseded request can never
// overwrite the current list or statistics.

function stub(routes: Record<string, (path: string) => Response | Promise<Response>>) {
  const calls: string[] = []
  const fetchMock = vi.fn(async (path: string) => {
    calls.push(String(path))
    const route = routes[Object.keys(routes).find((k) => String(path).startsWith(k)) ?? '']
    if (!route) throw new Error('unexpected fetch: ' + path)
    return await route(String(path))
  })
  vi.stubGlobal('fetch', fetchMock)
  return { calls, fetchMock }
}

afterEach(() => {
  cleanup()
  resetPendingWritesForTest()
  vi.unstubAllGlobals()
})

function shellRoutes(extra: Record<string, (path: string) => Response | Promise<Response>>) {
  return {
    '/api/projects': () => jsonResponse({ projects: ['demo', 'beta'], model_enabled: true }),
    '/api/status': () => jsonResponse({ projects: [{ name: 'demo', base: 'demo-branch' }, { name: 'beta', base: 'beta-branch' }] }),
    ...extra,
  }
}

// The lightweight list must be requested with runtime=omit.
const listRoute = (items: unknown) => (path: string) => {
  expect(path).toContain('runtime=omit')
  return jsonResponse({ items })
}

const usage = { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 5, output_tokens: 7, cache_read_tokens: 0, cache_write_tokens: 0 }

describe('#1005 web: independent runtime statistics', () => {
  it('requests the lightweight list and the runtime read fills the statistics columns only', async () => {
    // The lightweight list arrives without any runtime fields; the columns
    // read 未记录 until the independent runtime read fills them.
    const item = makeItem({ issue: { id: '42', title: '统计补齐', body: '' }, status: 'running' })
    const { mock, user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': (path) => {
        expect(path).toContain('project=demo')
        return jsonResponse({
          items: [{ project: 'demo', issue_id: '42', first_start: { started_at: '2025-05-30T09:00:00Z', kind: 'team-start' }, usage }],
        })
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    const row = await screen.findByTestId('ops-item-demo-42')
    await waitFor(() => {
      expect(within(row).getByTestId('tokens-cell')).toHaveTextContent('12')
    })
    expect(within(row).getByTestId('first-start-cell')).not.toHaveTextContent('未记录')
    // Both reads happened, list lightweight and runtime scoped to the project.
    expect(mock.calls.some((c) => c.startsWith('/api/items?project=demo&runtime=omit'))).toBe(true)
    expect(mock.calls.some((c) => c.startsWith('/api/items/runtime?project=demo'))).toBe(true)
  })

  async function renderShell(extra: Record<string, (path: string) => Response | Promise<Response>>) {
    const mock = stub(shellRoutes(extra))
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    return { mock, user }
  }

  it('a runtime failure never blocks the list or the todo page', async () => {
    const item = makeItem({ status: 'needs_input', question_id: 'q-1', detail: '请确认' })
    const { user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => jsonResponse({ error: 'archive locked' }, 503),
      '/api/issues/discussion': () => jsonResponse({ messages: [] }),
    })
    // The sidebar badge and the todo page still work on the lightweight list.
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /待我处理\s*1/ })).toBeVisible()
    })
    await user.click(screen.getByRole('button', { name: /待我处理/ }))
    expect(await screen.findByTestId('todo-row-demo-42')).toBeVisible()
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('1')
    // Back on the list page the statistics failure is named, not silent.
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    expect(await screen.findByTestId('runtime-error')).toHaveTextContent('执行统计读取失败')
  })

  it('the runtime notice distinguishes first failure from a stale previous result', async () => {
    const item = makeItem({ issue: { id: '42', title: '统计过期', body: '' }, status: 'running' })
    let first = true
    const { user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => {
        if (first) {
          first = false
          return jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage }] })
        }
        return jsonResponse({ error: 'archive locked' }, 503)
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    const row = await screen.findByTestId('ops-item-demo-42')
    await waitFor(() => {
      expect(within(row).getByTestId('tokens-cell')).toHaveTextContent('12')
    })
    await user.click(screen.getByRole('button', { name: '刷新' }))
    // The previous statistics stay on screen and the notice says so.
    expect(await screen.findByTestId('runtime-stale')).toHaveTextContent('执行统计刷新失败，统计列显示的是上次结果')
    expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
    // Recovery clears the stale notice and refreshes the statistics.
  })

  it('a successful statistics refresh clears the stale notice', async () => {
    const item = makeItem({ issue: { id: '42', title: '统计恢复', body: '' }, status: 'running' })
    let calls = 0
    const { user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => {
        calls++
        if (calls === 1) return jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage }] })
        if (calls === 2) return jsonResponse({ error: 'archive locked' }, 503)
        return jsonResponse({ items: [] })
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-42')
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByTestId('runtime-stale')).toBeVisible()
    await user.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => {
      expect(screen.queryByTestId('runtime-stale')).toBeNull()
    })
    // An empty statistics read proves the fields are gone: 未记录, not the old value.
    expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('未记录')
  })

  it('entering 「待我处理」 from another page issues a fresh list read', async () => {
    const item = makeItem({ status: 'needs_input', question_id: 'q-1' })
    const { mock, user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => jsonResponse({ items: [] }),
    })
    await screen.findByLabelText('选择项目')
    await waitFor(() => {
      expect(mock.calls.some((c) => c.startsWith('/api/items?project=demo'))).toBe(true)
    })
    const before = mock.calls.filter((c) => c.startsWith('/api/items?project=demo')).length
    await user.click(screen.getByRole('button', { name: /待我处理/ }))
    await screen.findByTestId('todo-row-demo-42')
    await waitFor(() => {
      expect(mock.calls.filter((c) => c.startsWith('/api/items?project=demo')).length).toBeGreaterThan(before)
    })
  })

  it('a runtime response without a valid items array follows the failure path, not an empty success', async () => {
    const item = makeItem({ issue: { id: '42', title: '缺 items', body: '' }, status: 'running' })
    // First read: the response has no items array — a first failure, so the
    // notice is the plain read-failure one and nothing was assumed empty.
    let calls = 0
    const { user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => {
        calls++
        if (calls === 1) return jsonResponse({ error: 'malformed' })
        if (calls === 2) return jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage }] })
        return jsonResponse({})
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-42')
    expect(await screen.findByTestId('runtime-error')).toHaveTextContent('执行统计读取失败')
    // A later success fills the column normally.
    await user.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => {
      expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
    })
    // After a success, another response without a valid items array keeps
    // the previous projection and reports stale — it must not wipe 12 to
    // 未记录 by posing as an empty success.
    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByTestId('runtime-stale')).toHaveTextContent('执行统计刷新失败，统计列显示的是上次结果')
    expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
  })

  it('a superseded runtime response never overwrites the refreshed todo rows', async () => {
    const item = makeItem({ issue: { id: '42', title: '旧请求', body: '' }, status: 'running' })
    let releaseRuntime: (() => void) | undefined
    const held = new Promise<Response>((resolve) => {
      releaseRuntime = () => resolve(jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage: { ...usage, input_tokens: 999 } }] }))
    })
    let first = true
    const { user } = await renderShell({
      '/api/items?': (path) => {
        expect(path).toContain('runtime=omit')
        if (first) {
          first = false
          return jsonResponse({ items: [item] })
        }
        // The todo-entry refresh returns a fresh question; the old runtime
        // response must not be applied to this newer generation.
        return jsonResponse({ items: [makeItem({ issue: { id: '42', title: '旧请求', body: '' }, status: 'needs_input', question_id: 'q-fresh' })] })
      },
      '/api/items/runtime?': (path) => {
        if (path.includes('project=beta')) {
          return jsonResponse({ items: [{ project: 'beta', issue_id: '42', usage }] })
        }
        return held
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-42')
    await user.click(screen.getByRole('button', { name: /待我处理/ }))
    await screen.findByTestId('todo-row-demo-42')
    releaseRuntime?.()
    await held
    // The fresh rows survive; the late response did not overwrite anything.
    await waitFor(() => {
      expect(screen.getByTestId('todo-row-demo-42')).toBeVisible()
    })
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('1')
  })

  it('an older runtime response that lands after a newer one never overwrites the new statistics', async () => {
    // Two independent runtime reads for the same project: the newer read
    // succeeds first, the older one returns afterwards. The stale value
    // must not overwrite the fresh one.
    const item = makeItem({ issue: { id: '42', title: '乱序统计', body: '' }, status: 'running' })
    let runtimeCalls = 0
    let releaseOld: (() => void) | undefined
    const oldResponse = new Promise<Response>((resolve) => {
      releaseOld = () => resolve(jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage: { ...usage, input_tokens: 900, output_tokens: 100 } }] }))
    })
    const { user } = await renderShell({
      '/api/items?': listRoute([item]),
      '/api/items/runtime?': () => {
        runtimeCalls++
        if (runtimeCalls === 1) return oldResponse
        return jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage }] })
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-42')
    // Trigger a refresh: the new statistics read succeeds while the old one
    // is still pending.
    await user.click(screen.getByRole('button', { name: '刷新' }))
    await waitFor(() => {
      expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
    })
    // Now the old response arrives — it must be discarded.
    releaseOld?.()
    await oldResponse
    expect(within(screen.getByTestId('ops-item-demo-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
    expect(screen.queryByTestId('runtime-stale')).toBeNull()
    expect(screen.queryByTestId('runtime-error')).toBeNull()
  })

  it('switching projects keeps the current project’s statistics, todos and sidebar when an old response lands late', async () => {
    // Same issue id in two projects with very different statistics; the
    // demo response is held until beta is already current.
    const demoItem = makeItem({ issue: { id: '42', title: 'demo 工单', body: '' }, status: 'running' })
    const betaItem = makeItem({ project: 'beta', issue: { id: '42', title: 'beta 工单', body: '' }, status: 'needs_input', question_id: 'q-b' })
    let releaseDemo: (() => void) | undefined
    const demoResponse = new Promise<Response>((resolve) => {
      releaseDemo = () => resolve(jsonResponse({ items: [{ project: 'demo', issue_id: '42', usage: { ...usage, input_tokens: 900, output_tokens: 100 } }] }))
    })
    const { mock, user } = await renderShell({
      '/api/items?': (path) => {
        if (path.includes('project=demo')) return jsonResponse({ items: [demoItem] })
        return jsonResponse({ items: [betaItem] })
      },
      '/api/items/runtime?': (path) => {
        if (path.includes('project=demo')) return demoResponse
        return jsonResponse({ items: [{ project: 'beta', issue_id: '42', usage: { ...usage, input_tokens: 3, output_tokens: 9 } }] })
      },
    })
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-42')
    // Actually switch to beta: the sidebar badge and todo reflect beta's
    // open ticket, and the beta statistics fill in.
    await user.selectOptions(await screen.findByLabelText('选择项目'), 'beta')
    const betaRow = await screen.findByTestId('ops-item-beta-42')
    await waitFor(() => {
      expect(within(betaRow).getByTestId('tokens-cell')).toHaveTextContent('12')
    })
    expect(screen.getByRole('button', { name: /待我处理\s*1/ })).toBeVisible()
    // Now the late demo response (1000 tokens, same issue id 42) arrives;
    // beta's statistics, todos and sidebar must stay untouched.
    releaseDemo?.()
    await demoResponse
    await waitFor(() => {
      expect(mock.calls.some((c) => c.startsWith('/api/items/runtime?project=beta'))).toBe(true)
    })
    expect(within(screen.getByTestId('ops-item-beta-42')).getByTestId('tokens-cell')).toHaveTextContent('12')
    expect(screen.queryByTestId('ops-item-demo-42')).toBeNull()
    expect(screen.getByRole('button', { name: /待我处理\s*1/ })).toBeVisible()
    await user.click(screen.getByRole('button', { name: /待我处理/ }))
    expect(await screen.findByTestId('todo-row-beta-42')).toBeVisible()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
  })
})
