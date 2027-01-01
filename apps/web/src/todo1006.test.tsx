import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { chatIssueStatus, currentQuestionText, issueNotice } from './components/chatIssueState'
import { blockedKind, itemStatusLabel, openPriority, stallLine } from './components/ops/overviewModel'
import { needsUserTurn, turnOf } from './lib/derive'
import { replyWaitId } from './lib/intervention'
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
    // #1006/F1: a needs_input handback whose question_id is only the hold
    // identity — no verified question body — is NOT replyable; every entry
    // now agrees it is a human decision to confirm.
    expect(todoKinds(makeItem({ status: 'needs_input', question_id: 'q-1' }))).toEqual(['confirm'])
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

describe('#1006 F1: one shared classification across all entries', () => {
  // A failed handback that still carries a stale question_id: the failure —
  // not the question — is the human intervention every entry names.
  const failedWithStaleQuestion = makeItem(reviewerTimeout({ question_id: 'hold-stale' }))
  // A needs_input handback whose question_id is only the hold identity, with
  // no verified question body: a human decision to confirm, not a reply.
  const holdIdNoBody = makeItem({ status: 'needs_input', question_id: 'hold-1' })
  // An automatic CI wait that happens to carry an incidental question_id:
  // never a manual todo anywhere.
  const autoWaitWithQuestion = makeItem({ status: 'blocked', wait_kind: 'checks', question_id: 'stale-q' })
  // A real Lead question on a running desk: replyable everywhere.
  const liveLeadQuestion = makeItem({ status: 'running', question_id: 'q-live' })

  it('ranks the execution failure above a stale question_id in todo, list, conversation and detail', () => {
    expect(todoKinds(failedWithStaleQuestion)).toEqual(['failed'])
    expect(itemStatusLabel(failedWithStaleQuestion)).toBe('执行失败')
    expect(stallLine(failedWithStaleQuestion)).toContain('执行失败')
    expect(chatIssueStatus(failedWithStaleQuestion)).toBe('执行失败')
    expect(turnOf({ issue_id: '42' }, failedWithStaleQuestion).label).toBe('执行失败')
    expect(needsUserTurn(failedWithStaleQuestion)).toBe(true)
  })

  it('agrees a hold-identity question_id without a body is 待确认, not 待答复', () => {
    expect(todoKinds(holdIdNoBody)).toEqual(['confirm'])
    expect(itemStatusLabel(holdIdNoBody)).toBe('待确认')
    expect(stallLine(holdIdNoBody)).toContain('待人工判断')
    expect(chatIssueStatus(holdIdNoBody)).toBe('待人工确认')
    expect(turnOf({ issue_id: '42' }, holdIdNoBody).label).toBe('待人工确认')
    expect(needsUserTurn(holdIdNoBody)).toBe(true)
  })

  it('never turns an automatic wait into a manual ask, pin or top priority', () => {
    expect(todoKinds(autoWaitWithQuestion)).toEqual([])
    expect(itemStatusLabel(autoWaitWithQuestion)).toBe('等待 CI')
    expect(stallLine(autoWaitWithQuestion)).not.toContain('答复')
    expect(chatIssueStatus(autoWaitWithQuestion)).toBe('等待 CI')
    expect(turnOf({ issue_id: '42' }, autoWaitWithQuestion).label).toBe('受阻')
    expect(needsUserTurn(autoWaitWithQuestion)).toBe(false)
    expect(openPriority(autoWaitWithQuestion)).toBe(3)
    expect(openPriority(liveLeadQuestion)).toBe(0)
  })

  it('keeps a real Lead question on a running desk replyable everywhere', () => {
    expect(todoKinds(liveLeadQuestion)).toEqual(['ask'])
    expect(itemStatusLabel(liveLeadQuestion)).toBe('等待你答复')
    expect(stallLine(liveLeadQuestion)).toContain('等待你的答复')
    expect(chatIssueStatus(liveLeadQuestion)).toBe('等待你答复')
    expect(turnOf({ issue_id: '42' }, liveLeadQuestion).label).toBe('等待你答复')
    expect(needsUserTurn(liveLeadQuestion)).toBe(true)
    expect(issueNotice(liveLeadQuestion)?.title).toBe('等待事项待核对')
  })

  it('reaches the reply entry from a running Lead question todo', async () => {
    const item = makeItem({ issue: { id: '47', title: 'Lead 提问工单', body: '' }, status: 'running', question_id: 'q-live' })
    const conv = makeConv({ id: 'c47', project: 'demo', issue_id: '47', messages: [] })
    mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [item] }),
      extra: (url) => {
        if (url.pathname === '/api/conversations/c47') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const row = await screen.findByTestId('todo-row-demo-47')
    expect(within(row).getByTestId('todo-kind-ask')).toHaveTextContent('待答复')
    await user.click(row)
    // The entry lands on the ticket's conversation, where the same reply
    // entry lives; the status shown there matches the todo page.
    const todo = await screen.findByTestId('conv-todo-47')
    expect(todo).toBeVisible()
    expect(within(todo).getByText('等待你答复')).toBeVisible()
    // #1145: the source-less legacy entry also auto-opens its ticket detail
    // with its own reply box; the todos rail's entry is the one under test.
    expect(within(todo).getByTestId('todo-reply')).toBeVisible()
  })
  it('routes a hold-identity handback under 待确认 to the detail with recovery, no reply box', async () => {
    const item = makeItem({
      issue: { id: '48', title: '待确认工单', body: '' },
      status: 'needs_input',
      question_id: 'hold-48',
      result: { kind: 'needs_input', wait_id: 'hold-48' },
    })
    mockApi({
      conversations: [],
      items: () => jsonResponse({ items: [item] }),
      extra: (url) => {
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await user.click(screen.getByTestId('todo-tab-confirm'))
    const row = await screen.findByTestId('todo-row-demo-48')
    expect(within(row).getByTestId('todo-kind-confirm')).toHaveTextContent('待确认')
    expect(within(row).getByTestId('todo-action')).toHaveTextContent('查看确认')
    await user.click(row)
    // The standalone detail agrees: a human decision to confirm, with the
    // existing recovery entry — and no reply box for a fabricated question.
    expect(await screen.findByTestId('ticket-detail-status')).toHaveTextContent('待人工确认')
    expect(screen.queryByTestId('ticket-detail-question')).toBeNull()
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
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
    // (#1145: other surfaces on the page may hold their own alerts.)
    const alert = (await screen.findAllByRole('alert')).find((a) => a.textContent?.includes('结果未确认'))
    expect(alert).toBeTruthy()
    expect(alert!).toHaveTextContent('服务暂时不可用')
    expect(alert!).toHaveTextContent('结果未确认')
    expect(alert!).not.toHaveTextContent('secret runner diagnostics')
    expect(screen.getByRole('button', { name: '恢复工单' })).toBeDisabled()
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    expect(await screen.findByTestId('todo-row-demo-42')).toBeVisible()

    // Acknowledge the unconfirmed outcome before retrying the same action.
    await user.click(screen.getByTestId('todo-row-demo-42'))
    await user.click(await screen.findByRole('button', { name: '已核对，允许新操作' }))
    resumeFails = false
    await user.click(await screen.findByRole('button', { name: '恢复工单' }))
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

describe('#1006 remaining acceptance gaps', () => {
  it('treats no_changes as human confirmation and preserves 无需改动 as the reason', () => {
    const item = makeItem({
      status: 'needs_input',
      result: { kind: 'no_changes', detail: '当前实现已满足验收条件' },
    })
    expect(todoKinds(item)).toEqual(['confirm'])
    expect(todoSummary(item, 'confirm')).toBe('当前实现已满足验收条件')
    expect(itemStatusLabel(item)).toBe('待确认')
    expect(turnOf({ issue_id: '42' }, item).label).toBe('待人工确认')
    expect(chatIssueStatus(item)).toBe('待人工确认')
    const notice = issueNotice(item)
    expect(notice?.title).toBe('待人工确认')
    expect(notice?.detail).toContain('无需改动')
    expect(notice?.detail).toContain('当前实现已满足验收条件')
    // Without a detail, the preserved reason is still explicit.
    const bare = issueNotice(makeItem({ status: 'needs_input', result: { kind: 'no_changes' } }))
    expect(bare?.title).toBe('待人工确认')
    expect(bare?.detail).toBe('无需改动')
  })

  it('treats a dependency wait like an automatic wait without dropping an independent proposal', () => {
    const dep = makeItem({ status: 'blocked', waiting_for: ['demo#7'], detail: '等待依赖 demo#7' })
    expect(todoKinds(dep)).toEqual([])
    expect(blockedKind(dep)).toBe('dependency')
    expect(itemStatusLabel(dep)).toBe('等待依赖')
    expect(stallLine(dep)).toBe('等待 #7')
    expect(chatIssueStatus(dep)).toBe('等待依赖')
    expect(turnOf({ issue_id: '42' }, dep).label).toBe('受阻')
    expect(needsUserTurn(dep)).toBe(false)
    expect(openPriority(dep)).toBe(3)

    // An incidental question_id/result on a dependency wait is not an ask.
    const depWithQuestion = makeItem({
      status: 'blocked',
      waiting_for: ['demo#7'],
      question_id: 'stale-q',
      result: { kind: 'needs_input', question: '不应该出现的问题', wait_id: 'stale-q' },
    })
    expect(todoKinds(depWithQuestion)).toEqual([])
    expect(blockedKind(depWithQuestion)).toBe('dependency')
    expect(itemStatusLabel(depWithQuestion)).toBe('等待依赖')
    expect(stallLine(depWithQuestion)).toBe('等待 #7')
    expect(chatIssueStatus(depWithQuestion)).toBe('等待依赖')
    expect(needsUserTurn(depWithQuestion)).toBe(false)
    expect(openPriority(depWithQuestion)).toBe(3)
    expect(replyWaitId(depWithQuestion)).toBe('')

    // The Server can project an open body proposal alongside a blocked
    // dependency wait: that independent human action stays a valid todo.
    const depWithProposal = makeItem({
      status: 'blocked',
      waiting_for: ['demo#7'],
      proposal: { title: '修正正文', body: '新正文', reason: '修正', digest: 'd0', id: 'p1' },
    })
    expect(todoKinds(depWithProposal)).toEqual(['proposal'])
    expect(blockedKind(depWithProposal)).toBe('dependency')
    expect(itemStatusLabel(depWithProposal)).toBe('等待依赖')
    expect(stallLine(depWithProposal)).toBe('等待 #7')
    expect(needsUserTurn(depWithProposal)).toBe(false)
  })

  it('binds a reply only to a confirmed question wait, never a hold or stale id', () => {
    expect(replyWaitId(makeItem({
      status: 'needs_input',
      result: { kind: 'needs_input', question: '登录失败后跳转哪里？', wait_id: 'ask-1' },
    }))).toBe('ask-1')
    // Real Server handback has no top-level question_id; question_id alone
    // on a needs_input hold is not a reply binding.
    expect(replyWaitId(makeItem({ status: 'needs_input', question_id: 'hold-1' }))).toBe('')
    expect(replyWaitId(makeItem({
      status: 'needs_input', question_id: 'hold-2', result: { kind: 'needs_input', question: '有正文吗？' },
    }))).toBe('')
    expect(replyWaitId(makeItem({
      status: 'needs_input',
      question_id: 'stale',
      result: { kind: 'failed', question: '不应出现', wait_id: 'stale' },
    }))).toBe('')
    expect(replyWaitId(makeItem({ status: 'running', question_id: 'q-live' }))).toBe('q-live')
    expect(replyWaitId(makeItem({ status: 'running', question_id: 'q-live', result: { kind: 'needs_input', question: '继续吗？', wait_id: 'q-live' } }))).toBe('q-live')
    expect(replyWaitId(makeItem({ status: 'blocked', wait_kind: 'checks', question_id: 'stale' }))).toBe('')
  })

  it('prefers the verified structured question and falls back to Discussion identity-bound text for a live running question', () => {
    const live = makeItem({ status: 'running', question_id: 'q1' })
    expect(currentQuestionText(live, [
      { at: '', role: 'lead', text: '绑定到当前问题的文本', request_id: 'q1' },
    ])).toBe('绑定到当前问题的文本')
    expect(currentQuestionText(live)).toBe('')
    expect(currentQuestionText(makeItem({ status: 'running', question_id: 'q1', detail: 'Discussion 身份绑定的正文' })))
      .toBe('Discussion 身份绑定的正文')
    expect(currentQuestionText(live, [
      { at: '', role: 'lead', text: '旧问题', request_id: 'q0' },
    ])).toBe('')
    const structured = makeItem({
      status: 'running',
      question_id: 'q1',
      result: { kind: 'needs_input', question: '结构化确认的问题', wait_id: 'q1' },
    })
    expect(currentQuestionText(structured, [
      { at: '', role: 'lead', text: '消息文本', request_id: 'q1' },
    ])).toBe('结构化确认的问题')
    // A stale structured question for another wait never stands in for the live one.
    const stale = makeItem({
      status: 'running',
      question_id: 'q2',
      result: { kind: 'needs_input', question: '旧结构化问题', wait_id: 'q1' },
    })
    expect(currentQuestionText(stale, [
      { at: '', role: 'lead', text: '当前问题文本', request_id: 'q2' },
    ])).toBe('当前问题文本')
    // Unbound free-form detail never invents a question for a handback.
    expect(currentQuestionText(makeItem({ status: 'needs_input', question_id: 'hold', detail: '普通说明' }))).toBe('')
    // The live detail notice follows the same verified source and keeps the
    // fallback when no identity-bound text exists.
    expect(issueNotice(live, [
      { at: '', role: 'lead', text: 'Discussion 当前问题', request_id: 'q1' },
    ])).toMatchObject({ question: 'Discussion 当前问题', title: 'Lead 有问题需要答复' })
    expect(issueNotice(live)?.title).toBe('等待事项待核对')
  })

  it('enables and binds the free-text reply for a real needs_input handback without top-level question_id', async () => {
    const item = makeItem({
      issue: { id: '50', title: '登录跳转确认', body: '' },
      status: 'needs_input',
      // Real Server shape: displayItem sets QuestionID only for a running
      // lease; the verified handback question rides on Result{Kind,Question,WaitID}.
      result: { kind: 'needs_input', question: '登录失败后应跳转哪里？', wait_id: 'ask-real-1', detail: '请确认跳转地址' },
    })
    const { actions } = mockApi({
      conversations: [],
      items: () => jsonResponse({ items: [item] }),
      extra: (url) => {
        if (url.pathname === '/api/issues/discussion') {
          return jsonResponse({ project: 'demo', issue_id: '50', item, messages: [] })
        }
        if (url.pathname === '/api/logs') return jsonResponse({ events: [] })
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const row = await screen.findByTestId('todo-row-demo-50')
    expect(within(row).getByTestId('todo-kind-ask')).toHaveTextContent('待答复')
    await user.click(row)

    const detail = screen.getByTestId('ticket-detail')
    const section = await within(detail).findByTestId('ticket-detail-question')
    expect(section).toHaveTextContent('登录失败后应跳转哪里？')
    expect(within(detail).getByTestId('todo-reply')).toBeVisible()
    await user.type(within(detail).getByLabelText('答复内容'), '返回登录页')
    await user.click(within(detail).getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({
      project: 'demo',
      issue: '50',
      action: 'reply',
      text: '返回登录页',
      expected_status: 'needs_input',
      expected_wait_id: 'ask-real-1',
    })
    expect(actions[0]).not.toHaveProperty('question_id')
  })

  it('shows the enabled reply for the real handback shape in the conversation todos', async () => {
    const item = makeItem({
      issue: { id: '51', title: '部署区域确认', body: '' },
      status: 'needs_input',
      result: { kind: 'needs_input', question: '采用哪个部署区域？', wait_id: 'ask-real-2', detail: '请确认部署区域' },
    })
    const conv = makeConv({ id: 'c51', project: 'demo', issue_id: '51', messages: [] })
    const { actions } = mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [item] }),
      extra: (url) => {
        if (url.pathname === '/api/conversations/c51') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        if (url.pathname === '/api/logs/collaboration') {
          return jsonResponse({ project: 'demo', issue: '51', members: [], review: { rounds: [], ready: false } })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-51'))

    const todo = await screen.findByTestId('conv-todo-51')
    expect(todo).toHaveTextContent('采用哪个部署区域？')
    expect(within(todo).getByTestId('todo-reply')).toBeVisible()
    await user.type(within(todo).getByLabelText('答复内容'), '华东')
    await user.click(within(todo).getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({
      project: 'demo',
      issue: '51',
      action: 'reply',
      text: '华东',
      expected_status: 'needs_input',
      expected_wait_id: 'ask-real-2',
    })
    expect(actions[0]).not.toHaveProperty('question_id')
  })

  it('shows the live running question text from Discussion with options, keeping the fallback when unbound', async () => {
    const live = makeItem({
      issue: { id: '52', title: '选择发布区域', body: '' },
      status: 'running',
      question_id: 'q-live-52',
    })
    const messages = [
      { id: 'm1', at: '2026-01-01T01:00:00Z', role: 'lead', text: '请选择发布区域', request_id: 'q-live-52', options: ['华东', '华北'] },
    ]
    mockApi({
      conversations: [],
      items: () => jsonResponse({ items: [live] }),
      extra: (url) => {
        if (url.pathname === '/api/issues/discussion') {
          return jsonResponse({ project: 'demo', issue_id: '52', item: live, messages })
        }
        if (url.pathname === '/api/logs') return jsonResponse({ events: [] })
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-52'))

    const detail = screen.getByTestId('ticket-detail')
    const section = await within(detail).findByTestId('ticket-detail-question')
    expect(section).toHaveTextContent('请选择发布区域')
    expect(section).not.toHaveTextContent('问题内容未随工单详情返回')
    expect(within(detail).getByTestId('ticket-detail-team-questions')).toHaveTextContent('华东 / 华北')
    expect(within(detail).getByTestId('todo-reply')).toBeVisible()
  })

  it('keeps the live running question fallback when Discussion has no identity-bound text', async () => {
    const live = makeItem({
      issue: { id: '53', title: '未返回文本', body: '' },
      status: 'running',
      question_id: 'q-live-53',
    })
    const messages = [
      { id: 'm2', at: '2026-01-01T01:00:00Z', role: 'lead', text: '别的问题', request_id: 'q-old' },
    ]
    mockApi({
      conversations: [],
      items: () => jsonResponse({ items: [live] }),
      extra: (url) => {
        if (url.pathname === '/api/issues/discussion') {
          return jsonResponse({ project: 'demo', issue_id: '53', item: live, messages })
        }
        if (url.pathname === '/api/logs') return jsonResponse({ events: [] })
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-53'))

    const detail = screen.getByTestId('ticket-detail')
    const section = await within(detail).findByTestId('ticket-detail-question')
    expect(section).toHaveTextContent('问题内容未随工单详情返回')
    expect(section).not.toHaveTextContent('别的问题')
    expect(within(detail).getByTestId('todo-reply')).toBeVisible()
  })

  it('keeps the same-ticket proposal todo after recovering its failed result', async () => {
    const proposal = { title: '修正提示', body: '新正文', reason: '修正', digest: 'd0', id: 'p55' }
    let item = makeItem({
      issue: { id: '55', title: '异常与提案工单', body: '' },
      status: 'needs_input',
      result: { kind: 'failed', detail: '独立审查超时', wait_id: 'hold-55' },
      proposal,
    })
    const conv = makeConv({ id: 'c55', project: 'demo', issue_id: '55', messages: [] })
    const { actions } = mockApi({
      conversations: [conv],
      items: () => jsonResponse({ items: [item] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/conversations/c55') return jsonResponse(conv)
        if (url.pathname === '/api/issues/discussion') return jsonResponse(discussionOf(item))
        if (url.pathname === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          if (body.action === 'resume') {
            item = makeItem({ issue: { id: '55', title: '异常与提案工单', body: '' }, status: 'running', proposal })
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
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const row = await screen.findByTestId('todo-row-demo-55')
    expect(within(row).getByTestId('todo-kind-failed')).toHaveTextContent('执行异常')
    expect(within(row).getByTestId('todo-kind-proposal')).toHaveTextContent('正文提案')

    await user.click(row)
    await user.click(await screen.findByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '恢复' }))
    await waitFor(() => expect(actions).toHaveLength(1))
    expect(actions[0]).toMatchObject({ project: 'demo', issue: '55', action: 'resume', expected_status: 'needs_input' })

    // The recovered failure clears, while the same ticket's independent
    // proposal remains a valid todo and the sidebar keeps counting it.
    await waitFor(() => expect(todoBadge()).toBe('1'))
    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const remaining = await screen.findByTestId('todo-row-demo-55')
    expect(within(remaining).getByTestId('todo-kind-proposal')).toHaveTextContent('正文提案')
    expect(within(remaining).queryByTestId('todo-kind-failed')).toBeNull()
    expect(screen.getByTestId('todo-count-failed')).toHaveTextContent('0')
    expect(screen.getByTestId('todo-count-proposal')).toHaveTextContent('1')
    // Proposal navigation still lands on the body decision tab.
    await user.click(remaining)
    expect(await screen.findByTestId('decision-proposal')).toBeVisible()
  })

  it('keeps an independent body proposal during a claim wait without turning the wait into a manual item', () => {
    const proposal = { title: '修正验收说明', body: '提案首行\n提案第二行', reason: '补充验收', digest: 'd0', id: 'p-claim' }
    const claimWait = makeItem({
      status: 'blocked',
      wait_kind: 'claim',
      detail: '外部服务暂时不可用，已自动退避（第 1 次）；到期重试：读取失败',
      wait_next: '2026-12-24T05:00:00Z',
      question_id: 'stale-q',
      result: { kind: 'needs_input', question: '旧问题', wait_id: 'stale-q' },
      approval: { reason: '旧标记' },
    })
    expect(todoKinds(claimWait)).toEqual([])
    expect(itemStatusLabel(claimWait)).toBe('等待重试')
    expect(chatIssueStatus(claimWait)).toBe('等待重试')
    expect(turnOf({ issue_id: '42' }, claimWait).label).toBe('受阻')
    expect(needsUserTurn(claimWait)).toBe(false)
    expect(openPriority(claimWait)).toBe(3)
    expect(replyWaitId(claimWait)).toBe('')
    expect(stallLine(claimWait)).toContain('外部服务暂时不可用')
    expect(issueNotice(claimWait)?.title).toBe('等待重试')

    // The Server projects an open body proposal alongside the claim wait;
    // it stays the one manual action, while the ordinary wait copy is
    // unchanged (status, stall line and conversation phase still say wait).
    const withProposal = makeItem({
      status: 'blocked',
      wait_kind: 'claim',
      detail: claimWait.detail,
      wait_next: '2026-12-24T05:00:00Z',
      proposal,
    })
    expect(todoKinds(withProposal)).toEqual(['proposal'])
    expect(itemStatusLabel(withProposal)).toBe(itemStatusLabel(claimWait))
    expect(stallLine(withProposal)).toBe(stallLine(claimWait))
    expect(chatIssueStatus(withProposal)).toBe(chatIssueStatus(claimWait))
    expect(turnOf({ issue_id: '42' }, withProposal)).toEqual(turnOf({ issue_id: '42' }, claimWait))
    expect(needsUserTurn(withProposal)).toBe(false)
    expect(openPriority(withProposal)).toBe(openPriority(claimWait))
    expect(replyWaitId(withProposal)).toBe('')

    // Terminal and queue projections still take no human action, proposal or not.
    expect(todoKinds(makeItem({ status: 'queue', proposal }))).toEqual([])
    expect(todoKinds(makeItem({ status: 'closed', proposal }))).toEqual([])
    expect(todoKinds(makeItem({ status: 'cancelled', proposal }))).toEqual([])
    expect(todoKinds(makeItem({
      status: 'blocked',
      wait_kind: 'claim',
      proposal,
      issue: { id: '42', title: '已关闭', body: '', closed: true },
    }))).toEqual([])
  })

  it('shows a claim-wait proposal under 全部 and 正文提案, counts it once, and opens the decision entry', async () => {
    const proposal = { title: '修正验收说明', body: '提案首行\n提案第二行', reason: '补充验收', digest: 'd0', id: 'p-claim' }
    const claimProposal = makeItem({
      project: 'demo',
      issue: { id: '60', title: '领取失败待决提案', body: '现行正文' },
      status: 'blocked',
      wait_kind: 'claim',
      detail: '外部服务暂时不可用，已自动退避（第 1 次）；到期重试：读取失败',
      wait_next: '2026-12-24T05:00:00Z',
      proposal,
    })
    const claimWaitAlone = makeItem({
      project: 'demo',
      issue: { id: '61', title: '仅自动等待', body: '' },
      status: 'blocked',
      wait_kind: 'claim',
      detail: '外部服务暂时不可用，已自动退避（第 1 次）；到期重试：读取失败',
      wait_next: '2026-12-24T05:00:00Z',
      question_id: 'stale-61',
      result: { kind: 'needs_input', question: '旧问题', wait_id: 'stale-61' },
    })
    const bodies: Record<string, unknown>[] = []
    mockApi({
      conversations: [],
      items: () => jsonResponse({ items: [claimProposal, claimWaitAlone] }),
      extra: (url, _path, init) => {
        if (url.pathname === '/api/issues/discussion') {
          const issue = url.searchParams.get('issue')
          return jsonResponse(discussionOf(issue === '61' ? claimWaitAlone : claimProposal))
        }
        if (url.pathname === '/api/issues/body') {
          bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
          return jsonResponse({ ok: true })
        }
        return undefined
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    await waitFor(() => expect(todoBadge()).toBe('1'))
    expect(todoBadge()).toBe('1')

    await user.click(sidebar().getByRole('button', { name: /^待我处理/ }))
    const row = await screen.findByTestId('todo-row-demo-60')
    expect(row).toBeVisible()
    expect(within(row).getByTestId('todo-kind-proposal')).toHaveTextContent('正文提案')
    expect(within(row).getByTestId('todo-action')).toHaveTextContent('核对正文')
    expect(within(row).getByTestId('todo-summary')).toHaveTextContent('修正验收说明 · 提案首行')
    expect(screen.getByTestId('todo-count-all')).toHaveTextContent('1')
    expect(screen.getByTestId('todo-count-proposal')).toHaveTextContent('1')
    expect(screen.queryByTestId('todo-row-demo-61')).toBeNull()

    await user.click(screen.getByTestId('todo-tab-proposal'))
    expect(screen.getByTestId('todo-row-demo-60')).toBeVisible()
    expect(screen.getAllByTestId(/^todo-row-/)).toHaveLength(1)
    expect(screen.getByTestId('todo-count-proposal')).toHaveTextContent('1')
    expect(screen.queryByTestId('todo-row-demo-61')).toBeNull()
    expect(todoBadge()).toBe('1')

    await user.click(screen.getByTestId('todo-row-demo-60'))
    const bodyTab = await screen.findByRole('tab', { name: '工单正文' })
    await waitFor(() => expect(bodyTab).toHaveAttribute('aria-selected', 'true'))
    const decision = await screen.findByTestId('decision-proposal')
    expect(decision).toHaveTextContent('修正验收说明')
    expect(decision).toHaveTextContent('提案首行')
    const adopt = within(decision).getByRole('button', { name: '采纳修改' })
    const reject = within(decision).getByRole('button', { name: '拒绝修改' })
    expect(adopt).toBeEnabled()
    expect(reject).toBeEnabled()
    await user.click(adopt)
    await waitFor(() => expect(bodies).toHaveLength(1))
    expect(bodies[0]).toMatchObject({ project: 'demo', issue: '60', accept: true, digest: 'p-claim' })
  })
})

it('uses verified questions and recovery facts even when their text is identical', () => {
  for (const detail of ['需要答复，继续执行吗？', '网络超时', 'A 或 B']) {
    const failed = makeItem({ status: 'needs_input', detail, result: { kind: 'failed', detail } })
    const asked = makeItem({ status: 'needs_input', detail, result: { kind: 'needs_input', detail, question: detail, wait_id: 'q' } })
    const checking = makeItem({ status: 'blocked', detail, wait_kind: 'publish' })
    expect(todoKinds(failed)).toEqual(['failed'])
    expect(replyWaitId(failed)).toBe('')
    expect(todoKinds(asked)).toEqual(['ask'])
    expect(replyWaitId(asked)).toBe('q')
    expect(todoKinds(checking)).toEqual([])
    expect(replyWaitId(checking)).toBe('')
  }
})
