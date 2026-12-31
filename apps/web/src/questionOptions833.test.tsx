import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// #833: minimal option answers in the existing issue discussion/reply flow.
// Options only appear on the Lead message whose request_id is the item's
// live question_id; clicking one posts the ordinary reply action with that
// question_id, the option text verbatim and one stable request_id, while the
// composer draft and its unsent attachments stay untouched.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

function renderChat(conv: ConvView, item: Item | undefined, issueMessages?: Message[]) {
  const onRefresh = vi.fn()
  const view = render(
    <ChatPane
      conv={conv}
      item={item}
      standalone={!!item}
      issueMessages={issueMessages}
      modelEnabled={true}
      actionBusy={false}
      onActionBusyChange={vi.fn()}
      approveIntent={{ current: null }}
      onConflict={vi.fn()}
      onApprovalError={vi.fn()}
      onRefresh={onRefresh}
      readIntakeSnapshot={async () => undefined}
    />,
  )
  return { ...view, onRefresh }
}

const lead = (text: string, requestId: string, options?: string[]): Message => ({
  at: '2025-01-01T01:00:00Z',
  role: 'lead',
  text,
  request_id: requestId,
  ...(options ? { options } : {}),
})

describe('#833 question options in issue discussion', () => {
  it('shows options only on the Lead message matching the current item.question_id', () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const { rerender } = renderChat(conv, item, [
      lead('当前问题', 'q1', ['方案 A', '方案 B']),
      lead('旧问题', 'q0', ['旧方案']),
      lead('下一问题', 'q2', ['新方案']),
      lead('无选项问题', 'q3'),
      { at: '2025-01-01T01:00:01Z', role: 'user', text: '手写答复', question_id: 'q1', options: ['不是选项'] },
    ])
    expect(screen.getByRole('button', { name: '方案 A' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '旧方案' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '新方案' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '不是选项' })).not.toBeInTheDocument()
    expect(screen.getAllByTestId('question-options')).toHaveLength(1)

    // No live question means no option buttons even for an older lead message.
    rerender(
      <ChatPane
        conv={conv}
        item={makeItem({ status: 'running' })}
        standalone
        issueMessages={[
          lead('当前问题', 'q1', ['方案 A', '方案 B']),
        ]}
        modelEnabled={true}
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={vi.fn()}
        readIntakeSnapshot={async () => undefined}
      />,
    )
    expect(screen.queryByRole('button', { name: '方案 A' })).not.toBeInTheDocument()
  })

  it('direct answer posts actions reply with question_id, verbatim text, stable request_id and current status; draft attachments stay', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const option = '方案 B：保留原文'
    const writes: { path: string; body: Record<string, unknown> }[] = []
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      writes.push({ path, body: JSON.parse(String(init?.body ?? '{}')) })
      if (path === '/api/actions') return jsonResponse({ ok: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const { onRefresh } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', option])])

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '尚未发送的手写草稿')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'draft.png', { type: 'image/png' }))
    expect(screen.getByText(/draft\.png/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: option }))
    await waitFor(() => expect(writes).toHaveLength(1))
    const body = writes[0].body
    expect(writes[0].path).toBe('/api/actions')
    expect(body).toEqual({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: option,
      question_id: 'q1',
      expected_status: 'running',
      expected_wait_id: 'q1',
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
    })
    expect(writes.filter((w) => w.path === '/api/conversations/talk')).toHaveLength(0)
    // The option answer must not consume or upload the composer's unsent draft.
    expect(input).toHaveValue('尚未发送的手写草稿')
    expect(screen.getByText(/draft\.png/)).toBeInTheDocument()
    expect(onRefresh).toHaveBeenCalled()
    expect(screen.getByTestId('option-intent-accepted')).toHaveTextContent(option)
  })

  it('unknown result retries the original option request with the same request_id and never falsely marks it answered', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const writes: Record<string, unknown>[] = []
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        writes.push(JSON.parse(String(init?.body)))
        calls++
        if (calls === 1) throw new TypeError('Failed to fetch')
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '我的手写草稿')
    await user.upload(within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'), new File(['png'], 'keep.png', { type: 'image/png' }))

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常')
    expect(writes).toHaveLength(1)
    expect(screen.queryByTestId('option-intent-accepted')).not.toBeInTheDocument()
    expect(screen.getByTestId('option-intent-pending')).toHaveTextContent('结果未确认，重试将核对原操作')
    expect(screen.getByRole('button', { name: '方案 A' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeDisabled()
    expect(input).toHaveValue('我的手写草稿')
    expect(screen.getByText(/keep\.png/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toEqual(writes[0])
    expect(writes[1]).toMatchObject({
      action: 'reply',
      question_id: 'q1',
      text: '方案 A',
      expected_status: 'running',
    })
    expect(await screen.findByTestId('option-intent-accepted')).toBeInTheDocument()
    expect(input).toHaveValue('我的手写草稿')
    expect(screen.getByText(/keep\.png/)).toBeInTheDocument()
  })

  it('a definite 409 clears the pending intent before the refresh completes, while an unknown outcome keeps it', async () => {
    // Both answers land while the post-error refresh has not returned yet,
    // so the component state itself must not conflate the two outcomes.
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const writes: Record<string, unknown>[] = []
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        writes.push(JSON.parse(String(init?.body)))
        calls++
        if (calls === 1) return new Response('{"error":"conflict"}', { status: 409, headers: { 'Content-Type': 'application/json' } })
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    const { onRefresh } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('状态冲突，请核对最新工单')
    expect(writes).toHaveLength(1)
    expect(onRefresh).toHaveBeenCalled()
    // The refresh has not completed (item unchanged), yet the 409 outcome
    // is known: no pending banner and the other option stays choosable.
    expect(screen.queryByTestId('option-intent-pending')).not.toBeInTheDocument()
    expect(screen.queryByTestId('option-intent-accepted')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeEnabled()

    await user.click(screen.getByRole('button', { name: '方案 B' }))
    await waitFor(() => expect(writes).toHaveLength(2))
    // The re-choice is an independent request, not a reconciliation retry.
    expect(writes[1]).toMatchObject({ question_id: 'q1', text: '方案 B', expected_status: 'running' })
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
    expect(await screen.findByTestId('option-intent-accepted')).toBeInTheDocument()
  })

  it('question switch drops the old pending answer and gives the next question its own request', async () => {
    const conv = makeConv({ issue_id: '42' })
    const itemQ1 = makeItem({ status: 'running', question_id: 'q1' })
    const itemQ2 = makeItem({ status: 'running', question_id: 'q2' })
    const writes: Record<string, unknown>[] = []
    let failFirst = true
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        writes.push(JSON.parse(String(init?.body)))
        if (failFirst) {
          failFirst = false
          return new Response('{"error":"conflict"}', { status: 409, headers: { 'Content-Type': 'application/json' } })
        }
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    const { rerender, onRefresh } = renderChat(conv, itemQ1, [
      lead('问题一', 'q1', ['旧答案']),
    ])
    await user.click(screen.getByRole('button', { name: '旧答案' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('状态冲突，请核对最新工单')
    expect(writes).toHaveLength(1)
    expect(onRefresh).toHaveBeenCalled()
    expect(screen.queryByTestId('option-intent-accepted')).not.toBeInTheDocument()
    // A definite 409 is a known rejection: no "结果未确认" pending banner,
    // so the stale intent cannot block or leak into the next question.
    expect(screen.queryByTestId('option-intent-pending')).not.toBeInTheDocument()

    rerender(
      <ChatPane
        conv={conv}
        item={itemQ2}
        standalone
        issueMessages={[
          lead('问题一', 'q1', ['旧答案']),
          lead('问题二', 'q2', ['新答案']),
        ]}
        modelEnabled={true}
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={onRefresh}
        readIntakeSnapshot={async () => undefined}
      />,
    )
    await waitFor(() => expect(screen.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument())
    expect(screen.queryByTestId('option-intent-pending')).not.toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '新答案' })).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '新答案' }))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toEqual({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '新答案',
      question_id: 'q2',
      expected_status: 'running',
      expected_wait_id: 'q2',
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
    })
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
  })

  it('keeps handwritten replies unchanged and omits question_id', async () => {
    const conv = makeConv({ issue_id: '42', id: 'c1' })
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请自由回答' } })
    const writes: { path: string; body: Record<string, unknown> }[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
        writes.push({ path, body: JSON.parse(String(init?.body ?? '{}')) })
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    renderChat(conv, item, [lead('请自由回答', 'q9', ['仅供选项'])])
    const input = await screen.findByLabelText('需求讨论输入框')
    // #953: only the explicit 「答复问题」 gesture answers the question; the
    // handwritten body keeps the reply identity without a question_id.
    await user.type(input, '我手写回答')
    await user.click(screen.getByTestId('send-answer'))
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(writes[0].path).toBe('/api/actions')
    expect(writes[0].body).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '我手写回答',
      expected_status: 'needs_input',
    })
    expect(writes[0].body).not.toHaveProperty('question_id')
    expect(input).toHaveValue('')
  })
})

describe('#833 workspace discussion integration', () => {
  it('renders the fresh discussion item options and keeps the pending draft on direct answer', async () => {
    // /api/items carries a stale question q1 while the live discussion read
    // already carries q2; the displayed options follow the fresh item.
    const staleItem = makeItem({ status: 'running', question_id: 'q1' })
    const freshItem = makeItem({ status: 'running', question_id: 'q2' })
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const messages: Message[] = [
      lead('问题一', 'q1', ['旧答案']),
      lead('问题二', 'q2', ['新答案']),
    ]
    const writes: Record<string, unknown>[] = []
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/status') return jsonResponse({ projects: [] })
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [staleItem] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) {
        return jsonResponse({ item: freshItem, messages })
      }
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/actions') {
        writes.push(JSON.parse(String(init?.body)))
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    // #1065: the todo entry beside the conversation may now offer the same
    // live question's choices too; these tests exercise the conversation
    // pane's own direct-answer semantics, so scope to the chat region.
    const chat = within(await screen.findByRole('region', { name: '对话' }))
    expect(await chat.findByRole('button', { name: '新答案' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument()

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '保留的草稿文字')
    await user.upload(chat.getByLabelText('选择要上传的文件'), new File(['png'], 'keep-draft.png', { type: 'image/png' }))
    await user.click(chat.getByRole('button', { name: '新答案' }))
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(writes[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '新答案',
      question_id: 'q2',
      expected_status: 'running',
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
    })
    expect(input).toHaveValue('保留的草稿文字')
    expect(screen.getByText(/keep-draft\.png/)).toBeInTheDocument()
  })
})
