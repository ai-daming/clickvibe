import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { Item } from './api/types'

// Regression tests for the real-server recovery findings on candidate
// 117349c64f: (1) a waiting ticket must be answered through the real
// reply action from the same composer, with the typed text kept on
// failure; (2) both approve entries share one in-flight state so an
// /api/actions approve can never be submitted twice; (3) approving from
// the right-hand canvas refreshes the page at once instead of leaving a
// stale approve entry behind.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

const pending = new Promise<Response>(() => {})

function collaborationResponse() {
  return { project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } }
}

function stubWorkspace(convItem: Item, actions: (path: string, init?: RequestInit) => Response | Promise<Response>) {
  const conv = makeConv({ id: 'c1', issue_id: '42' })
  return vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [convItem] })
    if (path.startsWith('/api/items/runtime?project=demo')) return jsonResponse({ items: [] })
    if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
    if (path.startsWith('/api/issues/discussion')) return jsonResponse(conv)
    if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaborationResponse())
    return await actions(path, init)
  })
}

describe('real reply from the waiting decision card', () => {
  it('sends the reply action and clears the composer only after success', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围', wait_id: 'hold-a' } })
    const fetchMock = stubWorkspace(item, (path) => {
      expect(path).toBe('/api/actions')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '答复：选 A 方案，请继续')
    expect(screen.getByTestId('decision-waiting')).toBeInTheDocument()
    // #950: a plain send is only an issue comment; answering the shown
    // question is the explicit 「答复问题」 gesture.
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => {
      const call = fetchMock.mock.calls.find(([p]) => p === '/api/actions')
      expect(call).toBeTruthy()
      expect(JSON.parse(String(call![1]?.body))).toMatchObject({
        project: 'demo',
        issue: '42',
        action: 'reply',
        text: '答复：选 A 方案，请继续',
        expected_status: 'needs_input',
        expected_wait_id: 'hold-a',
      })
    })
    // Exactly one request: the reply action itself writes the comment on
    // the server, so plain dev talk must not fire in addition.
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(0)
    await vi.waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
  })

  it('keeps the typed reply when the reply action fails', async () => {
    const item = makeItem({ status: 'needs_input' })
    vi.stubGlobal(
      'fetch',
      stubWorkspace(item, () =>
        new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } }),
      ),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '答复内容不能丢')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('答复内容不能丢')
  })

  it('does not re-upload delivered attachments when the reply fails and is retried', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    let replyFailed = false
    const fetchMock = stubWorkspace(item, (path) => {
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      if (path === '/api/actions') {
        if (!replyFailed) {
          replyFailed = true
          return new Response('{"error":"reply refused"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        }
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '按截图改')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'shot.png', { type: 'image/png' }))
    // First send: the material write succeeds; the composer clears.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(input).toHaveValue(''))
    const writePaths = () =>
      fetchMock.mock.calls
        .map(([p]) => p)
        .filter((p) => p === '/api/conversations/talk' || p === '/api/actions')
    expect(writePaths()).toEqual(['/api/conversations/talk'])
    const talkForm = fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')![1]?.body as FormData
    expect((talkForm.getAll('files') as File[]).map((file) => file.name)).toEqual(['shot.png'])
    // The reply is the explicit gesture; a failed reply keeps the typed
    // text and never touches the already-delivered attachments.
    await user.type(input, '答复：按截图改')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByRole('alert')).toHaveTextContent('答复结果未确认')
    expect(writePaths()).toEqual(['/api/conversations/talk', '/api/actions'])
    expect(input).toHaveValue('答复：按截图改')
    // Retry: only the reply action is resubmitted with the same identity —
    // the delivered attachment is never re-uploaded or written again.
    await user.click(screen.getByRole('button', { name: '核对原答复' }))
    await vi.waitFor(() => {
      expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(2)
      expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(1)
    })
    expect(writePaths()).toEqual(['/api/conversations/talk', '/api/actions', '/api/actions'])
    const actionBodies = fetchMock.mock.calls
      .filter(([p]) => p === '/api/actions')
      .map(([, init]) => JSON.parse(String(init?.body)))
    expect(actionBodies).toHaveLength(2)
    for (const body of actionBodies) {
      expect(body).toMatchObject({ action: 'reply', text: '答复：按截图改', expected_status: 'needs_input' })
    }
    // Full success clears the alert and the composer.
    await vi.waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
  })

  it('reconciles an unresolved material write without duplicate uploads', async () => {
    const item = makeItem({ status: 'needs_input' })
    let talkCalls = 0
    const fetchMock = stubWorkspace(item, (path) => {
      if (path === '/api/conversations/talk') {
        talkCalls++
        if (talkCalls === 1) return new Response('{"error":"upload refused"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '按仓库截图改')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'repo-shot.png', { type: 'image/png' }))
    await user.click(screen.getByRole('button', { name: '发送' }))
    // Unknown outcome: the draft and its attachment stay locked, nothing
    // is resent automatically.
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(input).toHaveValue('按仓库截图改')
    expect(screen.getByRole('button', { name: '移除 repo-shot.png' })).toBeDisabled()
    const writePaths = () =>
      fetchMock.mock.calls
        .map(([p]) => p)
        .filter((p) => p === '/api/conversations/talk' || p === '/api/actions')
    expect(writePaths()).toEqual(['/api/conversations/talk'])
    const form = fetchMock.mock.calls.find(([path]) => path === '/api/conversations/talk')![1]?.body as FormData
    expect((form.getAll('files') as File[]).map((file) => file.name)).toEqual(['repo-shot.png'])
    expect(JSON.parse(String(form.get('payload')))).toMatchObject({ project: 'demo', issue: '42', text: '按仓库截图改' })
    expect(JSON.parse(String(form.get('payload')))).not.toHaveProperty('conversation_id')
    // The read-back finds no journal copy; the user decides to resend.
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(input).toHaveValue('按仓库截图改')
    expect(screen.getByRole('button', { name: '移除 repo-shot.png' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(input).toHaveValue(''))
    expect(writePaths()).toEqual(['/api/conversations/talk', '/api/conversations/talk'])
  })

  it('keeps the draft and pending attachment when the material write is unresolved', async () => {
    const item = makeItem({ status: 'needs_input' })
    let talkCalls = 0
    const fetchMock = stubWorkspace(item, (path) => {
      if (path === '/api/conversations/talk') {
        talkCalls++
        if (talkCalls === 1) return new Response('{"error":"upload refused"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '看附件')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'shot.png', { type: 'image/png' }))
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    // Nothing was delivered: no reply went out, the typed text and pending
    // attachment both stay for a clean retry after reconciliation.
    const writePaths = () =>
      fetchMock.mock.calls
        .map(([p]) => p)
        .filter((p) => p === '/api/conversations/talk' || p === '/api/actions')
    expect(writePaths()).toEqual(['/api/conversations/talk'])
    expect(input).toHaveValue('看附件')
    expect(screen.getAllByText(/shot\.png/).length).toBeGreaterThan(0)
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    await user.click(await screen.findByRole('button', { name: '已核对，继续编辑' }))
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => {
      expect(writePaths()).toEqual(['/api/conversations/talk', '/api/conversations/talk'])
      expect(input).toHaveValue('')
    })
  })

  it('carries the typed text and attachments in one material write, then the reply text', async () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认部署范围' } })
    const fetchMock = stubWorkspace(item, (path) => {
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '看附件里的截图')
    // Attach a file through the picker.
    const file = new File(['png'], 'shot.png', { type: 'image/png' })
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), file)
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => {
      const talk = fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')
      expect(talk).toBeTruthy()
    })
    const talkCall = fetchMock.mock.calls.find(([p]) => p === '/api/conversations/talk')!

    const payload = JSON.parse(String((talkCall[1]!.body as FormData).get('payload')))
    // #1145: the material write carries the text and the files together on
    // the standalone ticket channel; it never auto-submits a reply.
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '看附件里的截图' })
    expect(payload).not.toHaveProperty('conversation_id')
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(0)
    await vi.waitFor(() => expect(input).toHaveValue(''))
    // The reply is the explicit gesture with the question binding.
    await user.type(input, '答复：按截图继续')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => {
      const action = fetchMock.mock.calls.find(([p]) => p === '/api/actions')
      expect(action).toBeTruthy()
    })
    const actionCall = fetchMock.mock.calls.find(([p]) => p === '/api/actions')!
    expect(JSON.parse(String(actionCall[1]?.body))).toMatchObject({
      action: 'reply',
      text: '答复：按截图继续',
      expected_status: 'needs_input',
    })
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(1)
  })
})

describe('the single approve entry shares one in-flight state', () => {
  it('disables the entry while the approve is in flight and sends one request', async () => {
    const item = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: 'abc123def456', base: 'base' } })
    let reqs = 0
    vi.stubGlobal(
      'fetch',
      stubWorkspace(item, () => {
        reqs++
        return pending // hold the approve in flight
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findByTestId('delivery-approval-card')
    // Exactly one approve entry exists, and it lives in the execution
    // timeline card — the canvas delivery card stays read-only.
    const buttons = screen.getAllByRole('button', { name: '批准交付' })
    expect(buttons).toHaveLength(1)
    expect(screen.getByTestId('canvas-delivery')).not.toContainElement(buttons[0])
    await user.click(buttons[0])
    // No second approve request can be issued while one is in flight.
    await vi.waitFor(() => expect(buttons[0]).toBeDisabled())
    await user.click(buttons[0])
    expect(reqs).toBe(1)
  })
})

describe('canvas approve refreshes immediately', () => {
  it('drops the stale approve entry and badge once the server closed the ticket', async () => {
    const open = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: 'abc123def456', base: 'base' } })
    const closed: Item = {
      ...open,
      status: 'closed',
      pr: { ...open.pr, merged: true },
    }
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    let items: Item[] = [open]
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items })
        if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
        // #1145: the standalone ticket page reads the (project, issue) discussion.
        if (path.startsWith('/api/issues/discussion')) return jsonResponse(conv)
        if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaborationResponse())
        if (path === '/api/actions') {
          items = [closed]
          return jsonResponse({ ok: true })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findByTestId('delivery-approval-card')
    const approveButtons = await screen.findAllByRole('button', { name: '批准交付' })
    // Approve from the execution-timeline entry.
    await user.click(approveButtons[0])
    // The refreshed snapshot shows the closed ticket: the approve entry is
    // gone without waiting for polling. #843: without completion evidence
    // (no outcome) a closed+merged record reads 已关闭 — the delivery card
    // keeps its read-only terminal state and the canvas offers no delivery
    // section, no 已交付 guess.
    await vi.waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(screen.getByTestId('delivery-approval-card')).toHaveTextContent('已关闭')
    expect(screen.queryByTestId('canvas-delivery')).not.toBeInTheDocument()
    expect(screen.getByTestId('canvas-progress')).toHaveTextContent('已关闭')
  })
})
