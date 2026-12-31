import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { flushInitialLoad, jsonResponse, makeConv, makeItem } from './test/helpers'
import {
  pendingStrip,
  scopedQueueProjects,
  sessionRows,
  teamActivityLines,
} from './components/workbench/workbenchModel'
import type { Item } from './api/types'

// Issue #1084 / #1136 workbench home: strictly the sidebar's currently
// selected project — no 项目范围 switch, no cross-project rows or fetches,
// an empty project stays empty, and the refresh failure contract (last
// valid snapshot + bounded error + retry).

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  window.history.replaceState(null, '', '/')
})

function item(project: string, id: string, patch: Partial<Item> = {}): Item {
  return makeItem({
    project,
    issue: { id, title: `${project} 工单 ${id}`, body: '' },
    status: 'running',
    ...patch,
  })
}

function statusPayload(queue: { issue: string; stage: string; drifts: number }[] = []) {
  return {
    projects: [{ name: 'demo', base: 'dev', queue }],
    runners: [],
    teams: [
      {
        project: 'demo',
        issue: '42',
        ttl_seconds: 60,
        waiting: false,
        started: true,
        snapshot: {
          used_seconds: 10,
          limit_seconds: 100,
          paused: false,
          watchdog_seconds: 5,
          rotate_bytes: 1000,
          members: [
            { id: 'lead', role: 'lead', state: 'working', activity: '核对验收项', elapsed_seconds: 30, idle_seconds: 0, tool_active: false, context_bytes: 1, rotations: 0 },
          ],
        },
      },
    ],
    channels: { intake: { state: 'connected' }, feishu: { state: 'connected' } },
    audit_preservation: { pending: 0, complete: true },
  }
}

type Routes = Record<string, (path: string) => unknown>

function makeFetch(routes: Routes) {
  return vi.fn(async (path: string) => {
    const base = path.split('?')[0]
    const route = routes[base]
    if (!route) throw new Error('unexpected fetch: ' + path)
    return jsonResponse(await route(path))
  })
}

async function openWorkbench(routes: Routes) {
  const fetchMock = makeFetch(routes)
  vi.stubGlobal('fetch', fetchMock)
  render(<Workspace />)
  await flushInitialLoad()
  fireEvent.click(screen.getByRole('button', { name: '工作台' }))
  await waitFor(() => expect(screen.getByTestId('workbench-home')).toBeTruthy())
  return fetchMock
}

// Deterministic request gates for the switch tests: every read for a
// key (project or project+family) is held until releaseAll, however many
// parallel consumers (desk + workbench home) issue it.
function gateKeeper() {
  const waiting: Record<string, Array<(value: unknown) => void>> = {}
  return {
    hold: (key: string) =>
      new Promise<unknown>((resolve) => {
        ;(waiting[key] ??= []).push(resolve)
      }),
    releaseAll: (key: string, value: unknown) => {
      for (const resolve of waiting[key] ?? []) resolve(value)
      waiting[key] = []
    },
    pending: (key: string) => waiting[key]?.length ?? 0,
  }
}

const twoProjectRoutes = (extra: Routes = {}): Routes => ({
  '/api/projects': () => ({ projects: ['demo', 'beta'], model_enabled: true }),
  '/api/status': () => statusPayload([{ issue: '42', stage: 'verify', drifts: 0 }]),
  '/api/items': (path: string) => {
    const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
    const items = project === 'beta' ? [] : [item('demo', '42'), item('demo', '43', { status: 'approval' })]
    return { items }
  },
  '/api/conversations': () => ({
    conversations: [
      makeConv({ id: 'c-demo', project: 'demo', messages: [{ id: 'm1', role: 'user', text: '帮我做一个登录页。', at: '' }] }),
      makeConv({ id: 'c-beta', project: 'beta' }),
    ],
  }),
  ...extra,
})

describe('workbench single-project scope (#1136)', () => {
  it('shows no 项目范围 bar, no 全部项目 or other-project buttons, and only fetches the current project', async () => {
    const fetchMock = await openWorkbench(twoProjectRoutes())
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    // The scope bar is gone entirely.
    expect(screen.queryByRole('group', { name: '项目范围' })).toBeNull()
    expect(screen.queryByTestId('workbench-scope-all')).toBeNull()
    expect(screen.queryByTestId('workbench-scope-beta')).toBeNull()
    expect(screen.queryByText('全部项目')).toBeNull()
    expect(screen.getByText('当前项目：demo')).toBeTruthy()
    // Only demo items were fetched through /api/items.
    const itemPaths = fetchMock.mock.calls
      .map(([p]) => String(p))
      .filter((p) => p.startsWith('/api/items?'))
    expect(itemPaths.length).toBeGreaterThan(0)
    for (const p of itemPaths) expect(p).toContain('project=demo')
    expect(itemPaths.some((p) => p.includes('project=beta'))).toBe(false)
    // No beta rows, no 切换到该项目 entries anywhere on the home.
    expect(screen.queryByText('beta 工单 9')).toBeNull()
    expect(screen.queryByText('切换到该项目')).toBeNull()
  })

  it('keeps every area — todo strip, issue list, graph, queue, Intake — demo-only', async () => {
    // Mixed data: beta holds its own pending approval item and its own
    // conversation, so every negative assertion below has a real
    // cross-project counterpart that could have leaked.
    await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        const items = project === 'beta'
          ? [item('beta', '9', { status: 'approval' })]
          : [item('demo', '42'), item('demo', '43', { status: 'approval' })]
        return { items }
      },
    }))
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    // The pending strip shows the demo pending item — and never beta's.
    expect(screen.getByTestId('workbench-todo-demo-43')).toBeTruthy()
    expect(screen.queryByTestId('workbench-todo-beta-9')).toBeNull()
    // Dependency graph carries the demo nodes (positive) and no beta node.
    fireEvent.click(screen.getByTestId('workbench-view-graph'))
    await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
    expect(screen.getByTestId('node-facts-demo#42')).toBeTruthy()
    expect(screen.getByTestId('node-facts-demo#43')).toBeTruthy()
    expect(screen.queryByTestId('node-facts-beta#9')).toBeNull()
    // Merge queue shows only the demo card.
    fireEvent.click(screen.getByTestId('workbench-view-queue'))
    await waitFor(() => expect(screen.getByTestId('workbench-queue')).toBeTruthy())
    expect(screen.getByTestId('workbench-queue').textContent).toContain('demo')
    expect(screen.getByTestId('workbench-queue').textContent).not.toContain('beta')
    // Intake sessions list only demo conversations.
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy())
    expect(screen.queryByTestId('workbench-session-c-beta')).toBeNull()
  })

  it('drops cross-project dependency references in the workbench graph and detail while keeping same-project waits', async () => {
    await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        const items = project === 'beta'
          ? [item('beta', '9', { status: 'approval', blocked_by: ['demo#42'], waiting_for: ['demo#42'] })]
          : [
              item('demo', '43'),
              item('demo', '42', {
                blocked_by: ['beta#9', 'demo#43'],
                waiting_for: ['beta#9', 'demo#43'],
              }),
            ]
        return { items }
      },
    }))
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    // The workbench list preview detail consumes the same scoped boundary:
    // same-project dependencies stay, the other project's reference is gone.
    fireEvent.click(screen.getByTestId('preview-issue-demo-42'))
    const previewDetail = screen.getByTestId('workbench-detail-deps')
    expect(previewDetail.textContent).toContain('demo#43')
    expect(previewDetail.textContent).not.toContain('beta#9')
    // Graph: the same-project waiting edge survives; the cross-project ref
    // produces no external entry, project tag or wait count.
    fireEvent.click(screen.getByTestId('workbench-view-graph'))
    await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
    const edge = document.querySelector('[data-edge-from="demo#43"][data-edge-to="demo#42"]')
    expect(edge).toBeTruthy()
    expect(edge?.getAttribute('data-edge-waiting')).toBe('true')
    expect(screen.getByTestId('graph-node-demo#42').textContent).toContain('等待 1 项')
    fireEvent.click(screen.getByTestId('graph-node-demo#42'))
    const panel = screen.getByTestId('graph-detail')
    expect(panel.textContent).not.toContain('beta')
    expect(panel.textContent).not.toContain('外部引用')
    expect(screen.queryByTestId('detail-external-beta#9')).toBeNull()
    expect(screen.getByTestId('detail-upstream').textContent).toContain('上游（1）')
    expect(screen.getByTestId('detail-upstream').textContent).toContain('demo#43')
    expect(screen.getByTestId('detail-upstream').textContent).toContain('实际等待')
    expect(screen.getByTestId('detail-waiting').textContent).toContain('demo#43')
    expect(screen.getByTestId('detail-waiting').textContent).not.toContain('beta#9')
    fireEvent.click(screen.getByTestId('graph-node-demo#43'))
    expect(screen.getByTestId('detail-downstream').textContent).toContain('下游（1）')
    expect(screen.getByTestId('detail-downstream').textContent).toContain('demo#42')
  })

  it('an empty current project renders empty rows and an empty queue, never other projects', async () => {
    await openWorkbench(twoProjectRoutes())
    // Switch the sidebar project to beta (which has no open items).
    const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
    fireEvent.change(picker, { target: { value: 'beta' } })
    await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
    expect(screen.getByText('当前项目暂无开放工单')).toBeTruthy()
    expect(screen.queryByText('demo 工单 42')).toBeNull()
    expect(screen.queryByTestId('workbench-todo-demo-43')).toBeNull()
    // Merge queue: demo's card must not leak into beta's workbench.
    fireEvent.click(screen.getByTestId('workbench-view-queue'))
    await waitFor(() => expect(screen.getByTestId('workbench-queue')).toBeTruthy())
    expect(screen.getByTestId('workbench-queue').textContent).not.toContain('demo')
    // Intake: beta's conversation shows, demo's does not.
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByTestId('workbench-session-c-beta')).toBeTruthy())
    expect(screen.queryByTestId('workbench-session-c-demo')).toBeNull()
    // Items requests still target beta only.
  })

  it('switching the sidebar project refetches items for the new project without stale demo rows', async () => {
    const fetchMock = await openWorkbench(twoProjectRoutes())
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
    fireEvent.change(picker, { target: { value: 'beta' } })
    await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
    // The latest /api/items read targets beta only and the demo rows are gone.
    const itemPaths = fetchMock.mock.calls
      .map(([p]) => String(p))
      .filter((p) => p.startsWith('/api/items?'))
    expect(itemPaths.some((p) => p.includes('project=beta'))).toBe(true)
    expect(screen.queryByText('demo 工单 42')).toBeNull()
  })

  it('the pure model projections filter strictly on the project; empty scope yields nothing', () => {
    expect(sessionRows([{ ...makeConv({ project: 'beta' }) }], 'demo')).toEqual([])
    expect(sessionRows([{ ...makeConv({ project: 'beta' }) }], '')).toEqual([])
    expect(scopedQueueProjects(null, 'demo').length).toBe(0)
    const status = { projects: [{ name: 'demo', base: 'dev', queue: [] }], teams: [] } as never
    expect(scopedQueueProjects(status, 'demo').length).toBe(1)
    expect(scopedQueueProjects(status, '').length).toBe(0)
    // pendingStrip is a bounded projection; project scoping happens upstream
    // (useWorkbenchData reads only the selected project's items).
    const strip = pendingStrip([item('demo', '1', { status: 'approval' }), item('beta', '2', { status: 'approval' })])
    expect(strip.entries.length).toBeLessThanOrEqual(4)
    expect(strip.total).toBe(2)
    expect(teamActivityLines(null, 'demo', '42')).toEqual([])
  })
})

describe('workbench 待我处理 strip (#1084)', () => {
  it('shows pending approval rows and opens the issue through the existing focus contract', async () => {
    const discussion = {
      id: 'issue:demo#43',
      kind: 'development',
      project: 'demo',
      issue_id: '43',
      messages: [],
      drafts: [],
      confirms: {},
      updated_at: '2025-01-01T00:00:00Z',
      item: item('demo', '43', { status: 'approval' }),
    }
    const fetchMock = await openWorkbench(twoProjectRoutes({
      '/api/issues/discussion': () => discussion,
      '/api/items/runtime': () => ({ items: [] }),
    }))
    await waitFor(() => expect(screen.getByTestId('workbench-todo-demo-43')).toBeTruthy())
    fireEvent.click(screen.getByTestId('workbench-todo-demo-43'))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([p]) => String(p).startsWith('/api/issues/discussion'))).toBe(true),
    )
  })
})

describe('workbench issue views (#1084)', () => {
  it('switches list → dependency graph → merge queue, with a live detail panel on the list', async () => {
    // Seed demo 42's run clock 2s below the next minute so the shared clock's
    // tick is visible in the graph's 时长 label within a few seconds.
    const clockItem = item('demo', '42', { run_seconds: 118, run_started_at: new Date().toISOString() })
    await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        return { items: project === 'beta' ? [] : [clockItem, item('demo', '43', { status: 'approval' })] }
      },
    }))
    await waitFor(() => expect(screen.getByTestId('workbench-live-detail')).toBeTruthy())
    // Select the demo row through its named 预览 button: the panel shows the
    // shared clock and live team activity, and the workbench stays mounted.
    fireEvent.click(screen.getByTestId('preview-issue-demo-42'))
    expect(screen.getByTestId('workbench-home')).toBeTruthy()
    await waitFor(() => expect(screen.getByTestId('workbench-detail-clock').textContent).not.toBe(''))
    expect(screen.getByTestId('workbench-detail-activity').textContent).toContain('核对验收项')
    expect(screen.getByTestId('workbench-detail-open')).toBeTruthy()
    expect(screen.getByTestId('preview-issue-demo-42').getAttribute('aria-pressed')).toBe('true')
    // Keyboard users reach the same control: focus + Enter selects the row.
    const user = userEvent.setup()
    screen.getByTestId('preview-issue-demo-43').focus()
    await user.keyboard('{Enter}')
    await waitFor(() =>
      expect(screen.getByTestId('preview-issue-demo-43').getAttribute('aria-pressed')).toBe('true'),
    )
    expect(screen.getByTestId('preview-issue-demo-42').getAttribute('aria-pressed')).toBe('false')
    expect(screen.getByTestId('workbench-live-detail').textContent).toContain('#43')
    // Dependency graph over the scoped open items, sharing the same clock.
    fireEvent.click(screen.getByTestId('workbench-view-graph'))
    await waitFor(() => expect(screen.getByTestId('dependency-graph')).toBeTruthy())
    const facts = screen.getByTestId('node-facts-demo#42')
    const before = facts.textContent
    await waitFor(() => expect(screen.getByTestId('node-facts-demo#42').textContent).not.toBe(before), { timeout: 4000 })
    // Merge queue from the runtime snapshot.
    fireEvent.click(screen.getByTestId('workbench-view-queue'))
    await waitFor(() => expect(screen.getByTestId('workbench-queue')).toBeTruthy())
    expect(screen.getByTestId('workbench-queue').textContent).toContain('demo')
    expect(screen.getByTestId('queue-open-issue-42')).toBeTruthy()
  })

  it('a row click outside the preview control still opens the full issue and leaves the workbench', async () => {
    await openWorkbench(twoProjectRoutes())
    await waitFor(() => expect(screen.getByTestId('preview-issue-demo-42')).toBeTruthy())
    // The title button keeps its open contract.
    const opens = screen.getAllByTestId('open-issue')
    fireEvent.click(opens.find((b) => b.textContent === 'demo 工单 42') as HTMLElement)
    await waitFor(() => expect(screen.queryByTestId('workbench-home')).toBeNull())
  })
})

describe('workbench Intake multi-session navigation (#1084)', () => {
  it('lists the current project\'s sessions, opens a session, and 新建 lands on the desk', async () => {
    const conv = makeConv({
      id: 'c-demo',
      project: 'demo',
      messages: [{ id: 'm1', role: 'user', text: '帮我做一个登录页。', at: '' }],
    })
    const fetchMock = await openWorkbench(twoProjectRoutes({
      '/api/conversations/c-demo': () => conv,
    }))
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy())
    expect(screen.queryByTestId('workbench-session-c-beta')).toBeNull()
    fireEvent.click(screen.getByTestId('workbench-session-c-demo'))
    await waitFor(() =>
      expect(fetchMock.mock.calls.some(([p]) => String(p).startsWith('/api/conversations/c-demo'))).toBe(true),
    )
    // 新建需求讨论 returns to the desk's new-requirement composer. The
    // home remounts after the desk navigation, so re-enter the Intake tab.
    fireEvent.click(screen.getByRole('button', { name: '工作台' }))
    await waitFor(() => expect(screen.getByTestId('workbench-home')).toBeTruthy())
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    fireEvent.click(screen.getByTestId('workbench-new-session'))
    await waitFor(() => expect(screen.getByRole('button', { name: '新建需求' })).toBeTruthy())
  })
})

describe('workbench refresh failure contract (#1084 / #1136)', () => {
  it('a failed items refresh keeps the last valid rows behind a bounded error, then recovers', async () => {
    let failItems = false
    await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        if (failItems) throw new Error('后端不可用')
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        return { items: project === 'beta' ? [] : [item('demo', '42')] }
      },
    }))
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    failItems = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    const error = await screen.findByTestId('workbench-items-error')
    expect(error.textContent).toContain('上次结果')
    expect(error.textContent).toContain('网络异常')
    // The last valid rows stay on screen, never flashed back to zero.
    expect(screen.getByText('demo 工单 42')).toBeTruthy()
    failItems = false
    fireEvent.click(screen.getByText('重试'))
    await waitFor(() => expect(screen.queryByTestId('workbench-items-error')).toBeNull())
    expect(screen.getByText('demo 工单 42')).toBeTruthy()
  })

  it('a failed status refresh keeps the merge queue cards behind a bounded error, then recovers', async () => {
    let failStatus = false
    await openWorkbench(twoProjectRoutes({
      '/api/status': () => {
        if (failStatus) throw new Error('运行态不可用')
        return statusPayload([{ issue: '42', stage: 'verify', drifts: 0 }])
      },
    }))
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    fireEvent.click(screen.getByTestId('workbench-view-queue'))
    await waitFor(() => expect(screen.getByTestId('workbench-queue')).toBeTruthy())
    failStatus = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    const error = await screen.findByTestId('workbench-status-error')
    expect(error.textContent).toContain('上次快照')
    // The last valid queue cards stay on screen behind the error.
    expect(screen.getByTestId('workbench-queue').textContent).toContain('demo')
    failStatus = false
    fireEvent.click(screen.getByText('重试'))
    await waitFor(() => expect(screen.queryByTestId('workbench-status-error')).toBeNull())
  })

  it('an empty successful conversations read shows the empty state, not the loading text', async () => {
    await openWorkbench(twoProjectRoutes({ '/api/conversations': () => ({ conversations: [] }) }))
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByText('当前项目暂无需求讨论会话，可新建一个。')).toBeTruthy())
    expect(screen.queryByText('正在读取会话列表…')).toBeNull()
  })

  it('an initial conversations failure shows the retryable error without a loading label, then recovers', async () => {
    let failConvs = true
    await openWorkbench(twoProjectRoutes({
      '/api/conversations': () => {
        if (failConvs) throw new Error('会话服务不可用')
        return {
          conversations: [
            makeConv({ id: 'c-demo', project: 'demo', messages: [{ id: 'm1', role: 'user', text: '帮我做一个登录页。', at: '' }] }),
            makeConv({ id: 'c-beta', project: 'beta' }),
          ],
        }
      },
    }))
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    const error = await screen.findByTestId('workbench-convs-error')
    expect(error.textContent).toContain('网络异常')
    expect(screen.queryByText('正在读取会话列表…')).toBeNull()
    failConvs = false
    fireEvent.click(screen.getByText('重试'))
    await waitFor(() => expect(screen.queryByTestId('workbench-convs-error')).toBeNull())
    expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy()
    expect(screen.queryByTestId('workbench-session-c-beta')).toBeNull()
  })

  it('a failed conversations refresh keeps the last valid sessions behind a bounded error, then recovers', async () => {
    let failConvs = false
    await openWorkbench(twoProjectRoutes({
      '/api/conversations': () => {
        if (failConvs) throw new Error('会话服务不可用')
        return {
          conversations: [makeConv({ id: 'c-demo', project: 'demo' })],
        }
      },
    }))
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy())
    failConvs = true
    // The shared 刷新 button lives in the issues view; it refreshes all
    // three families including conversations.
    fireEvent.click(screen.getByTestId('workbench-area-issues'))
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    const error = await screen.findByTestId('workbench-convs-error')
    expect(error.textContent).toContain('上次结果')
    expect(error.textContent).toContain('网络异常')
    // The last valid sessions stay on screen, never flashed back to zero.
    expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy()
    expect(screen.queryByText('正在读取会话列表…')).toBeNull()
    failConvs = false
    fireEvent.click(screen.getByText('重试'))
    await waitFor(() => expect(screen.queryByTestId('workbench-convs-error')).toBeNull())
    expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy()
  })

  it('a late-arriving demo response after switching to beta is discarded by the generation ticket', async () => {
    // Both projects' items responses are held at the fetch boundary. The
    // exact order is enforced below: demo's request is received first, the
    // switch happens while BOTH reads are pending, and only then does
    // demo's real Response get delivered and consumed by the hook.
    const gates = gateKeeper()
    const fetchMock = await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        return gates.hold(project === 'beta' ? 'beta' : 'demo')
      },
    }))
    const itemsCall = (project: string) =>
      fetchMock.mock.calls.findIndex(
        ([p]) => String(p).startsWith('/api/items?') && String(p).includes(`project=${project}`),
      )
    // The old demo request was received and is still pending: no rows yet.
    const demoCall = itemsCall('demo')
    expect(demoCall).toBeGreaterThanOrEqual(0)
    expect(gates.pending('demo')).toBeGreaterThan(0)
    const pendingItems = (project: string, sinceCall: number) =>
      Promise.all(
        fetchMock.mock.calls
          .map(([p], i) => ({ p: String(p), i }))
          .filter(({ p, i }) => i >= sinceCall && p.startsWith('/api/items?') && p.includes(`project=${project}`))
          .map(({ i }) => fetchMock.mock.results[i].value as Promise<Response>),
      )
    const demoPending = pendingItems('demo', 0)
    // Switch to beta while demo's read is still in flight; beta's own read
    // is received and held pending as well.
    const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
    fireEvent.change(picker, { target: { value: 'beta' } })
    await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
    expect(itemsCall('beta')).toBeGreaterThan(demoCall)
    const betaPending = pendingItems('beta', demoCall)
    // Now the old demo response finally arrives — before beta's — and the
    // hook truly consumes it through the full fetch chain.
    gates.releaseAll('demo', { items: [item('demo', '42')] })
    await demoPending
    await act(async () => {})
    // Negative: the late demo rows never land in beta's workbench, and the
    // stale delivery raised neither rows nor an error.
    expect(screen.queryByText('demo 工单 42')).toBeNull()
    expect(screen.queryByTestId('workbench-items-error')).toBeNull()
    // Positive: once beta's own pending read resolves, its empty state is
    // what renders — the generation ticket accepted only the new project.
    gates.releaseAll('beta', { items: [] })
    await betaPending
    await act(async () => {})
    expect(screen.getByText('当前项目暂无开放工单')).toBeTruthy()
    expect(screen.queryByText('demo 工单 42')).toBeNull()
  })

  it('a project switch clears all three error families while the new project\'s reads are pending', async () => {
    let failDemo = true
    // Beta's three reads are held pending at the fetch boundary, so every
    // "cleared" assertion below is made while the new project genuinely has
    // no response yet — not after fast fixtures already resolved. The gate
    // releases every parallel read of a family (desk + workbench home).
    const gates = gateKeeper()
    const fetchMock = await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        if (project === 'beta') return gates.hold('beta-items')
        if (failDemo) throw new Error('后端不可用')
        return { items: [item('demo', '42')] }
      },
      '/api/conversations': () => {
        if (failDemo) throw new Error('会话服务不可用')
        return gates.hold('beta-convs')
      },
      '/api/status': () => {
        if (failDemo) throw new Error('运行态不可用')
        return gates.hold('beta-status')
      },
    }))
    // All three families fail for demo; make each error visible.
    await screen.findByTestId('workbench-items-error')
    fireEvent.click(screen.getByTestId('workbench-view-queue'))
    await waitFor(() => expect(screen.getByTestId('workbench-status-error')).toBeTruthy())
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    await waitFor(() => expect(screen.getByTestId('workbench-convs-error')).toBeTruthy())
    // Switch to beta while beta's three reads are still held pending: the
    // old project's errors must already be gone everywhere.
    fireEvent.click(screen.getByRole('button', { name: '工作台' }))
    const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
    failDemo = false
    const callsBeforeSwitch = fetchMock.mock.calls.length
    fireEvent.change(picker, { target: { value: 'beta' } })
    await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
    // Fact of pending: each family has beta requests received after the
    // switch, none of which has resolved yet.
    const betaPendingPromises = (match: (p: string) => boolean) =>
      fetchMock.mock.calls
        .map(([p], i) => ({ p: String(p), i }))
        .filter(({ p, i }) => i >= callsBeforeSwitch && match(p))
        .map(({ i }) => fetchMock.mock.results[i].value as Promise<Response>)
    const itemsPending = betaPendingPromises((p) => p.startsWith('/api/items?project=beta'))
    const convsPending = betaPendingPromises((p) => p === '/api/conversations')
    const statusPending = betaPendingPromises((p) => p.startsWith('/api/status'))
    expect(itemsPending.length).toBeGreaterThan(0)
    expect(convsPending.length).toBeGreaterThan(0)
    expect(statusPending.length).toBeGreaterThan(0)
    const settle = Promise.allSettled([...itemsPending, ...convsPending, ...statusPending])
    let settled = false
    void settle.then(() => { settled = true })
    await act(async () => {})
    expect(settled).toBe(false)
    expect(screen.queryByTestId('workbench-items-error')).toBeNull()
    expect(screen.queryByTestId('workbench-status-error')).toBeNull()
    // Conversations too: open the intake area of the fresh mount — no old
    // error, no old session, just the pending read's loading state.
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    expect(screen.queryByTestId('workbench-convs-error')).toBeNull()
    expect(screen.queryByTestId('workbench-session-c-demo')).toBeNull()
    expect(screen.queryByTestId('workbench-session-c-beta')).toBeNull()
    // Items are likewise in a clean pending state: no demo rows, no error.
    expect(screen.queryByTestId('workbench-items-error')).toBeNull()
    expect(screen.queryByText('demo 工单 42')).toBeNull()
    // Now the pending beta reads resolve and the fresh project's own state
    // renders: empty items, its session, no carried-over errors.
    fireEvent.click(screen.getByTestId('workbench-area-issues'))
    gates.releaseAll('beta-items', { items: [] })
    gates.releaseAll('beta-convs', { conversations: [makeConv({ id: 'c-beta', project: 'beta' })] })
    gates.releaseAll('beta-status', statusPayload())
    await settle
    await act(async () => {})
    expect(screen.getByText('当前项目暂无开放工单')).toBeTruthy()
    expect(screen.queryByTestId('workbench-convs-error')).toBeNull()
    expect(screen.queryByTestId('workbench-items-error')).toBeNull()
    fireEvent.click(screen.getByTestId('workbench-area-intake'))
    expect(screen.getByTestId('workbench-session-c-beta')).toBeTruthy()
    expect(screen.queryByTestId('workbench-convs-error')).toBeNull()
  })

  it('a project switch does not carry the previous project\'s error state into the new one', async () => {
    let failDemoItems = false
    await openWorkbench(twoProjectRoutes({
      '/api/items': (path: string) => {
        const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
        if (project === 'demo' && failDemoItems) throw new Error('后端不可用')
        return { items: project === 'beta' ? [] : [item('demo', '42')] }
      },
    }))
    await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
    failDemoItems = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await screen.findByTestId('workbench-items-error')
    // Switching away must not show demo's error on beta's workbench.
    const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
    fireEvent.change(picker, { target: { value: 'beta' } })
    await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
    expect(screen.queryByTestId('workbench-items-error')).toBeNull()
    expect(screen.getByText('当前项目暂无开放工单')).toBeTruthy()
  })
})
