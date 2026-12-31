import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import type { ConvView, Item, Proposal } from './api/types'
import {
  isTodoPending,
  todoEntries,
  todoKinds,
  todoSummary,
  todoTotal,
} from './components/todoModel'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// Issue #839 · V4 场景 01「待我处理」: sidebar count and todo page share one
// classification model; the page covers questions, delivery approvals and
// body proposals (including conversation-less tickets), dedupes multi-hit
// rows in the total, keeps empty and read failure distinct, keeps the last
// result marked on a failed refresh, never carries a project's items/count
// into another project, and refreshes from real state after handling.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  resetPendingWritesForTest()
})

function proposalOf(patch: Partial<Proposal> = {}): Proposal {
  return { title: '修正登录提示', body: '提案首行\n提案第二行', reason: '修正措辞', digest: 'd1', id: 'p1', ...patch }
}

function discussionOf(item: Item) {
  return {
    id: `issue:${item.project}#${item.issue.id}`,
    kind: 'development',
    project: item.project,
    issue_id: item.issue.id,
    messages: [],
    drafts: [],
    confirms: {},
    updated_at: '2026-01-01T00:00:00Z',
    item,
  }
}

type ExtraRoute = (url: URL, path: string, init?: RequestInit) => Response | Promise<Response> | undefined

function mockApi({
  projects = ['alpha', 'beta'],
  conversations = [],
  items,
  runtime,
  extra,
}: {
  projects?: string[]
  conversations?: ConvView[]
  items?: (project: string, call: number) => Response | Promise<Response> | undefined
  runtime?: (project: string) => Response | Promise<Response> | undefined
  extra?: ExtraRoute
} = {}) {
  const calls: string[] = []
  const itemCalls: string[] = []
  const counts = new Map<string, number>()
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    calls.push(path)
    const url = new URL(path, 'http://test')
    if (url.pathname === '/api/projects') {
      return jsonResponse({ projects, model_enabled: true, version: 'v4' })
    }
    if (url.pathname === '/api/status') {
      return jsonResponse({ projects: projects.map((name) => ({ name, base: name + '-branch' })) })
    }
    if (url.pathname === '/api/conversations') return jsonResponse({ conversations })
    if (url.pathname === '/api/items') {
      itemCalls.push(path)
      const project = url.searchParams.get('project') ?? ''
      const call = (counts.get(project) ?? 0) + 1
      counts.set(project, call)
      const response = await items?.(project, call)
      return response ?? jsonResponse({ items: [] })
    }
    if (url.pathname === '/api/items/runtime') {
      const project = url.searchParams.get('project') ?? ''
      return runtime?.(project) ?? jsonResponse({ items: [] })
    }
    if (extra) {
      const response = await extra(url, path, init)
      if (response !== undefined) return response
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return { calls, itemCalls, fetchMock }
}

const sidebar = () => within(screen.getByRole('complementary', { name: '会话列表' }))
const todoNav = () => sidebar().getByRole('button', { name: /^待我处理/ })
const todoBadge = () => todoNav().querySelector('.cv-count')?.textContent ?? null
const clickTodoNav = async (user: ReturnType<typeof userEvent.setup>) => {
  await user.click(todoNav())
}

describe('#839 todo classification model', () => {
  it('classifies independent categories, dedupes by project+issue and ignores waits/queue/handled', () => {
    const multi = makeItem({
      project: 'alpha',
      issue: { id: '42', title: '多类命中', body: '' },
      status: 'approval',
      question_id: 'q-1',
      detail: '采用哪个方案？',
      approval: { reason: '需要人工批准' },
      pr: { id: 'p1', head: 'abc123', branch: 'feat/x', base: 'dev' },
      proposal: proposalOf(),
    })
    expect(todoKinds(multi)).toEqual(['ask', 'approval', 'proposal'])
    expect(isTodoPending(multi)).toBe(true)

    // A wait alone never creates a manual item, even with a stale question
    // id or approval marker. An independent proposal alongside a wait is
    // covered by #1006/F2 in todo1006.test.tsx.
    const autoWait = makeItem({
      status: 'blocked',
      wait_kind: 'checks',
      question_id: 'q-ci',
      approval: { reason: '旧标记' },
    })
    const queued = makeItem({ status: 'queue', approval: { reason: '排队' }, proposal: proposalOf() })
    const closed = makeItem({ status: 'closed', question_id: 'q-old', proposal: proposalOf() })
    const handled = makeItem({ status: 'running', detail: '进行中' })
    expect(todoKinds(autoWait)).toEqual([])
    expect(todoKinds(queued)).toEqual([])
    expect(todoKinds(closed)).toEqual([])
    expect(todoKinds(handled)).toEqual([])
    for (const item of [autoWait, queued, closed, handled]) expect(isTodoPending(item)).toBe(false)

    const betaSameNumber = makeItem({
      project: 'beta',
      issue: { id: '42', title: 'beta 问题', body: '' },
      status: 'needs_input',
    })
    const entries = todoEntries([
      multi,
      { ...multi, issue: { ...multi.issue, title: '重复行' } },
      autoWait,
      queued,
      closed,
      handled,
      betaSameNumber,
    ])
    expect(entries.map((entry) => `${entry.item.project}#${entry.item.issue.id}#${entry.item.issue.title}`)).toEqual([
      'alpha#42#多类命中',
      'beta#42#beta 问题',
    ])
    expect(todoTotal([multi, multi, betaSameNumber, autoWait, queued, handled])).toBe(2)
  })

  it('summarizes only real fields with explicit placeholders for missing data', () => {
    const ask = makeItem({
      status: 'needs_input',
      detail: '  选哪个\n方案？ ',
      progress: { stage: '等待答复', pulse: '团队有一项提问', needs_action: true },
    })
    expect(todoSummary(ask, 'ask')).toBe('选哪个 方案？')
    const pulseOnly = makeItem({
      status: 'running',
      question_id: 'q-1',
      progress: { stage: '等待答复', pulse: 'Lead 正在等待你的答复', needs_action: true },
    })
    expect(todoSummary(pulseOnly, 'ask')).toBe('Lead 正在等待你的答复')
    expect(todoSummary(makeItem({ status: 'running', question_id: 'q-1' }), 'ask')).toContain('未随工单返回')

    const approval = makeItem({
      status: 'approval',
      pr: { id: 'p1', head: 'deadbeef', branch: 'feat/delivery', base: 'dev' },
      approval: { reason: '命中受保护路径' },
    })
    expect(todoSummary(approval, 'approval')).toBe('候选 deadbeef · 命中受保护路径')
    const branchOnly = makeItem({
      status: 'approval',
      pr: { id: 'p2', head: '', branch: 'feat/config', base: 'dev' },
      approval: { delivery_summary: '更新交付规则' },
    })
    expect(todoSummary(branchOnly, 'approval')).toBe('候选 feat/config · 更新交付规则')
    expect(todoSummary(makeItem({ status: 'approval' }), 'approval')).toContain('未随工单返回')

    const proposal = makeItem({
      status: 'running',
      proposal: proposalOf({ title: '登录页记住我', body: '第一行\n第二行', reason: '原因' }),
    })
    expect(todoSummary(proposal, 'proposal')).toBe('登录页记住我 · 第一行')
    expect(todoSummary(proposal, 'proposal')).not.toContain('第二行')
    const proposalReason = makeItem({
      status: 'running',
      proposal: proposalOf({ title: '仅原因', body: '\n  ', reason: '补充原因' }),
    })
    expect(todoSummary(proposalReason, 'proposal')).toBe('仅原因 · 补充原因')
    expect(todoSummary(makeItem({ status: 'running' }), 'proposal')).toContain('未随工单返回')
  })
})

describe('#839 待我处理 page and sidebar', () => {
  it('keeps counts per project, does not carry the old count/rows while the new project loads', async () => {
    const alphaItem = makeItem({
      project: 'alpha',
      issue: { id: '42', title: 'alpha 待答复', body: '' },
      status: 'needs_input',
      question_id: 'q-a',
      detail: 'alpha 的问题',
    })
    const betaAsk = makeItem({
      project: 'beta',
      issue: { id: '42', title: 'beta 待答复', body: '' },
      status: 'needs_input',
      question_id: 'q-b',
      detail: 'beta 的问题',
    })
    const betaApproval = makeItem({
      project: 'beta',
      issue: { id: '43', title: 'beta 待审批', body: '' },
      status: 'approval',
      approval: { reason: '需要批准' },
      pr: { id: 'p43', head: 'cafe43', branch: 'feat/b', base: 'dev' },
    })
    let releaseBeta!: (response: Response) => void
    const betaRead = new Promise<Response>((resolve) => {
      releaseBeta = resolve
    })
    const { itemCalls } = mockApi({
      items: (project, call) => {
        if (project === 'alpha') return jsonResponse({ items: [alphaItem] })
        if (project === 'beta' && call === 1) return betaRead
        return jsonResponse({ items: [] })
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))

    await clickTodoNav(user)
    expect(await screen.findByTestId('todo-row-alpha-42')).toBeVisible()
    expect(screen.getByText('alpha 待答复')).toBeVisible()
    expect(screen.getByTestId('todo-summary')).toHaveTextContent('alpha 的问题')

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
    // While beta's first items read is in flight, nothing from alpha remains.
    expect(todoBadge()).toBeNull()
    expect(screen.queryByTestId('todo-row-alpha-42')).toBeNull()
    expect(screen.queryByText('alpha 待答复')).toBeNull()
    expect(screen.getByText('正在加载工单…')).toBeVisible()
    expect(screen.queryByTestId('todo-count-all')).toBeNull()

    releaseBeta(jsonResponse({ items: [betaAsk, betaApproval] }))
    expect(await screen.findByTestId('todo-row-beta-42')).toBeVisible()
    expect(await screen.findByTestId('todo-row-beta-43')).toBeVisible()
    await waitFor(() => expect(todoBadge()).toBe('2'))
    expect(screen.queryByText('alpha 待答复')).toBeNull()
    expect(screen.getByText('beta 待答复')).toBeVisible()
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('2')
    expect(itemCalls.filter((path) => path.includes('project=beta')).length).toBeGreaterThanOrEqual(1)
  })

  it('counts an external issue without a conversation and opens its direct discussion', async () => {
    const external = makeItem({
      project: 'demo',
      issue: { id: '42', title: '外部工单', body: '' },
      status: 'needs_input',
      question_id: 'q-ext',
      detail: '外部问题需要答复',
    })
    const { calls } = mockApi({
      projects: ['demo'],
      conversations: [],
      items: () => jsonResponse({ items: [external] }),
      extra: (url) => {
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(external))
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)

    await user.click(await screen.findByTestId('todo-row-demo-42'))
    expect(await screen.findByRole('heading', { name: '#42 外部工单' })).toBeVisible()
    expect(await screen.findByLabelText('需求讨论输入框')).toBeVisible()
    expect(calls).toContain('/api/issues/discussion?project=demo&issue=42')
    expect(calls.filter((path) => path.startsWith('/api/conversations/'))).toEqual([])
  })

  it('dedupes a multi-hit ticket in 全部 while listing it under each matching tab with that category summary', async () => {
    const multi = makeItem({
      project: 'demo',
      issue: { id: '1', title: '多类命中', body: '' },
      status: 'approval',
      question_id: 'q-1',
      detail: '采用哪个方案？',
      approval: { reason: '命中受保护路径' },
      pr: { id: 'p1', head: 'abc123', branch: 'feat/x', base: 'dev' },
      proposal: proposalOf({ title: '提案标题', body: '提案首行\n提案第二行' }),
    })
    const autoWait = makeItem({
      project: 'demo',
      issue: { id: '2', title: 'CI 等待', body: '' },
      status: 'blocked',
      wait_kind: 'checks',
      detail: '等待托管检查',
      question_id: 'q-ci',
    })
    const queued = makeItem({
      project: 'demo',
      issue: { id: '3', title: '排队中', body: '' },
      status: 'queue',
      proposal: proposalOf(),
    })
    const handled = makeItem({
      project: 'demo',
      issue: { id: '4', title: '已处理', body: '' },
      status: 'running',
    })
    mockApi({
      projects: ['demo'],
      items: () => jsonResponse({ items: [multi, autoWait, queued, handled] }),
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)

    expect(await screen.findByTestId('todo-row-demo-1')).toBeVisible()
    expect(screen.getAllByTestId(/^todo-row-/)).toHaveLength(1)
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-ask')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-approval')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-proposal')).toHaveTextContent('1')
    expect(screen.queryByText('CI 等待')).toBeNull()
    expect(screen.queryByText('排队中')).toBeNull()
    expect(screen.queryByText('已处理')).toBeNull()

    const activeRow = () => within(screen.getByTestId('todo-row-demo-1'))
    expect(activeRow().getByTestId('todo-action')).toHaveTextContent('答复')
    expect(activeRow().getByTestId('todo-summary')).toHaveTextContent('采用哪个方案？')
    expect(activeRow().getByTestId('todo-kind-ask')).toBeVisible()
    expect(activeRow().getByTestId('todo-kind-approval')).toBeVisible()
    expect(activeRow().getByTestId('todo-kind-proposal')).toBeVisible()

    await user.click(screen.getByTestId('todo-tab-ask'))
    expect(activeRow().getByTestId('todo-action')).toHaveTextContent('答复')
    expect(activeRow().getByTestId('todo-summary')).toHaveTextContent('采用哪个方案？')

    await user.click(screen.getByTestId('todo-tab-approval'))
    expect(activeRow().getByTestId('todo-action')).toHaveTextContent('查看审批')
    expect(activeRow().getByTestId('todo-summary')).toHaveTextContent('候选 abc123 · 命中受保护路径')

    await user.click(screen.getByTestId('todo-tab-proposal'))
    expect(activeRow().getByTestId('todo-action')).toHaveTextContent('核对正文')
    expect(activeRow().getByTestId('todo-summary')).toHaveTextContent('提案标题 · 提案首行')
    expect(activeRow().getByTestId('todo-summary')).not.toHaveTextContent('提案第二行')
    expect(screen.getAllByTestId(/^todo-row-/)).toHaveLength(1)
    expect(todoBadge()).toBe('1')
  })

  it('shows the empty state distinctly from a failed first read with redacted wording', async () => {
    mockApi({ projects: ['demo'], items: () => jsonResponse({ items: [] }) })
    const user = userEvent.setup()
    const first = render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await clickTodoNav(user)
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('0')
    expect(screen.queryByRole('alert')).toBeNull()
    first.unmount()

    mockApi({
      projects: ['demo'],
      items: () => jsonResponse({ error: 'secret internal body' }, 503),
    })
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await clickTodoNav(user)
    const alert = await screen.findByTestId('todo-error')
    expect(alert).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(alert).not.toHaveTextContent('secret internal body')
    expect(screen.queryByText('暂无待处理工单')).toBeNull()
    expect(screen.queryByTestId('todo-count-all')).toBeNull()
    expect(screen.queryAllByTestId(/^todo-row-/)).toHaveLength(0)
    expect(todoBadge()).toBeNull()
  })

  it('keeps the last good result and count marked on a refresh failure, then clears on a successful refresh', async () => {
    const item = makeItem({
      project: 'demo',
      issue: { id: '42', title: '待答复工单', body: '' },
      status: 'needs_input',
      question_id: 'q-1',
      detail: '请确认环境',
    })
    mockApi({
      projects: ['demo'],
      items: (_project, call) => {
        if (call === 1) return jsonResponse({ items: [item] })
        // #1005: entering the todo page itself issues a fresh read before
        // the manual refresh below.
        if (call === 2) return jsonResponse({ items: [item] })
        if (call === 3) return jsonResponse({ error: 'secret internal detail' }, 503)
        return jsonResponse({ items: [] })
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)
    expect(await screen.findByTestId('todo-row-demo-42')).toBeVisible()

    await user.click(screen.getByRole('button', { name: '刷新' }))
    const stale = await screen.findByTestId('todo-stale')
    expect(stale).toHaveTextContent('刷新失败，显示的是上次结果：服务暂时不可用，请稍后重试')
    expect(stale).not.toHaveTextContent('secret internal detail')
    expect(screen.getByTestId('todo-row-demo-42')).toBeVisible()
    expect(screen.getByTestId('todo-summary')).toHaveTextContent('请确认环境')
    expect(todoBadge()).toBe('1')
    expect(screen.queryByText('暂无待处理工单')).toBeNull()

    await user.click(screen.getByRole('button', { name: '刷新' }))
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.queryByTestId('todo-stale')).toBeNull()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(todoBadge()).toBeNull()
  })

  it('shows only the failure (no old rows/count) when the first read of the new project fails', async () => {
    const alphaItem = makeItem({
      project: 'alpha',
      issue: { id: '42', title: 'alpha 待办', body: '' },
      status: 'needs_input',
      question_id: 'q-a',
      detail: 'alpha 问题',
    })
    let releaseBeta!: (response: Response) => void
    const betaRead = new Promise<Response>((resolve) => {
      releaseBeta = resolve
    })
    mockApi({
      items: (project, call) => {
        if (project === 'alpha') return jsonResponse({ items: [alphaItem] })
        if (project === 'beta' && call === 1) return betaRead
        return jsonResponse({ items: [] })
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)
    expect(await screen.findByTestId('todo-row-alpha-42')).toBeVisible()

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    expect(todoBadge()).toBeNull()
    expect(screen.queryByTestId('todo-row-alpha-42')).toBeNull()
    expect(screen.getByText('正在加载工单…')).toBeVisible()

    releaseBeta(jsonResponse({ error: 'secret beta diagnostics' }, 503))
    const alert = await screen.findByTestId('todo-error')
    expect(alert).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(alert).not.toHaveTextContent('secret beta diagnostics')
    expect(screen.queryByText('暂无待处理工单')).toBeNull()
    expect(screen.queryAllByTestId(/^todo-row-/)).toHaveLength(0)
    expect(todoBadge()).toBeNull()
    expect(screen.queryByTestId('todo-count-all')).toBeNull()
  })

  it('opens a linked conversation for its row and the direct discussion for an external row', async () => {
    const linked = makeItem({
      project: 'demo',
      issue: { id: '42', title: '关联工单', body: '' },
      status: 'needs_input',
      question_id: 'q-42',
      detail: '关联问题',
    })
    const external = makeItem({
      project: 'demo',
      issue: { id: '43', title: '外部工单', body: '' },
      status: 'needs_input',
      question_id: 'q-43',
      detail: '外部问题',
    })
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42', messages: [] })
    const { calls } = mockApi({
      projects: ['demo'],
      conversations: [conv],
      items: () => jsonResponse({ items: [linked, external] }),
      extra: (url) => {
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') {
          const issue = url.searchParams.get('issue')
          return jsonResponse(discussionOf(issue === '43' ? external : linked))
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('2'))
    await clickTodoNav(user)

    await user.click(await screen.findByTestId('todo-row-demo-42'))
    expect(await screen.findByRole('heading', { name: '#42 关联工单' })).toBeVisible()
    expect(await screen.findByLabelText('需求讨论输入框')).toBeVisible()
    // #1145: the row lands on the exact (project, issue) standalone page,
    // which reads the discussion instead of the conversation snapshot.
    expect(calls.some((c) => c.startsWith('/api/issues/discussion'))).toBe(true)
    expect(calls).toContain('/api/issues/discussion?project=demo&issue=42')

    await clickTodoNav(user)
    await user.click(await screen.findByTestId('todo-row-demo-43'))
    expect(await screen.findByRole('heading', { name: '#43 外部工单' })).toBeVisible()
    expect(calls).toContain('/api/issues/discussion?project=demo&issue=43')
  })

  it('updates list and count after an answered question is handled', async () => {
    let current = makeItem({
      project: 'demo',
      issue: { id: '42', title: '答复工单', body: '' },
      status: 'needs_input',
      question_id: 'q-42',
      detail: '请确认部署环境',
      result: { kind: 'needs_input', question: '请确认部署环境' },
    })
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42', messages: [] })
    const actions: Record<string, unknown>[] = []
    const { itemCalls } = mockApi({
      projects: ['demo'],
      conversations: [conv],
      items: () => jsonResponse({ items: [current] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(current))
        if (url.pathname === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          actions.push(body)
          if (body.action === 'reply') {
            current = makeItem({
              project: 'demo',
              issue: { id: '42', title: '答复工单', body: '' },
              status: 'running',
            })
          }
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)
    await user.click(await screen.findByTestId('todo-row-demo-42'))

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '使用预发环境')
    // #953: answering the shown question is the explicit 「答复问题」 gesture.
    await user.click(screen.getByTestId('send-answer'))
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '使用预发环境',
      expected_status: 'needs_input',
    })
    await waitFor(() => expect(itemCalls.length).toBeGreaterThanOrEqual(2))

    await clickTodoNav(user)
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(todoBadge()).toBeNull()
  })

  it('updates list and count after approving a delivery', async () => {
    let current = makeItem({
      project: 'demo',
      issue: { id: '42', title: '待批准工单', body: '' },
      status: 'approval',
      approval: { reason: '命中受保护路径' },
      pr: { id: 'p42', head: 'head123', branch: 'feat/delivery', base: 'dev' },
    })
    const actions: Record<string, unknown>[] = []
    const { itemCalls } = mockApi({
      projects: ['demo'],
      items: () => jsonResponse({ items: [current] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(current))
        if (url.pathname === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          actions.push(body)
          current = { ...current, status: 'queue' }
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)
    await user.click(await screen.findByTestId('todo-row-demo-42'))

    const approve = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(approve[0])
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'approve',
      expected_status: 'approval',
      head: 'head123',
    })
    await waitFor(() => expect(itemCalls.length).toBeGreaterThanOrEqual(2))

    await clickTodoNav(user)
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(todoBadge()).toBeNull()
  })

  it('lands a proposal row on the body tab and refreshes the list/count after accepting it', async () => {
    let current = makeItem({
      project: 'demo',
      issue: { id: '42', title: '登录页记住我', body: '现行正文' },
      status: 'running',
      proposal: proposalOf({ title: '修正登录提示', body: '提案正文', id: 'p9', digest: 'd9' }),
    })
    const posts: Record<string, unknown>[] = []
    const { itemCalls } = mockApi({
      projects: ['demo'],
      items: () => jsonResponse({ items: [current] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(current))
        if (url.pathname === '/api/issues/body') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          posts.push(body)
          current = makeItem({
            project: 'demo',
            issue: { id: '42', title: '登录页记住我', body: '已采纳后的正文' },
            status: 'running',
          })
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await clickTodoNav(user)
    expect(await screen.findByTestId('todo-row-demo-42')).toHaveTextContent('核对正文')

    await user.click(screen.getByTestId('todo-row-demo-42'))
    const bodyTab = await screen.findByRole('tab', { name: '工单正文' })
    await waitFor(() => expect(bodyTab).toHaveAttribute('aria-selected', 'true'))
    expect(await screen.findByTestId('decision-proposal')).toBeVisible()

    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    expect(posts[0]).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    await waitFor(() => expect(itemCalls.length).toBeGreaterThanOrEqual(2))

    await clickTodoNav(user)
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(todoBadge()).toBeNull()
  })
})
