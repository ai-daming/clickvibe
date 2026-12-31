import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// #837: option answers stay bound to the exact live Lead question, preserve
// the composer draft and unsent attachments, reject duplicate clicks, verify
// timeouts before retrying and never leave stale options after the question
// changes or is answered.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

const lead = (text: string, requestId: string, options?: string[]): Message => ({
  at: '2025-01-01T01:00:00Z',
  role: 'lead',
  text,
  request_id: requestId,
  ...(options ? { options } : {}),
})

function renderChat(conv: ConvView, item: Item | undefined, issueMessages?: Message[]) {
  const onRefresh = vi.fn()
  const pane = (nextItem: Item | undefined, nextMessages = issueMessages) => (
    <ChatPane
      conv={conv}
      item={nextItem}
      standalone
      issueMessages={nextMessages}
      modelEnabled={true}
      actionBusy={false}
      onActionBusyChange={vi.fn()}
      approveIntent={{ current: null }}
      onConflict={vi.fn()}
      onApprovalError={vi.fn()}
      onRefresh={onRefresh}
      readIntakeSnapshot={async () => undefined}
    />
  )
  const view = render(pane(item))
  return {
    ...view,
    onRefresh,
    rerenderChat: (nextItem: Item | undefined, nextMessages = issueMessages) => view.rerender(pane(nextItem, nextMessages)),
  }
}

describe('#837 direct option answer safety', () => {
  it('ignores a double click while the first answer waits and keeps the draft and attachments', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const writes: Record<string, unknown>[] = []
    let answer: (value: Response) => void = () => {}
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        writes.push(JSON.parse(String(init?.body)))
        return new Promise<Response>((resolve) => { answer = resolve })
      }),
    )
    const user = userEvent.setup()
    const { onRefresh } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '不能丢的草稿')
    await user.upload(
      within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'),
      new File(['png'], 'pending-draft.png', { type: 'image/png' }),
    )

    const option = screen.getByRole('button', { name: '方案 A' })
    fireEvent.click(option)
    fireEvent.click(option)
    expect(writes).toHaveLength(1)
    expect(screen.getByRole('button', { name: '方案 A' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeDisabled()

    answer(jsonResponse({ ok: true }))
    expect(await screen.findByTestId('option-intent-accepted')).toHaveTextContent('方案 A')
    expect(onRefresh).toHaveBeenCalledTimes(1)
    expect(writes).toHaveLength(1)
    expect(writes[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '方案 A',
      question_id: 'q1',
      expected_status: 'running',
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
    })
    expect(input).toHaveValue('不能丢的草稿')
    expect(screen.getByText(/pending-draft\.png/)).toBeInTheDocument()
    // Accepted answer stays locked until a refresh changes/clears the question.
    expect(screen.getByRole('button', { name: '方案 A' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeDisabled()
  })

  it('notifies that the answered question was refreshed when a refresh clears question_id', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    let answer: (value: Response) => void = () => {}
    vi.stubGlobal(
      'fetch',
      vi.fn((path: string) => {
        expect(path).toBe('/api/actions')
        return new Promise<Response>((resolve) => { answer = resolve })
      }),
    )
    const user = userEvent.setup()
    const { rerenderChat } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '已答后保留的草稿')
    await user.upload(
      within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'),
      new File(['png'], 'answered-draft.png', { type: 'image/png' }),
    )
    expect(screen.queryByTestId('option-stale-notice')).not.toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '方案 A' }))
    answer(jsonResponse({ ok: true }))
    expect(await screen.findByTestId('option-intent-accepted')).toHaveTextContent('方案 A')

    // An unrelated update to the same live question keeps the accepted state
    // and never claims the question was refreshed.
    rerenderChat(
      makeItem({ status: 'running', question_id: 'q1', detail: '仍在等待答复' }),
      [lead('请选择', 'q1', ['方案 A', '方案 B'])],
    )
    expect(screen.getByTestId('option-intent-accepted')).toBeInTheDocument()
    expect(screen.queryByTestId('option-stale-notice')).not.toBeInTheDocument()

    // The accepted answer refresh clears the original question: stale options
    // disappear and the user sees why the original question was refreshed.
    rerenderChat(makeItem({ status: 'running' }), [lead('请选择', 'q1', ['方案 A', '方案 B'])])
    await waitFor(() => expect(screen.queryByRole('button', { name: '方案 A' })).not.toBeInTheDocument())
    expect(screen.queryByTestId('option-intent-accepted')).not.toBeInTheDocument()
    const notice = screen.getByTestId('option-stale-notice')
    expect(notice).toBeVisible()
    expect(notice).toHaveTextContent('已提交选项答复「方案 A」')
    expect(notice).toHaveTextContent('原问题已刷新')
    expect(notice).not.toHaveTextContent('未向新问题提交')
    expect(input).toHaveValue('已答后保留的草稿')
    expect(screen.getByText(/answered-draft\.png/)).toBeInTheDocument()
  })

  it('keeps an accepted question locked without a notice when a refresh still shows the same question', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ ok: true })))
    const user = userEvent.setup()
    const { rerenderChat } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    expect(await screen.findByTestId('option-intent-accepted')).toBeInTheDocument()
    rerenderChat(
      makeItem({ status: 'running', question_id: 'q1', detail: '刷新后的同一问题' }),
      [lead('请选择', 'q1', ['方案 A', '方案 B'])],
    )
    expect(screen.queryByTestId('option-stale-notice')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '方案 A' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeDisabled()
  })

  it('notifies that the answered question was refreshed when a refresh replaces it with a new question', async () => {
    const conv = makeConv({ issue_id: '42' })
    const itemQ1 = makeItem({ status: 'running', question_id: 'q1' })
    const itemQ2 = makeItem({ status: 'running', question_id: 'q2' })
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ ok: true })))
    const user = userEvent.setup()
    const { rerenderChat } = renderChat(conv, itemQ1, [lead('旧问题', 'q1', ['旧答案'])])

    await user.click(screen.getByRole('button', { name: '旧答案' }))
    expect(await screen.findByTestId('option-intent-accepted')).toBeInTheDocument()
    rerenderChat(itemQ2, [lead('旧问题', 'q1', ['旧答案']), lead('新问题', 'q2', ['新答案'])])
    await waitFor(() => expect(screen.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument())
    const notice = screen.getByTestId('option-stale-notice')
    expect(notice).toHaveTextContent('已提交选项答复「旧答案」')
    expect(notice).toHaveTextContent('未向新问题提交')
    expect(screen.getByRole('button', { name: '新答案' })).toBeEnabled()
  })

  it('keeps an unconfirmed timeout pending, refreshes the ticket, and retries the same request once', async () => {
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
        if (calls === 1) throw new DOMException('The operation timed out.', 'TimeoutError')
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    const { onRefresh } = renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '超时后的草稿')
    await user.upload(
      within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'),
      new File(['png'], 'timeout-draft.png', { type: 'image/png' }),
    )

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('结果未确认')
    expect(alert).toHaveTextContent('请求超时')
    expect(onRefresh).toHaveBeenCalledTimes(1)
    expect(writes).toHaveLength(1)
    expect(screen.getByTestId('option-intent-pending')).toHaveTextContent('结果未确认')
    expect(screen.getByRole('button', { name: '方案 A' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeDisabled()
    expect(input).toHaveValue('超时后的草稿')
    expect(screen.getByText(/timeout-draft\.png/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toEqual(writes[0])
    expect(await screen.findByTestId('option-intent-accepted')).toBeInTheDocument()
    expect(onRefresh).toHaveBeenCalledTimes(2)
    expect(input).toHaveValue('超时后的草稿')
    expect(screen.getByText(/timeout-draft\.png/)).toBeInTheDocument()
  })

  it('does not submit to a new question after a timeout refresh changes the live question', async () => {
    const conv = makeConv({ issue_id: '42' })
    const itemQ1 = makeItem({ status: 'running', question_id: 'q1' })
    const itemQ2 = makeItem({ status: 'running', question_id: 'q2' })
    const writes: Record<string, unknown>[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        writes.push(JSON.parse(String(init?.body)))
        throw new DOMException('The operation timed out.', 'TimeoutError')
      }),
    )
    const user = userEvent.setup()
    const { rerender, onRefresh } = renderChat(conv, itemQ1, [lead('旧问题', 'q1', ['旧答案'])])

    await user.click(screen.getByRole('button', { name: '旧答案' }))
    expect(await screen.findByTestId('option-intent-pending')).toBeInTheDocument()
    expect(onRefresh).toHaveBeenCalledTimes(1)
    expect(writes).toHaveLength(1)

    rerender(
      <ChatPane
        conv={conv}
        item={itemQ2}
        standalone
        issueMessages={[
          lead('旧问题', 'q1', ['旧答案']),
          lead('新问题', 'q2', ['新答案']),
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
    expect(screen.getByTestId('option-stale-notice')).toHaveTextContent('未向新问题提交')
    expect(screen.getByRole('button', { name: '新答案' })).toBeEnabled()
    expect(writes).toHaveLength(1)
  })

  it('clears a definite client refusal so the user can choose again with a new request', async () => {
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
        if (calls === 1) return jsonResponse({ error: 'bad' }, 400)
        return jsonResponse({ ok: true })
      }),
    )
    const user = userEvent.setup()
    renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    await user.click(screen.getByRole('button', { name: '方案 A' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('选项答复失败')
    expect(screen.queryByTestId('option-intent-pending')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeEnabled()

    await user.click(screen.getByRole('button', { name: '方案 B' }))
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toMatchObject({ question_id: 'q1', text: '方案 B' })
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
  })

  it('keeps hand-written replies available while real options are shown', async () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const writes: { path: string; body: Record<string, unknown> }[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        writes.push({ path, body: JSON.parse(String(init?.body ?? '{}')) })
        if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    renderChat(conv, item, [lead('请选择', 'q1', ['方案 A', '方案 B'])])

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '我选方案 B，但先说明原因')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(writes[0].path).toBe('/api/conversations/talk')
    // #1145: the standalone ticket page's hand-written comment uses the
    // ticket channel; it never turns into a question answer without the
    // explicit gesture.
    expect(writes[0].body).toMatchObject({
      project: 'demo',
      issue: '42',
      text: '我选方案 B，但先说明原因',
    })
    expect(writes[0].body).not.toHaveProperty('conversation_id')
    expect(writes[0].body).not.toHaveProperty('question_id')
    expect(writes[0].body).not.toHaveProperty('action')
    expect(input).toHaveValue('')
  })
})

function workspaceFetch(state: {
  item: () => Item
  discussionFails: () => boolean
}) {
  const conv = makeConv({ id: 'c1', issue_id: '42' })
  const messages: Message[] = [
    lead('旧问题', 'q1', ['旧答案']),
    lead('新问题', 'q2', ['新答案']),
  ]
  return vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/status') return jsonResponse({ projects: [] })
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [state.item()] })
    if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
    if (path.startsWith('/api/issues/discussion')) {
      if (state.discussionFails()) throw new TypeError('Failed to fetch')
      return jsonResponse({ item: state.item(), messages })
    }
    if (path.startsWith('/api/logs/collaboration')) {
      return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
    }
    if (path === '/api/actions') {
      const body = JSON.parse(String(init?.body ?? '{}'))
      if (body.question_id === 'q1') return jsonResponse({ error: 'conflict' }, 409)
      return jsonResponse({ ok: true })
    }
    throw new Error('unexpected fetch: ' + path)
  })
}

describe('#837 workspace stale options after refresh', () => {
  it('drops old options after a 409 even when the discussion reread fails and items carries the new question', async () => {
    let question = 'q1'
    let failed = false
    const baseFetch = workspaceFetch({
      item: () => makeItem({ status: 'running', question_id: question }),
      discussionFails: () => failed,
    })
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/actions') {
        // The server has already moved to q2 when this stale q1 answer is refused;
        // the subsequent discussion reread fails while items carries q2.
        question = 'q2'
        failed = true
      }
      return baseFetch(path, init)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    // #1065: the todo entry may mirror the live question's choices; the
    // stale-option semantics under test live in the conversation pane.
    const chat = within(await screen.findByRole('region', { name: '对话' }))
    expect(await chat.findByRole('button', { name: '旧答案' })).toBeInTheDocument()

    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '冲突后保留草稿')
    await user.upload(
      within(screen.getByRole('region', { name: '对话' })).getByLabelText('选择要上传的文件'),
      new File(['png'], 'conflict-draft.png', { type: 'image/png' }),
    )
    const actionsBefore = fetchMock.mock.calls.filter(([path]) => path === '/api/actions').length
    await user.click(chat.getByRole('button', { name: '旧答案' }))

    // #1145: the standalone page's own pane (chat region) drops the stale
    // options; the auto-opened ticket detail keeps its own last good read.
    await waitFor(() => expect(chat.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument())
    expect(chat.getByRole('button', { name: '新答案' })).toBeInTheDocument()
    expect(chat.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument()
    expect(screen.getByTestId('option-stale-notice')).toHaveTextContent('未向新问题提交')
    expect(fetchMock.mock.calls.filter(([path]) => path === '/api/actions')).toHaveLength(actionsBefore + 1)
    expect(input).toHaveValue('冲突后保留草稿')
    expect(screen.getByText(/conflict-draft\.png/)).toBeInTheDocument()
  })

  it('removes old options after an accepted answer when the discussion reread fails and items clears the question', async () => {
    let question: string | undefined = 'q1'
    let failed = false
    let accepted = false
    const fetchMock = vi.fn(async (path: string) => {
      const conv = makeConv({ id: 'c1', issue_id: '42' })
      const messages: Message[] = [lead('旧问题', 'q1', ['旧答案', '其他答案'])]
      if (path === '/api/status') return jsonResponse({ projects: [] })
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) {
        return jsonResponse({ items: [makeItem({ status: 'running', question_id: question })] })
      }
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) {
        if (failed) throw new TypeError('Failed to fetch')
        return jsonResponse({ item: makeItem({ status: 'running', question_id: question }), messages })
      }
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/actions') {
        accepted = true
        question = undefined
        failed = true
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const chatAnswered = within(await screen.findByRole('region', { name: '对话' }))
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '已答后保留的草稿')
    await user.upload(
      chatAnswered.getByLabelText('选择要上传的文件'),
      new File(['png'], 'answered-draft.png', { type: 'image/png' }),
    )

    await user.click(await chatAnswered.findByRole('button', { name: '旧答案' }))
    await waitFor(() => expect(chatAnswered.queryByRole('button', { name: '旧答案' })).not.toBeInTheDocument())
    expect(chatAnswered.queryByRole('button', { name: '其他答案' })).not.toBeInTheDocument()
    const notice = await chatAnswered.findByTestId('option-stale-notice')
    expect(notice).toBeVisible()
    expect(notice).toHaveTextContent('已提交选项答复「旧答案」')
    expect(notice).toHaveTextContent('原问题已刷新')
    expect(notice).not.toHaveTextContent('未向新问题提交')
    expect(accepted).toBe(true)
    expect(fetchMock.mock.calls.filter(([path]) => path === '/api/actions')).toHaveLength(1)
    expect(input).toHaveValue('已答后保留的草稿')
    expect(screen.getByText(/answered-draft\.png/)).toBeInTheDocument()
  })

  it('keeps real options and direct answering usable in a narrow-screen workspace', async () => {
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    )
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    const writes: Record<string, unknown>[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/status') return jsonResponse({ projects: [] })
        if (path === '/api/projects') return jsonResponse(projectsResponse())
        if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
        if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
        if (path.startsWith('/api/issues/discussion')) {
          return jsonResponse({ item, messages: [lead('请选择', 'q1', ['方案 A', '方案 B'])] })
        }
        if (path.startsWith('/api/logs/collaboration')) {
          return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
        }
        if (path === '/api/actions') {
          writes.push(JSON.parse(String(init?.body ?? '{}')))
          return jsonResponse({ ok: true })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    // #1065: the todo entry may mirror the same choices; scope to the pane.
    const chat = within(await screen.findByRole('region', { name: '对话' }))
    const e2e = chat.getByRole('button', { name: '方案 A' })
    expect(e2e).toBeVisible()
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '窄屏草稿')
    await user.click(e2e)
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(writes[0]).toMatchObject({ question_id: 'q1', text: '方案 A' })
    expect(input).toHaveValue('窄屏草稿')
    expect(screen.getByTestId('question-options').className).toContain('flex-wrap')
    expect(e2e).toBeDisabled()
  })
})
