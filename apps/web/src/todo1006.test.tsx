import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { itemStatusLabel, stallLine } from './components/ops/overviewModel'
import type { ConvView, Item } from './api/types'
import { todoActionLabel, todoKinds, todoSummary, todoTabLabel } from './components/todoModel'
import { makeConv, makeItem, jsonResponse } from './test/helpers'

// Issue #1006: the 「待我处理」 desk distinguishes an execution failure
// (#995 Reviewer-timeout handback), a verified question and a human
// decision to confirm. Every entry — sidebar count, todo page, ticket list
// badge, chat status and detail — judges the same ticket from the same
// structured facts, automatic waits never produce a manual todo, and a
// failed manual recovery keeps the todo with a redacted, diagnosable cause.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
})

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

function mockApi({
  projects = ['demo'],
  conversations = [],
  items,
  extra,
}: {
  projects?: string[]
  conversations?: ConvView[]
  items?: () => Response | Promise<Response>
  extra?: (url: URL, path: string, init?: RequestInit) => Response | Promise<Response> | undefined
} = {}) {
  const calls: string[] = []
  const actions: Record<string, unknown>[] = []
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    calls.push(path)
    const url = new URL(path, 'http://test')
    if (url.pathname === '/api/projects') return jsonResponse({ projects, model_enabled: true, version: 'v4' })
    if (url.pathname === '/api/status') {
      return jsonResponse({ projects: projects.map((name) => ({ name, base: name + '-branch' })) })
    }
    if (url.pathname === '/api/conversations') return jsonResponse({ conversations })
    if (url.pathname === '/api/items') {
      const response = await items?.()
      return response ?? jsonResponse({ items: [] })
    }
    if (url.pathname === '/api/actions') {
      actions.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
      return (await extra?.(url, path, init)) ?? jsonResponse({ ok: true })
    }
    const response = await extra?.(url, path, init)
    if (response !== undefined) return response
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return { calls, actions, fetchMock }
}

const sidebar = () => within(screen.getByRole('complementary', { name: '会话列表' }))
const todoBadge = () => sidebar().getByRole('button', { name: /^待我处理/ }).querySelector('.cv-count')?.textContent ?? null

// #995: after a Reviewer timeout the team handed the ticket back with a
// failed structured result — no verified question exists.
const reviewerTimeout = (patch: Partial<Item> = {}): Partial<Item> => ({
  status: 'needs_input',
  result: { kind: 'failed', detail: '独立审查超时，未产出可合并候选', wait_id: 'hold-a' },
  ...patch,
})

describe('#1006 todo classification', () => {
  it('separates execution failure, verified question and human confirmation', () => {
    expect(todoKinds(makeItem(reviewerTimeout()))).toEqual(['failed'])
    expect(todoKinds(makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '选哪个方案？' } }))).toEqual(['ask'])
    expect(todoKinds(makeItem({ status: 'needs_input', question_id: 'q-1' }))).toEqual(['ask'])
    expect(todoKinds(makeItem({ status: 'needs_input', result: { kind: 'no_changes', detail: '当前实现已满足' } }))).toEqual(['confirm'])
    expect(todoKinds(makeItem({ status: 'needs_input' }))).toEqual(['confirm'])
    // A running desk with a live Lead question stays a reply todo.
    expect(todoKinds(makeItem({ status: 'running', question_id: 'q-2' }))).toEqual(['ask'])
    // Automatic waits and queued work never produce a manual todo.
    expect(todoKinds(makeItem({ status: 'blocked', wait_kind: 'checks' }))).toEqual([])
    expect(todoKinds(makeItem({ status: 'blocked', wait_kind: 'retry' }))).toEqual([])
    expect(todoKinds(makeItem({ status: 'blocked', waiting_for: ['demo#7'] }))).toEqual([])
    expect(todoKinds(makeItem({ status: 'queue' }))).toEqual([])
  })

  it('summarizes the failure cause from the structured result with an explicit placeholder', () => {
    const failed = makeItem(reviewerTimeout())
    expect(todoSummary(failed, 'failed')).toBe('独立审查超时，未产出可合并候选')
    expect(todoSummary(makeItem({ status: 'needs_input', result: { kind: 'failed' } }), 'failed'))
      .toContain('失败原因未随工单返回')
    expect(todoSummary(makeItem(reviewerTimeout()), 'ask')).not.toBe('独立审查超时，未产出可合并候选')

    const confirm = makeItem({ status: 'needs_input', result: { kind: 'no_changes', detail: '当前实现已满足验收条件' } })
    expect(todoSummary(confirm, 'confirm')).toBe('当前实现已满足验收条件')
    expect(todoSummary(makeItem({ status: 'needs_input' }), 'confirm')).toContain('说明未随工单返回')

    expect(todoTabLabel.failed).toBe('执行异常')
    expect(todoTabLabel.confirm).toBe('待确认')
    expect(todoActionLabel.failed).toBe('查看并恢复')
  })

  it('names the execution result consistently in the ticket list badge and stall line', () => {
    const failed = makeItem(reviewerTimeout())
    expect(itemStatusLabel(failed)).toBe('执行失败')
    expect(stallLine(failed)).toBe('执行失败：独立审查超时，未产出可合并候选')
    expect(stallLine(makeItem({ status: 'needs_input', result: { kind: 'failed' } })))
      .toContain('原因未随工单返回')
    expect(itemStatusLabel(makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '选哪个方案？' } })))
      .toBe('等待你答复')
    expect(itemStatusLabel(makeItem({ status: 'needs_input' }))).toBe('待确认')
    expect(stallLine(makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '选哪个方案？' } })))
      .toBe('Lead 正在等待你的答复，请点开工单处理')
    expect(stallLine(makeItem({ status: 'needs_input' }))).toContain('待人工判断')
    // Automatic waits keep their own labels, never a manual one.
    expect(itemStatusLabel(makeItem({ status: 'blocked', wait_kind: 'checks' }))).toBe('等待 CI')
    expect(itemStatusLabel(makeItem({ status: 'blocked', waiting_for: ['demo#7'] }))).toBe('等待依赖')
    expect(stallLine(makeItem({ status: 'blocked', wait_kind: 'checks', detail: '' }))).not.toContain('答复')
  })
})

describe('#1006 待我处理 entry and recovery', () => {
  it('shows a Reviewer-timeout handback under 全部/执行异常 with its cause, reaches recovery, and no fake question', async () => {
    const item = makeItem(reviewerTimeout({ issue: { id: '42', title: '修复登录超时', body: '' } }))
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42', messages: [] })
    mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [item] }),
      extra: (url) => {
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))

    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const row = await screen.findByTestId('todo-row-demo-42')
    expect(row).toBeVisible()
    expect(within(row).getByTestId('todo-kind-failed')).toHaveTextContent('执行异常')
    expect(within(row).getByTestId('todo-summary')).toHaveTextContent('独立审查超时，未产出可合并候选')
    expect(within(row).getByTestId('todo-action')).toHaveTextContent('查看并恢复')
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-failed')).toHaveTextContent('1')
    expect(screen.queryByTestId('todo-kind-ask')).toBeNull()

    await user.click(screen.getByTestId('todo-tab-failed'))
    expect(screen.getByTestId('todo-row-demo-42')).toBeVisible()
    await user.click(screen.getByTestId('todo-tab-ask'))
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(screen.getByText('暂无待答复')).toBeVisible()

    // The entry lands on the ticket where the existing recovery lives; no
    // fabricated question is presented for answering.
    await user.click(screen.getByTestId('todo-tab-all'))
    await user.click(screen.getByTestId('todo-row-demo-42'))
    expect(await screen.findByRole('heading', { name: '#42 修复登录超时' })).toBeVisible()
    expect(await screen.findByTestId('decision-result')).toHaveTextContent('执行失败')
    expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument()
    expect(screen.queryByPlaceholderText('输入答复…')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
  })

  it('keeps the todo and shows a redacted cause when recovery fails, then clears it on success', async () => {
    let item = makeItem(reviewerTimeout({ issue: { id: '42', title: '修复登录超时', body: '' } }))
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42', messages: [] })
    const actions: Record<string, unknown>[] = []
    let resumeFails = true
    mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [item] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        if (url.pathname === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          actions.push(body)
          if (body.action === 'resume' && !resumeFails) {
            item = makeItem({ project: 'demo', issue: { id: '42', title: '修复登录超时', body: '' }, status: 'running' })
          }
          if (body.action === 'resume' && resumeFails) return jsonResponse({ error: 'secret runner diagnostics' }, 503)
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-42'))

    await user.click(await screen.findByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '恢复' }))
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({ project: 'demo', issue: '42', action: 'resume', expected_status: 'needs_input' })
    // Failure keeps the todo and its count, and the shown cause is redacted.
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('服务暂时不可用')
    expect(alert).toHaveTextContent('结果未确认')
    expect(alert).not.toHaveTextContent('secret runner diagnostics')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    expect(await screen.findByTestId('todo-row-demo-42')).toBeVisible()

    // Acknowledge the unconfirmed outcome before retrying the same action.
    await user.click(screen.getByTestId('todo-row-demo-42'))
    await user.click(await screen.findByRole('button', { name: '已核对，允许新操作' }))
    resumeFails = false
    await user.click(await screen.findByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '恢复' }))
    await waitFor(() => expect(actions).toHaveLength(2))
    // Success refreshes the ticket; the execution-failure todo disappears
    // and the sidebar count follows.
    await waitFor(() => expect(todoBadge()).toBeNull())
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    expect(await screen.findByText('暂无待处理工单')).toBeVisible()
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
  })

  it('keeps other valid todos when one failure is recovered, and auto waits produce none', async () => {
    let failed = makeItem(reviewerTimeout({ issue: { id: '42', title: '执行异常工单', body: '' } }))
    const ask = makeItem({
      project: 'demo',
      issue: { id: '43', title: '真实提问工单', body: '' },
      status: 'needs_input',
      result: { kind: 'needs_input', question: '采用哪个部署区域？', wait_id: 'hold-b' },
    })
    const approval = makeItem({
      project: 'demo',
      issue: { id: '44', title: '审批工单', body: '' },
      status: 'approval',
      approval: { reason: '命中受保护路径' },
      pr: { id: 'p44', head: 'cafe44', branch: 'feat/a', base: 'dev' },
    })
    const confirm = makeItem({
      project: 'demo',
      issue: { id: '45', title: '无需改动工单', body: '' },
      status: 'needs_input',
      result: { kind: 'no_changes', detail: '当前实现已满足验收条件' },
    })
    const ciWait = makeItem({
      project: 'demo',
      issue: { id: '46', title: 'CI 等待工单', body: '' },
      status: 'blocked',
      wait_kind: 'checks',
      wait_next: '2026-12-24T05:00:00Z',
    })
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42', messages: [] })
    mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [failed, ask, approval, confirm, ciWait] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') {
          const issue = url.searchParams.get('issue')
          return jsonResponse(discussionOf(issue === '42' ? failed : makeItem()))
        }
        if (url.pathname === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          if (body.action === 'resume') {
            failed = makeItem({ project: 'demo', issue: { id: '42', title: '执行异常工单', body: '' }, status: 'running' })
          }
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    // 4 manual todos; the automatic CI wait never counts.
    await waitFor(() => expect(todoBadge()).toBe('4'))

    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    expect(await screen.findByTestId('todo-row-demo-42')).toBeVisible()
    expect(screen.getByTestId('todo-count-failed')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-ask')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-approval')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-confirm')).toHaveTextContent('1')
    expect(screen.queryByTestId('todo-row-demo-46')).toBeNull()

    expect(within(screen.getByTestId('todo-row-demo-43')).getByTestId('todo-action')).toHaveTextContent('答复')
    expect(within(screen.getByTestId('todo-row-demo-44')).getByTestId('todo-action')).toHaveTextContent('查看审批')
    expect(within(screen.getByTestId('todo-row-demo-45')).getByTestId('todo-action')).toHaveTextContent('查看确认')

    await user.click(screen.getByTestId('todo-row-demo-42'))
    await user.click(await screen.findByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '恢复' }))
    // The failure todo clears; the question, approval and confirmation stay.
    await waitFor(() => expect(todoBadge()).toBe('3'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await screen.findByTestId('todo-row-demo-43')
    expect(screen.queryByTestId('todo-row-demo-42')).toBeNull()
    expect(screen.getByTestId('todo-row-demo-44')).toBeVisible()
    expect(screen.getByTestId('todo-row-demo-45')).toBeVisible()
    expect(screen.getByTestId('todo-count-failed')).toHaveTextContent('0')
    expect(screen.getByTestId('todo-count-confirm')).toHaveTextContent('1')
  })
})
