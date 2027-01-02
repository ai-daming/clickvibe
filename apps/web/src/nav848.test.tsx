import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { openFixtureButton, jsonResponse, makeConv, makeItem } from './test/helpers'

// Issue #848 outer navigation: project observation keeps logs/usage in the
// current project (locked project, source issue/member locates stay in the
// project space), the system center keeps its own cross-project filter and
// returns to it after opening an issue, and switching project clears any
// locate that belonged to the previous project.

const emptyUsage = { generated: '2025-01-01T00:00:00Z', time_zone: 'UTC', rows: [], details: [], gaps: [] }

const paths = (calls: string[]) => calls.map((c) => c)
const logCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs?'))
const exportCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/logs/export?'))
const usageCalls = (calls: string[]) => calls.filter((p) => p.startsWith('/api/usage?'))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  resetPendingWritesForTest()
})

describe('V4 project observation and system center navigation', () => {
  it('queries and exports project logs with the current project and keeps usage locked to it', async () => {
    const calls: string[] = []
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
        calls.push(path)
        if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], version: 'v1' })
        if (path === '/api/status') return jsonResponse({ projects: [{ name: 'alpha', base: 'alpha-branch' }] })
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
        if (path.startsWith('/api/logs?')) return jsonResponse({ events: [], complete: true })
        if (path.startsWith('/api/logs/export?')) return new Response('', { status: 200 })
        if (path.startsWith('/api/usage?')) return jsonResponse(emptyUsage)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
    await user.click(screen.getByRole('button', { name: '执行日志' }))
    const projectFilter = screen.getByLabelText('日志项目筛选')
    expect(projectFilter).toHaveValue('alpha')
    expect(projectFilter).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    await waitFor(() => expect(logCalls(paths(calls))).toEqual(['/api/logs?project=alpha&page=1']))
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    await waitFor(() =>
      expect(exportCalls(paths(calls))).toEqual(['/api/logs/export?project=alpha&page=1']),
    )

    await user.click(screen.getByRole('button', { name: '模型用量' }))
    await waitFor(() => expect(usageCalls(paths(calls))).toEqual(['/api/usage?project=alpha']))
    expect(screen.getByLabelText('用量项目筛选')).toHaveValue('alpha')
    expect(screen.getByLabelText('用量项目筛选')).toBeDisabled()
    expect(screen.queryByLabelText('运维与观察')).not.toBeInTheDocument()
  })

  it('keeps a logs-to-usage locate in project observation and clears it on project switch', async () => {
    const calls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
        calls.push(path)
        if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], version: 'v1' })
        if (path === '/api/status') return jsonResponse({ projects: [{ name: 'alpha', base: 'alpha-branch' }] })
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
        if (path.startsWith('/api/usage?')) return jsonResponse(emptyUsage)
        if (path === '/api/model-quota-plans') return new Response('protected body', { status: 401 })
        if (path.startsWith('/api/logs')) return jsonResponse({ events: [], complete: true })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
    await user.click(screen.getByRole('button', { name: '执行日志' }))
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.type(screen.getByLabelText('日志Agent筛选'), 'w1')
    await user.click(screen.getByRole('button', { name: '跳到模型用量' }))

    await waitFor(() =>
      expect(usageCalls(paths(calls))).toEqual(['/api/usage?project=alpha&issue=42&agent=w1']),
    )
    expect(screen.queryByLabelText('运维与观察')).not.toBeInTheDocument()
    expect(screen.getByLabelText('用量项目筛选')).toHaveValue('alpha')
    expect(screen.getByLabelText('用量项目筛选')).toBeDisabled()
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('42')
    expect(screen.getByLabelText('用量成员筛选')).toHaveValue('w1')
    expect(screen.getByRole('button', { name: '用量明细', pressed: true })).toBeVisible()
    expect(calls).not.toContain('/api/model-quota-plans')
    await user.click(screen.getByRole('button', { name: '运行与额度' }))
    expect(await screen.findByText(/套餐额度需要通过管理认证/)).toBeVisible()
    expect(screen.queryByText('protected body')).toBeNull()
    expect(screen.queryByRole('article')).toBeNull()
    expect(screen.queryByRole('combobox', { name: '用量项目筛选' })).toBeNull()
    expect(calls.filter((path) => path.startsWith('/api/model-quota-plans'))).toEqual(['/api/model-quota-plans'])
    await user.click(screen.getByRole('button', { name: '用量明细' }))
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('42')
    expect(screen.getByLabelText('用量成员筛选')).toHaveValue('w1')
    expect(usageCalls(paths(calls))).toEqual(['/api/usage?project=alpha&issue=42&agent=w1'])

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await waitFor(() => expect(usageCalls(paths(calls))).toContain('/api/usage?project=beta'))
    expect(screen.getByLabelText('用量项目筛选')).toHaveValue('beta')
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('')
    expect(screen.getByLabelText('用量成员筛选')).toHaveValue('')
  })

  it('keeps an issue/member locate inside project observation and clears it when switching projects', async () => {
    const calls: string[] = []
    const conv = makeConv({
      id: 'c42',
      project: 'alpha',
      issue_id: '42',
      messages: [{ at: '2025-01-01T00:00:00Z', role: 'assistant', text: '正在处理' }],
    })
    const item = makeItem({ project: 'alpha', issue: { id: '42', title: '登录页记住我', body: '' } })
    const report = {
      project: 'alpha',
      issue: '42',
      members: [
        {
          id: 'w1',
          role: 'worker',
          name: '工人',
          session: 's1',
          rounds: [{ round: 1, task: '实现' }],
        },
      ],
      review: { rounds: [], ready: false, reasons: [] },
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
        calls.push(path)
        if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], version: 'v1' })
        if (path === '/api/status') return jsonResponse({ projects: [{ name: 'alpha', base: 'alpha-branch' }] })
        if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
        if (path === '/api/conversations/c42') return jsonResponse(conv)
        if (path.startsWith('/api/items')) return jsonResponse({ items: [item] })
        if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ messages: [], item })
        if (path.startsWith('/api/logs/collaboration?')) return jsonResponse(report)
        if (path.startsWith('/api/logs?')) return jsonResponse({ events: [], complete: true })
        if (path.startsWith('/api/usage?')) return jsonResponse(emptyUsage)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: the desk item entry is an issue navigation; the exact
    // (project, issue) standalone ticket work page hosts the collab tab.
    render(<App />)
    await user.click(await openFixtureButton('在独立工单页打开 42'))
    await screen.findByLabelText('需求讨论输入框')
    await user.click(screen.getByRole('tab', { name: '协作记录' }))
    await screen.findByTestId('collab-members')
    await user.click(screen.getByRole('button', { name: '按成员定位日志' }))

    await waitFor(() =>
      // #1145: the standalone ticket page's own execution-log read
      // (limit=50) precedes the member locate.
      expect(logCalls(paths(calls))).toEqual([
        '/api/logs?project=alpha&issue=42&limit=50',
        '/api/logs?project=alpha&issue=42&agent=w1&session=s1&page=1',
      ]),
    )
    expect(screen.queryByLabelText('运维与观察')).not.toBeInTheDocument()
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('alpha')
    expect(screen.getByLabelText('日志项目筛选')).toBeDisabled()
    expect(screen.getByLabelText('日志工单号筛选')).toHaveValue('42')
    expect(screen.getByLabelText('日志Agent筛选')).toHaveValue('w1')
    expect(screen.getByLabelText('日志session筛选')).toHaveValue('s1')

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('beta')
    expect(screen.getByLabelText('日志工单号筛选')).toHaveValue('')
    expect(screen.getByLabelText('日志Agent筛选')).toHaveValue('')
    expect(screen.getByLabelText('日志session筛选')).toHaveValue('')
    // Switching project dropped the inherited locate instead of re-firing it.
    expect(logCalls(paths(calls))).toEqual([
      // #1145: the standalone ticket page's own execution-log read precedes
      // the member locate; the project switch dropped the inherited locate.
      '/api/logs?project=alpha&issue=42&limit=50',
      '/api/logs?project=alpha&issue=42&agent=w1&session=s1&page=1',
    ])
  })

  it('opens the source project issue from system logs and returns to the system range', async () => {
    const calls: string[] = []
    const betaItem = makeItem({ project: 'beta', issue: { id: '42', title: 'beta 的任务', body: '' } })
    const event = {
      id: 'e1',
      time: '2025-06-01T08:00:00Z',
      kind: 'command',
      agent: 'dev',
      role: 'worker',
      text: 'done',
      project: 'beta',
      issue: '42',
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
        calls.push(path)
        if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], version: 'v1' })
        if (path === '/api/status') return jsonResponse({ projects: [] })
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items?project=beta') return jsonResponse({ items: [betaItem] })
        if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
        if (path.startsWith('/api/logs?')) return jsonResponse({ events: [event], complete: true })
        if (path.startsWith('/api/issues/discussion?project=beta&issue=42'))
          return jsonResponse({ messages: [], item: betaItem })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '原始日志' }))
    await user.selectOptions(await screen.findByLabelText('日志项目筛选'), 'beta')
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    await waitFor(() => expect(logCalls(paths(calls))).toContain('/api/logs?project=beta&issue=42&page=1'))
    const row = await screen.findByTestId('log-row-beta-42-e1')
    await user.click(within(row).getByRole('button', { name: '打开工单' }))
    expect(await screen.findByLabelText('需求讨论输入框')).toBeInTheDocument()
    expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
    expect(calls).toContain('/api/issues/discussion?project=beta&issue=42')

    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByRole('tab', { name: '原始日志' })).toHaveAttribute('aria-selected', 'true')
    expect(await screen.findByLabelText('日志项目筛选')).toHaveValue('beta')
  })
})
