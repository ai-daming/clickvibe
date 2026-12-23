import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import ChatPane from './components/ChatPane'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import { convTitle } from './lib/derive'
import { newClientRef } from './lib/attachments'
import type { Item } from './api/types'

// Regression coverage for the #627 desk fixes: #727 (all-blank reference
// lines never trigger an empty files-only talk before a waiting reply),
// #730 (approve errors stay scoped to conversation/issue/head, conflicts
// survive entry remounts), #729 (one request identity across unknown
// outcomes; 409 refreshes the ticket with a redacted prompt and keeps the
// original intent until an explicit reset) and #731 (the summary splitter
// must not depend on regex lookbehind).

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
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
    if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items })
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

// ---- #727: all-blank reference lines must not fire an empty upload ----

describe('#727 waiting reply ignores all-blank reference lines', () => {
  it('submits only the reply action when the sole reference line is blank', async () => {
    const item = makeItem({ status: 'needs_input' })
    const fetchMock = stubWorkspace([item], (path) => {
      expect(path).toBe('/api/actions')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '答复：选 A 方案')
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    // The only reference row stays completely blank.
    await user.click(screen.getByRole('button', { name: '发送' }))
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
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('sends valid lines alongside blank ones and keeps half-filled prompts on the original row', async () => {
    const item = makeItem({ status: 'needs_input' })
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') {
        expect(path).toBe('/api/conversations/talk')
      }
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '答复：按截图改')
    // Row 1 is valid, row 2 is entirely blank, row 3 is half-filled
    // (name without address): the half-filled row must still block with
    // its original line number.
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.type(screen.getByLabelText('引用 1 名称'), 'shot.png')
    await user.type(screen.getByLabelText('引用 1 地址'), 'repo://docs/shot.png')
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.type(screen.getByLabelText('引用 3 名称'), 'only-name')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('第 3 条引用的名称与地址必须同时填写')
    // Nothing was written while validation still fails.
    expect(writePaths(fetchMock)).toEqual([])
    // Fill row 3: now the blank row 2 is ignored and only valid content
    // rides the files-only talk.
    await user.type(screen.getByLabelText('引用 3 地址'), 'repo://docs/only')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk', '/api/actions'])
    const talkBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body))
    expect(talkBody).toEqual({
      project: 'demo',
      text: '',
      issue: '42',
      attachments: [
        { name: 'shot.png', ref: 'repo://docs/shot.png' },
        { name: 'only-name', ref: 'repo://docs/only' },
      ],
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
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
      if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [a, b] })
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    await screen.findByTestId('delivery-approval-card')
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0])
    expect(await screen.findByRole('alert')).toHaveTextContent('没有执行此操作的权限')
    // Switch to ticket B: A's failure must not render anywhere in B's view.
    await user.click(await screen.findByRole('button', { name: /#43 导出按钮/ }))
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
        if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [a, b] })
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0]) // held in flight
    // Switch to B while A's approve is still pending.
    await user.click(await screen.findByRole('button', { name: /#43 导出按钮/ }))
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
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
    const item = makeItem({ status: 'needs_input' })
    let conflicts = false
    let failReads = false
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const fetchMock = vi.fn(async (path: string) => {
      if (failReads && (path.includes('/api/conversations/c1') || path.endsWith('/api/items?project=demo') || path.endsWith('/api/conversations'))) {
        throw new TypeError('Failed to fetch')
      }
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '答复：选 A 方案')
    await user.click(screen.getByRole('button', { name: '发送' }))
    // Conflict prompt is visible (the failing refresh may add the corner
    // banner alert too) and the composer (with typed text) survives — the
    // pane is never unmounted.
    const alerts = await screen.findAllByRole('alert')
    expect(alerts.some((a) => a.textContent?.includes('状态冲突，请核对最新工单'))).toBe(true)
    expect(input).toHaveValue('答复：选 A 方案')
    expect(screen.getByTestId('intent-pending')).toHaveTextContent('结果未确认，重试将核对原操作')
  })
})

// ---- #729: one request identity across unknown outcomes ----

describe('#729 request identity across unknown outcomes', () => {
  it('retries a dev talk with the same request_id after a lost response; success or reset makes the next send a new intent', async () => {
    const item = makeItem()
    let talkCalls = 0
    const fetchMock = stubWorkspace([item], (path) => {
      expect(path).toBe('/api/conversations/talk')
      talkCalls++
      if (talkCalls === 1 || talkCalls === 4) throw new TypeError('Failed to fetch')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '补充边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    expect(screen.getByLabelText('开发对话输入框')).toHaveValue('补充边界情况')
    expect(screen.getByTestId('intent-pending')).toHaveTextContent('结果未确认，重试将核对原操作')
    const firstBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body))
    expect(firstBody.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    // Retry keeps the original operation identity.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2))
    const secondBody = JSON.parse(String(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1][1]?.body))
    expect(secondBody.request_id).toBe(firstBody.request_id)
    // After success the same text is a NEW intent.
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    await user.type(screen.getByLabelText('开发对话输入框'), '补充边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(3))
    const thirdBody = JSON.parse(String(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[2][1]?.body))
    expect(thirdBody.request_id).not.toBe(firstBody.request_id)
    // Explicit reset also starts a new intent without a prior success.
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    await user.type(screen.getByLabelText('开发对话输入框'), '补充边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    await user.click(screen.getByTestId('intent-reset'))
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(5))
    const bodies = fetchMock.mock.calls
      .filter(([p]) => p === '/api/conversations/talk')
      .map(([, init]) => JSON.parse(String(init?.body)))
    expect(bodies[4].request_id).not.toBe(bodies[3].request_id)
  })

  it.each([false, true])('chooses the route after a poll based on whether the reply was edited (%s)', async (edited) => {
    const waiting = makeItem({ status: 'needs_input' })
    const available = makeItem({ status: 'available' })
    const items = [waiting]
    let tick: () => void = () => {}
    const interval = window.setInterval
    const intervalSpy = vi.spyOn(window, 'setInterval').mockImplementation((cb, ms, ...args) => {
      if (ms === 30000) tick = cb as () => void
      return interval(cb, ms, ...args)
    })
    let dropped = true
    const fetchMock = stubWorkspace(items, (path) => {
      if (path === '/api/actions') {
        if (dropped) {
          dropped = false
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      }
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1' })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    try {
      render(<Workspace />)
      await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
      const input = await screen.findByLabelText('开发对话输入框')
      await user.type(input, '答复：选 A 方案')
      await user.click(screen.getByRole('button', { name: '发送' }))
      expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
      const firstBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/actions')![1]?.body))
      expect(firstBody).toMatchObject({ action: 'reply', expected_status: 'needs_input' })
      // A real background poll moves the desk to available.
      items[0] = available
      await act(async () => {
        tick()
      })
      await vi.waitFor(() => expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument())
      if (edited) {
        await user.type(input, '，改为 B')
        await user.click(screen.getByRole('button', { name: '发送' }))
        await vi.waitFor(() => expect(input).toHaveValue(''))
        expect(writePaths(fetchMock)).toEqual(['/api/actions', '/api/conversations/talk'])
        const body = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body))
        expect(body.text).toBe('答复：选 A 方案，改为 B')
        expect(body.request_id).not.toBe(firstBody.request_id)
        return
      }
      // The retry must still reconcile the ORIGINAL reply (same id, same
      // expected_status), never degrade into plain talk. While the retry
      // is in flight the "results unconfirmed" banner stays hidden.
      await user.click(screen.getByRole('button', { name: '发送' }))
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
      await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    } finally {
      intervalSpy.mockRestore()
    }
  })

  it('keeps the saved upload id when the upload receipt is lost and the reply text is edited', async () => {
    const item = makeItem({ status: 'needs_input' })
    let talkCalls = 0
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') {
        talkCalls++
        if (talkCalls === 1) throw new TypeError('Failed to fetch')
        return jsonResponse({ ok: true })
      }
      if (path === '/api/actions') return jsonResponse({ ok: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '按截图改')
    await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['png'], 'shot.png', { type: 'image/png' }))
    // First send: the files-only upload's receipt is lost mid-stream.
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    const payloadOf = (call: readonly [string, RequestInit?]) => JSON.parse(String((call[1]!.body as FormData).get('payload')))
    const firstPayload = payloadOf(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')!)
    expect(firstPayload.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    // The user edits the reply text, then retries: the attachment round is
    // the SAME operation (same id — the server dedupes), not a duplicate
    // upload with a fresh identity.
    await user.type(input, '，优先改边栏')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => {
      expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2)
      expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(1)
    })
    const secondPayload = payloadOf(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1])
    expect(secondPayload.request_id).toBe(firstPayload.request_id)
    // The reply itself carries the conv identity and the needs_input
    // binding, independent of the current desk status.
    const replyBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/actions')![1]?.body))
    expect(replyBody).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '按截图改，优先改边栏',
      expected_status: 'needs_input',
    })
    // No third upload: the delivered attachments are never re-sent.
    expect(writePaths(fetchMock)).toEqual(['/api/conversations/talk', '/api/conversations/talk', '/api/actions'])
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
  })

  it('ignores whitespace-only reference rows and trims valid values, prompting half-filled rows by number', async () => {
    const item = makeItem({ status: 'needs_input' })
    const fetchMock = stubWorkspace([item], () => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '答复：按截图改')
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.type(screen.getByLabelText('引用 1 名称'), '  shot.png ')
    await user.type(screen.getByLabelText('引用 1 地址'), ' repo://docs/shot.png ')
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.type(screen.getByLabelText('引用 2 名称'), '   ')
    await user.type(screen.getByLabelText('引用 2 地址'), '  ')
    await user.click(screen.getByRole('button', { name: '添加引用' }))
    await user.type(screen.getByLabelText('引用 3 名称'), 'a')
    await user.type(screen.getByLabelText('引用 3 地址'), ' ')
    // Row 3 is half-filled once whitespace is ignored: blocked by number.
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('第 3 条引用的名称与地址必须同时填写')
    expect(writePaths(fetchMock)).toEqual([])
    await user.type(screen.getByLabelText('引用 3 地址'), 'repo://docs/a')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue(''))
    const talkBody = JSON.parse(String(fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body))
    expect(talkBody.attachments).toEqual([
      { name: 'shot.png', ref: 'repo://docs/shot.png' },
      { name: 'a', ref: 'repo://docs/a' },
    ])
  })

  it('uploads and reply text carry independent ids; replacing a same-named file starts a new upload id', async () => {
    const item = makeItem({ status: 'needs_input' })
    let uploadDropped = true
    const fetchMock = stubWorkspace([item], (path) => {
      if (path === '/api/conversations/talk') {
        if (uploadDropped) {
          uploadDropped = false
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const input = await screen.findByLabelText('开发对话输入框')
    await user.type(input, '按截图改')
    await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['png1'], 'shot.png', { type: 'image/png' }))
    // First send: the files-only talk's response is lost.
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    const firstPayload = JSON.parse(String((fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]!.body as FormData).get('payload')))
    expect(firstPayload.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    // Replace the attachment with a DIFFERENT File object of the same
    // name: the retry is a new upload round with a new request id.
    await user.click(screen.getByRole('button', { name: '移除 shot.png' }))
    await user.upload(screen.getByLabelText('选择要上传的文件'), new File(['png2'], 'shot.png', { type: 'image/png' }))
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(2))
    const secondPayload = JSON.parse(String((fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')[1][1]!.body as FormData).get('payload')))
    expect(secondPayload.request_id).not.toBe(firstPayload.request_id)
    // The reply text is untouched and still pending as its own intent.
    expect(screen.getByTestId('pending-reply') ?? screen.getByTestId('intent-pending')).toBeTruthy()
  })

  it('pre-binding intake talk carries no request_id and leaves no pending intent', async () => {
    const conv = makeConv({ id: 'c9' })
    let failed = false
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      const body = JSON.parse(String(init?.body))
      expect(body).toEqual({
        project: 'demo',
        text: '讨论补充',
        attachments: [],
        conversation_id: 'c9',
      })
      if (!failed) {
        failed = true
        throw new TypeError('Failed to fetch')
      }
      return jsonResponse({ conversation_id: 'c9', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(
      <ChatPane
        conv={conv}
        modelEnabled={true}
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={vi.fn()}
      />,
    )
    await user.type(screen.getByLabelText('需求讨论输入框'), '讨论补充')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    // The intake talk leaves no pending-intent banner: there is no
    // request identity to reconcile pre-binding.
    expect(screen.queryByTestId('intent-pending')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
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
