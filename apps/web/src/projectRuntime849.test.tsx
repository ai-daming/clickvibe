import { afterEach, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { StatusResponse } from './api/types'
import App from './App'
import { jsonResponse, makeItem } from './test/helpers'

const projects = ['alpha', 'beta', 'legacy']
const status: StatusResponse = {
  projects: projects.map((name) => ({
    name,
    kind: 'github',
    base: name === 'legacy' ? '' : `${name}-branch`,
    manual: false,
    require_spec: false,
    ...(name === 'legacy'
      ? { queue: [], queue_error: true }
      : { repo: `org/${name}`, queue: [{ issue: '42', stage: 'wait', drifts: 0 }] }),
  })),
  runners: [{
    id: 'shared', name: '共享机器', capacity: 12, active: 2, version: 'v1', online: true,
    started_at: '2026-12-20T00:00:00Z', last_seen: '2026-12-20T00:05:00Z',
  }],
  teams: [
    { project: 'alpha', issue: '42', title: 'A 的任务', stage: '实施中', started: true, waiting: false },
    { project: 'beta', issue: '42', title: 'B 的任务', stage: '等待答复', started: true, waiting: true },
    { project: '', issue: '42', title: '归属未知', started: false, waiting: false },
  ].map((team) => ({ ...team, ttl_seconds: 30, runner_id: 'shared' })),
  channels: { intake: { state: 'disabled' }, feishu: { state: 'connected' } },
}

const itemFor = (project: string) => makeItem({
  project,
  issue: { id: '42', title: `${project} 的工作台工单`, body: '' },
})

function stubFetch(runtimeStatus: unknown = status) {
  const sends: unknown[] = []
  const discussions: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse({ projects, version: 'v1' })
    if (path === '/api/status') return jsonResponse(runtimeStatus)
    if (path === '/api/conversations') return jsonResponse({ conversations: [] })
    const [endpoint, params] = path.split('?')
    const project = new URLSearchParams(params).get('project') ?? ''
    if (endpoint === '/api/items') return jsonResponse({ items: project ? [itemFor(project)] : [] })
    if (endpoint === '/api/issues/discussion') {
      discussions.push(path)
      // A real bound session per project: the server-returned conversation
      // id is the verified association (#952), so the direct entry keeps
      // the conversation view with its real source instead of the
      // source-less ticket detail.
      return jsonResponse({ id: `c-bound-${project}`, continued_discussion: true, messages: [], item: itemFor(project) })
    }
    if (endpoint === '/api/conversations/talk') {
      sends.push(JSON.parse(String(init?.body)))
      return jsonResponse({})
    }
    throw new Error('unexpected fetch: ' + path)
  }))
  return { sends, discussions }
}

async function openProjectRuntime(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByRole('tab', { name: 'Runner 与 Team' }))
  await user.click(screen.getByRole('tab', { name: '项目运行状态' }))
  await screen.findByRole('article', { name: 'alpha' })
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

it('groups only attributable active Teams and preserves known project facts when a queue read fails', async () => {
  stubFetch()
  const user = userEvent.setup()
  render(<App />)
  await openProjectRuntime(user)

  const alpha = within(screen.getByRole('article', { name: 'alpha' }))
  expect(alpha.getByText('org/alpha')).toBeInTheDocument()
  expect(alpha.getByText('alpha-branch')).toBeInTheDocument()
  expect(alpha.getByText('已知 1 个活跃 Team')).toBeInTheDocument()
  expect(alpha.getByRole('button', { name: 'alpha · #42 · A 的任务' })).toBeInTheDocument()
  expect(alpha.getByText('实施中')).toBeInTheDocument()
  expect(alpha.getByText('未上报成员快照')).toBeInTheDocument()
  expect(alpha.queryByText(/B 的任务|归属未知|12/)).not.toBeInTheDocument()

  const beta = within(screen.getByRole('article', { name: 'beta' }))
  expect(beta.getByText('已知 1 个活跃 Team')).toBeInTheDocument()
  expect(beta.getByRole('button', { name: 'beta · #42 · B 的任务' })).toBeInTheDocument()
  expect(beta.getByText('等待答复')).toBeInTheDocument()

  const legacy = within(screen.getByRole('article', { name: 'legacy' }))
  expect(legacy.getByText('仓库标识未返回')).toBeInTheDocument()
  expect(legacy.getByText('未知')).toBeInTheDocument()
  expect(legacy.getByText('合并队列暂不可用')).toBeInTheDocument()
  expect(legacy.getByText('活跃 Team 信息不完整。')).toBeInTheDocument()
  expect(legacy.queryByText('暂无已关联的活跃 Team。')).not.toBeInTheDocument()
  expect(legacy.queryByText('暂无排队工单')).not.toBeInTheDocument()
})

it('routes the same number from workload and queue by project and restores the project runtime filter', async () => {
  const { sends, discussions } = stubFetch()
  const user = userEvent.setup()
  render(<App />)
  expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
  await openProjectRuntime(user)
  await user.selectOptions(screen.getByLabelText('系统项目筛选'), 'beta')
  expect(screen.queryByRole('article', { name: 'alpha' })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'beta · #42 · B 的任务' }))
  expect(await screen.findByLabelText('需求讨论输入框')).toBeInTheDocument()
  expect(screen.getByTestId('workspace-project-name')).toHaveTextContent('beta')
  expect(within(screen.getByTestId('workspace')).getByText('#42 beta 的工作台工单')).toBeInTheDocument()
  // #1135: the address bar carries the exact position — the ops team jump
  // opens the issue address; the #953 direct entry displays the bound
  // conversation over it without rewriting the address.
  expect(window.location.pathname + window.location.search).toBe('/projects/beta/issues/42')

  await user.click(screen.getByRole('button', { name: '返回系统与管理' }))
  expect(screen.getByRole('tab', { name: '项目运行状态', selected: true })).toBeInTheDocument()
  // The explicit return lands on the actual source subview and filter, in
  // the URL as well as on screen.
  expect(window.location.pathname + window.location.search).toBe('/system/project-runtime?project=beta')
  const restoredFilter = await screen.findByLabelText('系统项目筛选')
  expect(restoredFilter).toHaveValue('beta')
  await user.selectOptions(restoredFilter, 'alpha')
  const historyDepth = window.history.length
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  // Top-bar workbench return goes to the last visited project address: the
  // same bound beta conversation, not a reconstructed home page.
  expect(screen.getByTestId('workspace-project-name')).toHaveTextContent('beta')
  expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
  expect(window.location.pathname + window.location.search).toBe('/projects/beta/issues/42')
  expect(window.history.length).toBe(historyDepth + 1)
  // Returning while the address is already current pushes nothing: the
  // duplicate navigation is dropped entirely.
  await user.click(screen.getByRole('tab', { name: '工作台' }))
  expect(window.location.pathname + window.location.search).toBe('/projects/beta/issues/42')
  expect(window.history.length).toBe(historyDepth + 1)
  await user.type(screen.getByLabelText('需求讨论输入框'), '发给 beta 的工单')
  await user.click(screen.getByRole('button', { name: '发送' }))
  // #953: the conversation is the only address for ordinary input — the
  // explicit target is the bound session of the entry's project.
  await waitFor(() => expect(sends).toEqual([expect.objectContaining({
    project: 'beta', conversation_id: 'c-bound-beta', text: '发给 beta 的工单',
  })]))

  await user.click(screen.getByRole('tab', { name: 'Runner 与 Team' }))
  expect(await screen.findByLabelText('系统项目筛选')).toHaveValue('alpha')
  await user.click(await screen.findByRole('button', { name: '打开工单 alpha #42' }))
  expect(await screen.findByLabelText('需求讨论输入框')).toBeInTheDocument()
  expect(screen.getByTestId('workspace-project-name')).toHaveTextContent('alpha')
  expect(within(screen.getByTestId('workspace')).getByText('#42 alpha 的工作台工单')).toBeInTheDocument()
  expect(discussions).toContain('/api/issues/discussion?project=alpha&issue=42')
  expect(discussions).toContain('/api/issues/discussion?project=beta&issue=42')
})

it('keeps the workbench merge queue scoped to its project', async () => {
  stubFetch()
  const user = userEvent.setup()
  render(<App />)
  expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
  await user.click(screen.getByRole('button', { name: '合并队列' }))
  const row = await screen.findByTestId('runtime-queue-row')
  expect(row).toHaveTextContent('#42')
  expect(within(row).getByRole('button', { name: '打开工单 alpha #42' })).toBeVisible()
  expect(within(row).queryByRole('button', { name: '打开工单 beta #42' })).not.toBeInTheDocument()
  expect(screen.queryByLabelText('系统项目筛选')).not.toBeInTheDocument()
})

it.each(['Runner 与 Team', '工作台'])('keeps readable queue rows at their original positions in %s', async (area) => {
  stubFetch({ ...status, projects: [{ ...status.projects[0], queue: [null, ...status.projects[0].queue] }] })
  const user = userEvent.setup()
  render(<App />)
  if (area === 'Runner 与 Team') {
    await openProjectRuntime(user)
  } else {
    await screen.findByLabelText('选择项目')
    await user.click(screen.getByRole('button', { name: '合并队列' }))
  }

  expect(await screen.findByText('合并队列部分不可用')).toBeVisible()
  const row = screen.getByTestId('runtime-queue-row')
  expect(row).toHaveTextContent('第 2 位')
  expect(row).toHaveTextContent('#42')
  expect(screen.queryByText('1 张工单')).not.toBeInTheDocument()
})

it.each(['Runner 与 Team', '工作台'])('distinguishes an unreadable queue from a verified empty queue in %s', async (area) => {
  const openQueue = async (queue: unknown[]) => {
    // Each openQueue is an independent cold open: reset the shared jsdom
    // address before rendering (the mid-test cleanup above does not run
    // the file-level afterEach that normally resets it).
    window.history.replaceState(null, '', '/')
    stubFetch({ ...status, teams: [], projects: [{ ...status.projects[0], queue }] })
    const user = userEvent.setup()
    render(<App />)
    if (area === 'Runner 与 Team') {
      await openProjectRuntime(user)
    } else {
      await screen.findByLabelText('选择项目')
      await user.click(screen.getByRole('button', { name: '合并队列' }))
    }
  }
  const emptyLabel = area === 'Runner 与 Team' ? '暂无排队工单' : '暂无待合并工单'

  await openQueue([null])
  expect(await screen.findByText('合并队列部分不可用')).toBeVisible()
  expect(screen.queryByText(emptyLabel)).not.toBeInTheDocument()
  cleanup()
  localStorage.clear()

  await openQueue([])
  expect(await screen.findByText(emptyLabel)).toBeVisible()
  if (area === 'Runner 与 Team') expect(screen.getByText('暂无已关联的活跃 Team。')).toBeVisible()
})

it('retains readable projects and distinguishes an unknown filter result from a verified empty one', async () => {
  const snapshot = { ...status, projects: [status.projects[0], null] }
  stubFetch(snapshot)
  const user = userEvent.setup()
  render(<App />)
  await openProjectRuntime(user)

  await user.selectOptions(screen.getByLabelText('系统项目筛选'), 'beta')
  expect(screen.getByText('项目列表不完整，无法确认当前范围的项目状态。')).toBeVisible()
  expect(screen.queryByText('暂无项目。')).not.toBeInTheDocument()

  snapshot.projects = [status.projects[0]]
  await user.click(screen.getByRole('button', { name: '手动刷新运行态' }))
  expect(await screen.findByText('暂无项目。')).toBeVisible()
})
