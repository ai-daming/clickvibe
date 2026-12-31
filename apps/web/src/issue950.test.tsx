import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// #950: a plain issue comment never answers the live team question. While a
// question is shown, the plain send stays on the talk path (a supplement,
// e.g. a forwarded HEIC support note) and carries only the wait identity the
// composer saw; answering is an explicit user gesture — an option click or
// the 「答复问题」 button — bound to the exact live question via
// Action reply + expected_wait_id (free text) or question_id (options).

afterEach(() => {
  vi.unstubAllGlobals()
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
  const update = (nextConv: ConvView, nextItem: Item | undefined, nextMessages?: Message[]) =>
    view.rerender(
      <ChatPane
        conv={nextConv}
        item={nextItem}
        standalone={!!nextItem}
        issueMessages={nextMessages}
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
  return { ...view, onRefresh, update }
}

const lead = (text: string, requestId: string, options?: string[]): Message => ({
  at: '2025-01-01T01:00:00Z',
  role: 'lead',
  text,
  request_id: requestId,
  ...(options ? { options } : {}),
})

const activeQuestion = (questionId: string): Item =>
  makeItem({
    status: 'running',
    question_id: questionId,
    result: { kind: 'needs_input', question: '请选择模型方案', wait_id: questionId },
  })

describe('#950 plain comment vs explicit answer', () => {
  it('keeps a plain ticket comment on the issue channel while the team question waits, leaving its options valid', async () => {
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const { onRefresh } = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    expect(screen.getByRole('button', { name: '方案 A' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeEnabled()
    await user.type(screen.getByLabelText('需求讨论输入框'), 'HEIC 支持反馈：编码缺一个通道')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    // #1145: the standalone ticket page sends by exact (project, issue) —
    // a plain comment never carries the answer identity or fires a reply.
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: 'HEIC 支持反馈：编码缺一个通道' })
    expect(body).not.toHaveProperty('question_id')
    expect(body).not.toHaveProperty('expected_wait_id')
    expect(body).not.toHaveProperty('conversation_id')
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(0)
    expect(onRefresh).toHaveBeenCalled()
    // The question itself stays displayed and answerable.
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('请选择模型方案')
    expect(screen.getByRole('button', { name: '方案 A' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeEnabled()
    expect(screen.getByTestId('send-answer')).toBeEnabled()
  })

  it('answers the shown question only through the explicit free-text gesture, bound to its live ID', async () => {
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/actions')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('需求讨论输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(body).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '方案 B',
      expected_status: 'running',
      expected_wait_id: 'q-heic',
      request_id: expect.stringMatching(/^[A-Za-z0-9_-]+$/),
    })
    expect(body).not.toHaveProperty('question_id')
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/conversations/talk')).toHaveLength(0)
  })

  it('keeps an unknown free-text answer on its original identity and endpoint across a question replacement', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('需求讨论输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // The question is replaced while the receipt is lost: the retry must
    // reconcile the exact original request, never silently reroute it to
    // the new question or resend as a plain comment.
    view.update(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-new'), [
      lead('请选择模型方案', 'q-new', ['方案 A', '方案 B']),
    ])
    expect(screen.getByTestId('intent-pending')).toHaveTextContent('答复')
    expect(screen.getByTestId('send-answer')).toBeEnabled()
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(fetchMock.mock.calls.map(([p]) => p)).toEqual(['/api/actions', '/api/actions'])
    const [first, retry] = fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))
    expect(first).toMatchObject({ action: 'reply', text: '方案 B', expected_wait_id: 'q-old' })
    expect(retry).toEqual(first)
  })

  it('labels the resumed primary action as a reply reconciliation, and the shortcut reconciles the original request after replacement', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('需求讨论输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // While the old reply awaits reconciliation the reconciliation lives in
    // its explicit entry (intent-retry); #953: the main action stays a
    // plain send — a send whose text coincides with the answer still goes
    // to the assistant, never into the reply path.
    expect(screen.getByTestId('intent-retry')).toBeEnabled()
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
    // The question is replaced: the explicit reconcile entry stays, still
    // bound to the original request. #953: Ctrl+Enter is an ordinary send
    // and must not reconcile implicitly — the retry is button-only.
    view.update(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-new'), [
      lead('请选择新模型方案', 'q-new', ['方案 A', '方案 B']),
    ])
    expect(screen.getByTestId('intent-retry')).toBeEnabled()
    await user.click(screen.getByTestId('intent-retry'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(fetchMock.mock.calls.map(([p]) => p)).toEqual(['/api/actions', '/api/actions'])
    const [first, retry] = fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))
    expect(first).toMatchObject({ action: 'reply', text: '方案 B', expected_status: 'running', expected_wait_id: 'q-old' })
    expect(retry).toEqual(first)
  })

  it('keeps the explicit reply-reconcile entry when the question disappears entirely', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('需求讨论输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // The question is gone from the desk: the pending reply must remain
    // explicitly reconcilable on its original identity, not relabelled as
    // a plain comment send.
    view.update(makeConv({ issue_id: '42', continued_discussion: true }), makeItem({ status: 'available' }))
    expect(screen.queryByTestId('send-answer')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '核对原答复' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '核对原答复' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [first, retry] = fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))
    expect(first).toMatchObject({ action: 'reply', expected_status: 'running', expected_wait_id: 'q-old' })
    expect(retry).toEqual(first)
  })

})
