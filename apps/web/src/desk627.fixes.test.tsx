import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import ChatPane from './components/ChatPane'
import { openFixtureButton, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import { convTitle } from './lib/derive'
import { newClientRef } from './lib/attachments'
import { apiGet } from './api/client'
import type { Item } from './api/types'

// Regression coverage for the #627 desk fixes: #727 (a reply without
// attachments never triggers an empty files-only talk),
// #730 (approve errors stay scoped to conversation/issue/head, conflicts
// survive entry remounts), #729 (one request identity across unknown
// outcomes; 409 refreshes the ticket with a redacted prompt and keeps the
// original intent until an explicit reset) and #731 (the summary splitter
// must not depend on regex lookbehind).

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

function collaborationResponse(issue = '42') {
  return { project: 'demo', issue, members: [], review: { rounds: [], ready: false } }
}

// itemsRef lets tests mutate the desk state the polls observe.
function stubWorkspace(
  items: Item[],
  actions: (path: string, init?: RequestInit) => Response | Promise<Response>,
  conversation = makeConv({ id: 'c1', issue_id: '42' }),
) {
  const convs = [conversation]
  return vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: convs })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items })
    if (path.includes(conversation.id)) return jsonResponse(conversation)
    if (path.startsWith('/api/issues/discussion')) return jsonResponse(conversation)
    if (path.startsWith('/api/logs/collaboration')) {
      const issue = new URLSearchParams(path.split('?')[1]).get('issue') ?? '42'
      return jsonResponse(collaborationResponse(issue))
    }
    return await actions(path, init)
  })
}

function writePaths(fetchMock: ReturnType<typeof vi.fn>) {
  return fetchMock.mock.calls
    .map(([p]) => p)
    .filter((p) => p === '/api/conversations/talk' || p === '/api/actions')
}

// ---- #727: a plain reply must not fire an empty upload ----

describe('#727 waiting reply attachment scope', () => {
  it('submits only the reply action when no file is attached', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    const fetchMock = stubWorkspace([item], (path) => {
      expect(path).toBe('/api/actions')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '答复：选 A 方案')
    expect(screen.queryByRole('button', { name: '添加引用' })).not.toBeInTheDocument()
    // #950/#953: answering the shown question is the explicit 「答复问题」
    // gesture; the plain send would go to the conversation instead.
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => {
      const call = fetchMock.mock.calls.find(([p]) => p === '/api/actions')
      expect(call).toBeTruthy()
      expect(JSON.parse(String(call![1]?.body))).toMatchObject({
        project: 'demo',
        issue: '42',
        action: 'reply',
        text: '答复：选 A 方案',
        expected_status: 'needs_input',
      })
    })
    // Exactly one valid write: no empty files-only talk went out first.
    expect(writePaths(fetchMock)).toEqual(['/api/actions'])
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('keeps historical references visible without including them in a new attachment send', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    const conv = makeConv({
      id: 'c1', issue_id: '42', messages: [{
        at: '2025-01-01T00:00:00Z', role: 'user', text: '旧材料',
        attachments: [{ name: 'historical.txt', ref: 'https://example.com/historical.txt' }],
      }],
    })
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      return jsonResponse({ ok: true })
    }, conv)
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    expect(await screen.findByRole('link', { name: 'https://example.com/historical.txt' }))
      .toHaveAttribute('href', 'https://example.com/historical.txt')
    await user.type(input, '答复：按新材料改')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['new'], 'new.txt'))
    // #1145: the standalone ticket page sends the typed comment on the
    // exact (project, issue) ticket channel with the new file only; the
    // explicit answer gesture remains separate.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk'])
    const form = fetchMock.mock.calls.find(([path]) => path === '/api/conversations/talk')![1]?.body as FormData
    expect((form.get('files') as File).name).toBe('new.txt')
    const payload = JSON.parse(String(form.get('payload')))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '答复：按新材料改' })
    expect(payload).not.toHaveProperty('conversation_id')
    expect(payload).not.toHaveProperty('expected_wait_id')
    // The typed reply reaches the ticket only through the explicit gesture.
    await user.type(screen.getByLabelText('需求讨论输入框'), '答复：按新材料改')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk', '/api/actions']))
    expect(JSON.parse(String(fetchMock.mock.calls.find(([path]) => path === '/api/actions')![1]?.body))).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '答复：按新材料改',
      expected_status: 'needs_input',
    })
  })
})

// ---- #730: approve errors stay scoped; conflicts survive remounts ----

describe('#730/#729 approve scoping and conflicts', () => {
  it('does not show ticket A approve failure after switching to waiting ticket B', async () => {
    const a = makeItem({ project: 'demo', issue: { id: '42', title: '登录页记住我', body: '' }, status: 'approval', pr: { id: 'p1', branch: 'b', head: 'aaa111', base: 'base' } })
    const b = makeItem({ project: 'demo', issue: { id: '43', title: '导出按钮', body: '' }, status: 'approval', pr: { id: 'p2', branch: 'b', head: 'bbb222', base: 'base' } })
    const convA = makeConv({ id: 'ca', issue_id: '42', project: 'demo' })
    const convB = makeConv({ id: 'cb', issue_id: '43', project: 'demo' })
    const fetchMock = vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [convA, convB] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [a, b] })
      if (path.includes('/api/conversations/ca')) return jsonResponse(convA)
      if (path.includes('/api/conversations/cb')) return jsonResponse(convB)
      if (path.startsWith('/api/issues/discussion?project=demo&issue=42')) return jsonResponse(convA)
      if (path.startsWith('/api/issues/discussion?project=demo&issue=43')) return jsonResponse(convB)
      if (path.startsWith('/api/logs/collaboration')) {
        const issue = new URLSearchParams(path.split('?')[1]).get('issue') ?? ''
        return jsonResponse(collaborationResponse(issue))
      }
      if (path === '/api/actions') return new Response('{"error":"forbidden"}', { status: 403, headers: { 'Content-Type': 'application/json' } })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findByTestId('delivery-approval-card')
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0])
    expect(await screen.findByRole('alert')).toHaveTextContent('没有执行此操作的权限')
    // Switch to ticket B: A's failure must not render anywhere in B's view.
    // #1145: switch by naming the exact project+issue again.
    cleanup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '43', nonce: 2 }} />)
    await vi.waitFor(() => expect(screen.getByTestId('canvas-delivery')).toHaveTextContent('bbb222'))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.queryByTestId('desk-notice')).not.toBeInTheDocument()
    // B can still be operated normally.
    const bButtons = await screen.findAllByRole('button', { name: '批准交付' })
    expect(bButtons.length).toBeGreaterThan(0)
    for (const btn of bButtons) expect(btn).toBeEnabled()
  })

  it.each([500, 409])('isolates late %i and binds approvals to the issue even with identical heads', async (status) => {
    const a = makeItem({ project: 'demo', issue: { id: '42', title: '登录页记住我', body: '' }, status: 'approval', pr: { id: 'p1', branch: 'b', head: 'aaa111', base: 'base' } })
    const b = makeItem({ project: 'demo', issue: { id: '43', title: '导出按钮', body: '' }, status: 'approval', pr: { id: 'p2', branch: 'b', head: 'aaa111', base: 'base' } })
    const convA = makeConv({ id: 'ca', issue_id: '42', project: 'demo' })
    const convB = makeConv({ id: 'cb', issue_id: '43', project: 'demo' })
    const writes: { issue: string; request_id: string }[] = []
    let release!: (r: Response) => void
    const gate = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [convA, convB] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [a, b] })
        if (path.includes('/api/conversations/ca')) return jsonResponse(convA)
        if (path.includes('/api/conversations/cb')) return jsonResponse(convB)
        if (path.startsWith('/api/issues/discussion?project=demo&issue=42')) return jsonResponse(convA)
        if (path.startsWith('/api/issues/discussion?project=demo&issue=43')) return jsonResponse(convB)
        if (path.startsWith('/api/logs/collaboration')) {
          const issue = new URLSearchParams(path.split('?')[1]).get('issue') ?? ''
          return jsonResponse(collaborationResponse(issue))
        }
        if (path === '/api/actions') {
          writes.push(JSON.parse(String(init?.body)))
          return writes.length === 1 ? await gate : new Response('', { status: 403 })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0]) // held in flight
    // Switch to B while A's approve is still pending.
    // #1145: switch by naming the exact project+issue again.
    cleanup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '43', nonce: 2 }} />)
    await vi.waitFor(() => expect(screen.getByTestId('canvas-delivery')).toHaveTextContent('Issue #43'))
    // A's failure arrives late: it must not pollute B's view.
    await act(async () => { release(new Response('', { status })) })
    await vi.waitFor(() => expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeEnabled())
    await vi.waitFor(() => expect(screen.queryByTestId('desk-notice')).not.toBeInTheDocument())
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    const bButtons = await screen.findAllByRole('button', { name: '批准交付' })
    for (const btn of bButtons) expect(btn).toBeEnabled()
    await user.click(bButtons[0])
    expect(await screen.findByRole('alert')).toHaveTextContent('没有执行此操作的权限')
    expect(writes.map(w => w.issue)).toEqual(['42', '43'])
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
  })

  it('left and right approve entries retry the same request identity', async () => {
    const open = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: 'abc123def456', base: 'base' } })
    const items = [open]
    let dropped = true
    const fetchMock = stubWorkspace(items, (path, init) => {
      expect(path).toBe('/api/actions')
      if (dropped) {
        dropped = false
        throw new TypeError('Failed to fetch')
      }
      // The retry lands: the desk closes server-side and the refresh that
      // follows drops the stale approve entries.
      if (JSON.parse(String(init?.body)).action === 'approve') items[0] = { ...items[0], status: 'closed' }
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0]) // left entry: response lost
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    // Retry from the RIGHT entry: same head, same request id.
    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(retry[retry.length - 1])
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(2))
    const bodies = fetchMock.mock.calls
      .filter(([p]) => p === '/api/actions')
      .map(([, init]) => JSON.parse(String(init?.body)))
    expect(bodies[0]).toMatchObject({ action: 'approve', head: 'abc123def456', expected_status: 'approval' })
    expect(bodies[0].request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(bodies[1].head).toBe(bodies[0].head)
    expect(bodies[1].request_id).toBe(bodies[0].request_id)
    await vi.waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
  })

  it('on 409 keeps the original id, refreshes with a NEW items read, and the conflict notice survives a head change', async () => {
    const head1 = 'abc123def456'
    const head2 = 'def456abc123'
    const open = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: head1, base: 'base' } })
    const moved = { ...open, pr: { ...open.pr, head: head2 } }
    const items = [open]
    let conflictSeen = false
    const fetchMock = stubWorkspace(items, (path) => {
      expect(path).toBe('/api/actions')
      if (!conflictSeen) {
        conflictSeen = true
        // The refresh that follows the conflict delivers the moved head.
        items[0] = moved
        return new Response('{"error":"head moved /srv/internal"}', { status: 409, headers: { 'Content-Type': 'application/json' } })
      }
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const canvasCard = await screen.findByTestId('canvas-delivery')
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    const itemsBefore = fetchMock.mock.calls.filter(([p]) => String(p).includes('/api/items')).length
    await user.click(buttons[buttons.length - 1])
    // Redacted conflict prompt appears; the raw body never does. A NEW
    // /api/items read is issued by the conflict refresh.
    const notice = await screen.findByTestId('desk-notice')
    expect(notice).toHaveTextContent('状态冲突，请核对最新工单')
    expect(notice.textContent).not.toContain('/srv/internal')
    await vi.waitFor(() => {
      expect(fetchMock.mock.calls.filter(([p]) => String(p).includes('/api/items')).length).toBeGreaterThan(itemsBefore)
    })
    // The refresh delivered the moved head; the notice must STILL be
    // visible (not attached to the unmounted old entry) and the new
    // candidate entry is operable.
    await vi.waitFor(() => expect(canvasCard).toHaveTextContent(head2))
    expect(screen.getByTestId('desk-notice')).toHaveTextContent('状态冲突，请核对最新工单')
    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    for (const btn of retry) expect(btn).toBeEnabled()
    // Retrying on the NEW head sends a fresh request id bound to head2
    // (the server reconciles; nothing was blindly replayed).
    await user.click(retry[retry.length - 1])
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(2))
    const bodies = fetchMock.mock.calls
      .filter(([p]) => p === '/api/actions')
      .map(([, init]) => JSON.parse(String(init?.body)))
    expect(bodies[0].head).toBe(head1)
    expect(bodies[0].request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(bodies[1]).toMatchObject({ action: 'approve', head: head2 })
    expect(bodies[1].request_id).not.toBe(bodies[0].request_id)
  })

  it('clears a stale non-conflict approve error when the candidate head changes on the same ticket', async () => {
    const head1 = 'aaa111'
    const head2 = 'bbb222'
    const open = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: head1, base: 'base' } })
    const moved = { ...open, pr: { ...open.pr, head: head2 } }
    const items = [open]
    const fetchMock = stubWorkspace(items, (_path, init) => {
      if (JSON.parse(String(init?.body)).action === 'pause') {
        items[0] = moved
        return jsonResponse({ ok: true })
      }
      return new Response('{"error":"forbidden"}', { status: 403, headers: { 'Content-Type': 'application/json' } })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    expect(await screen.findByRole('alert')).toHaveTextContent('没有执行此操作的权限')
    // The candidate advances server-side; the next poll delivers the new
    // head and the old 403 must not pollute it.
    items[0] = moved
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '暂停' }))
    await vi.waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
    // The new candidate is still approvable and binds the new head.
    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(retry[retry.length - 1])
    await vi.waitFor(() => {
      const bodies = fetchMock.mock.calls
        .filter(([p]) => p === '/api/actions')
        .map(([, init]) => JSON.parse(String(init?.body)))
      const last = bodies[bodies.length - 1]
      expect(last).toMatchObject({ action: 'approve', head: head2 })
      expect(last.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    })
  })

  it('keeps the composer and typed input when the conflict refresh itself fails', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    let conflicts = false
    let failReads = false
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const fetchMock = vi.fn(async (path: string) => {
      if (failReads && (path.includes('/api/conversations/c1') || path.startsWith('/api/items?project=demo') || path.endsWith('/api/conversations'))) {
        throw new TypeError('Failed to fetch')
      }
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) return jsonResponse(conv)
      if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaborationResponse())
      if (path === '/api/actions') {
        if (!conflicts) {
          conflicts = true
          failReads = true
        }
        return new Response('{"error":"conflict"}', { status: 409, headers: { 'Content-Type': 'application/json' } })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '答复：选 A 方案')
    // #953: the waiting reply is the explicit 「答复问题」 gesture.
    await user.click(screen.getByTestId('send-answer'))
    // Conflict prompt is visible (the failing refresh may add the corner
    // banner alert too) and the composer (with typed text) survives — the
    // pane is never unmounted.
    const alerts = await screen.findAllByRole('alert')
    expect(alerts.some((a) => a.textContent?.includes('状态冲突，请核对最新工单'))).toBe(true)
    expect(input).toHaveValue('答复：选 A 方案')
    // A 409 drops the answer intent: the ticket moved, the body is never
    // echoed and a fresh explicit gesture is required.
    expect(screen.queryByTestId('intent-pending')).not.toBeInTheDocument()
  })
})

// ---- #729: one request identity across unknown outcomes ----

describe('#729 request identity across unknown outcomes', () => {
  it('reconciles a lost dev talk without duplicate writes; a settled talk makes the next send a fresh operation', async () => {
    const item = makeItem()
    let talkCalls = 0
    const fetchMock = stubWorkspace([item], (path) => {
      expect(path).toBe('/api/conversations/talk')
      talkCalls++
      if (talkCalls === 1) throw new TypeError('Failed to fetch')
      return jsonResponse({ conversation_id: 'c1', reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // The Intake conversation keeps its conversation-addressed talk route.
    render(<Workspace />)
    await user.click(await openFixtureButton(/#42 登录页记住我/))
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '补充边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    // Unknown outcome: the draft stays and the composer is locked for the
    // read-back check; nothing is resent automatically (#729 private talk).
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('补充边界情况')
    expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(1)
    // The read-back finds no journaled copy: the draft is re-offered for
    // editing, and only an explicit user gesture writes again.
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('补充边界情况')
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(1)
    // The explicit resend is a fresh write; a settled talk clears it.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2))
    const secondBody = JSON.parse(String(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1][1]?.body))
    expect(secondBody).toMatchObject({ conversation_id: 'c1', text: '补充边界情况' })
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    // The same text after a settled send is a new operation.
    await user.type(screen.getByLabelText('需求讨论输入框'), '补充边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(3))
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
  })

  it.each([false, true])('reconciles the waiting reply after a poll based on whether the reply was edited (%s)', async (edited) => {
    const waiting = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    const available = makeItem({ status: 'available' })
    const items = [waiting]
    const intervalSpy = vi.spyOn(window, 'setInterval')
    let dropped = true
    const fetchMock = stubWorkspace(items, (path) => {
      if (path === '/api/actions') {
        if (dropped) {
          dropped = false
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      }
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    try {
      // #1145: enter the exact (project, issue) standalone ticket work page.
      render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
      const input = await screen.findByLabelText('需求讨论输入框')
      await user.type(input, '答复：选 A 方案')
      // The waiting reply is the explicit gesture; the public write keeps
      // its #729 request identity.
      await user.click(screen.getByTestId('send-answer'))
      expect(await screen.findByRole('alert')).toHaveTextContent('答复结果未确认')
      const firstBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/actions')![1]?.body))
      expect(firstBody).toMatchObject({ action: 'reply', expected_status: 'needs_input' })
      expect(firstBody.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
      // A real background poll moves the desk to available.
      items[0] = available
      const tick = intervalSpy.mock.calls.filter(([, ms]) => ms === 30000).pop()?.[0]
      if (typeof tick !== 'function') throw new Error('Missing 30-second polling callback')
      await act(async () => {
        tick()
      })
      await vi.waitFor(() => expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument())
      if (edited) {
        // An edited reply is a new message: the old identity is dropped and
        // the text goes to the conversation as a plain talk.
        await user.type(input, '，改为 B')
        await user.click(screen.getByRole('button', { name: '发送' }))
        await vi.waitFor(() => expect(input).toHaveValue(''))
        expect(writePaths(fetchMock)).toEqual(['/api/actions', '/api/conversations/talk'])
        const body = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body))
        expect(body).toMatchObject({ project: 'demo', issue: '42', text: '答复：选 A 方案，改为 B' })
        expect(body).not.toHaveProperty('conversation_id')
        expect(body.request_id).toBeUndefined()
        return
      }
      // The unedited reply reconciles the ORIGINAL reply (same id, same
      // expected_status) through the reconciliation gesture, never a plain
      // talk beside it. While the retry is in flight the pending banner
      // stays hidden.
      await user.click(screen.getByRole('button', { name: '核对原答复' }))
      expect(screen.queryByTestId('intent-pending')).not.toBeInTheDocument()
      await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(2))
      const bodies = fetchMock.mock.calls
        .filter(([p]) => p === '/api/actions')
        .map(([, init]) => JSON.parse(String(init?.body)))
      expect(bodies[1]).toMatchObject({
        action: 'reply',
        text: '答复：选 A 方案',
        expected_status: 'needs_input',
        request_id: bodies[0].request_id,
        project: 'demo',
        issue: '42',
      })
      expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(0)
      await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    } finally {
      intervalSpy.mockRestore()
    }
  })

  it('reconciles the lost upload without duplicate uploads; the reply text is edited beside it', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    let talkCalls = 0
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') {
        talkCalls++
        if (talkCalls === 1) throw new TypeError('Failed to fetch')
        return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      }
      if (path === '/api/actions') return jsonResponse({ ok: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '按截图改')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'shot.png', { type: 'image/png' }))
    // First send: the upload's receipt is lost mid-stream.
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    // While unresolved the composer is locked; the read-back finds no
    // journal copy, the draft with the pending attachment is re-offered,
    // and only an explicit gesture writes again.
    expect(input).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    expect(screen.getByRole('button', { name: '移除 shot.png' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('按截图改'))
    expect(screen.getByRole('button', { name: '移除 shot.png' })).toBeEnabled()
    // The reply text is edited beside the reconciled draft.
    await user.type(input, '，优先改边栏')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2))
    // The material and its text travel together in the reconciled write.
    const form = fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1][1]?.body as FormData
    expect((form.get('files') as File).name).toBe('shot.png')
    expect(JSON.parse(String(form.get('payload')))).toMatchObject({ project: 'demo', issue: '42', text: '按截图改，优先改边栏' })
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    // The reply itself carries the conv identity and the needs_input
    // binding, independent of the current desk status.
    await user.type(screen.getByLabelText('需求讨论输入框'), '答复：按截图改，优先改边栏')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(1))
    const replyBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/actions')![1]?.body))
    expect(replyBody).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '答复：按截图改，优先改边栏',
      expected_status: 'needs_input',
    })
    // No third upload: the delivered attachments are never re-sent.
    expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk', '/api/conversations/talk', '/api/actions'])
  })

  it('rejects an over-limit file batch while keeping previously selected files', async () => {
    const item = makeItem({ status: 'needs_input' })
    const fetchMock = stubWorkspace([item], (path) =>
      path === '/api/conversations/talk'
        ? jsonResponse({ conversation_id: 'c1', reply: '已记录' })
        : jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '答复：按截图改')
    const picker = within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件')
    await user.upload(picker, new File(['a'], 'selected.txt'))
    await user.upload(picker, Array.from({ length: 10 }, (_, index) => new File(['b'], `extra-${index}.txt`)))
    expect(await screen.findByRole('alert')).toHaveTextContent('附件上限 10 个')
    expect(writePaths(fetchMock)).toEqual([])
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    const form = fetchMock.mock.calls.find(([path]) => path === '/api/conversations/talk')![1]?.body as FormData
    expect((form.getAll('files') as File[]).map((file) => file.name)).toEqual(['selected.txt'])
  })

  it('a replaced same-named file joins the reconciled write; the reply stays an explicit gesture', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    let talkCalls = 0
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') {
        talkCalls++
        if (talkCalls === 1) throw new TypeError('Failed to fetch')
        return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      }
      if (path === '/api/actions') return jsonResponse({ ok: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '按截图改')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'shot.png', { type: 'image/png' }))
    // First send: the talk's response is lost.
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    // The read-back finds no journal copy; the draft and its pending
    // attachment are re-offered for an explicit resend.
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('按截图改'))
    // Replace the attachment with a DIFFERENT File object of the same name:
    // the resend carries exactly the re-chosen file round.
    await user.click(screen.getByRole('button', { name: '移除 shot.png' }))
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png2'], 'shot.png', { type: 'image/png' }))
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2))
    const secondForm = fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1][1]?.body as FormData
    const resent = secondForm.get('files') as File
    expect(resent.name).toBe('shot.png')
    expect(resent.size).toBe(4) // the re-chosen png2, not the dropped png1
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    // The reply is never implied by the material send: it needs its own
    // explicit gesture with its own request identity.
    await user.type(screen.getByLabelText('需求讨论输入框'), '答复：按新截图改')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(1))
    expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk', '/api/conversations/talk', '/api/actions'])
  })

  it('pre-binding intake talk has no request_id or development intent and requires checking before resending', async () => {
    const conv = makeConv({ id: 'c9' })
    const payload = { project: 'demo', text: '讨论补充', attachments: [], conversation_id: 'c9' }
    const fetchMock = vi.fn<(path: string, init?: RequestInit) => Promise<Response>>()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse(conv))
      .mockResolvedValueOnce(jsonResponse({ conversation_id: 'c9', reply: '' }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    function Desk() {
      const [snapshot, setSnapshot] = useState(conv)
      return (
        <ChatPane
          conv={snapshot}
          modelEnabled={true}
          actionBusy={false}
          onActionBusyChange={vi.fn()}
          approveIntent={{ current: null }}
          onConflict={vi.fn()}
          onApprovalError={vi.fn()}
          onRefresh={vi.fn()}
          readIntakeSnapshot={async (id) => {
            const view = await apiGet<typeof conv>(`/api/conversations/${id}`)
            setSnapshot(view)
            return view
          }}
        />
      )
    }
    render(<Desk />)
    const input = screen.getByLabelText('需求讨论输入框')
    const send = screen.getByRole('button', { name: '发送' })
    await user.type(input, payload.text)
    await user.click(send)
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    expect(screen.queryByTestId('intent-pending')).not.toBeInTheDocument()
    expect(send).toBeDisabled()
    expect(screen.queryByRole('button', { name: '已核对，继续编辑' })).not.toBeInTheDocument()
    await user.click(send)
    expect(fetchMock).toHaveBeenCalledTimes(1)

    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    expect(send).toBeDisabled()
    await user.click(send)
    expect(fetchMock).toHaveBeenCalledTimes(2)

    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(input).toHaveValue(payload.text)
    expect(send).toBeEnabled()
    expect(fetchMock).toHaveBeenCalledTimes(2)
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(input).toHaveValue(''))
    expect(screen.queryByTestId('intent-pending')).not.toBeInTheDocument()
    expect(fetchMock.mock.calls.map(([path, init]) => ({
      path,
      method: init?.method ?? 'GET',
      body: init?.body === undefined ? undefined : JSON.parse(String(init.body)),
    }))).toEqual([
      { path: '/api/conversations/talk', method: 'POST', body: payload },
      { path: '/api/conversations/c9', method: 'GET', body: undefined },
      { path: '/api/conversations/talk', method: 'POST', body: payload },
    ])
  })
})

// ---- #731: summary semantics and bounded requests without new APIs ----

describe('#731 summary works without regex lookbehind', () => {
  it('keeps first-sentence and length semantics through the convTitle entry', () => {
    expect(convTitle(makeConv({ messages: [{ at: '', role: 'user', text: '第一句。第二句！' }] }))).toBe('第一句。')
    expect(convTitle(makeConv({ messages: [{ at: '', role: 'user', text: '  首句。\n后续  ' }] }))).toBe('首句。')
    expect(convTitle(makeConv({ messages: [{ at: '', role: 'user', text: '。。。还有更多' }] }))).toBe('。')
    const long = '没有终止符的一长段描述'.repeat(10)
    const title = convTitle(makeConv({ messages: [{ at: '', role: 'user', text: long }] }))
    expect(title.length).toBe(43)
    expect(title.endsWith('…')).toBe(true)
    expect(convTitle(makeConv({}))).toBe('（未输入内容）')
  })

  it('request ids reuse newClientRef: charset A-Za-z0-9_- and unique per call', () => {
    for (let i = 0; i < 50; i++) {
      expect(newClientRef()).toMatch(/^[A-Za-z0-9_-]+$/)
    }
    expect(newClientRef()).not.toBe(newClientRef())
  })
})
