import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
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
  it('keeps a forwarded comment on the talk path while the team question waits, leaving its options valid', async () => {
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const { onRefresh } = renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    expect(screen.getByRole('button', { name: '方案 A' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '方案 B' })).toBeEnabled()
    await user.type(screen.getByLabelText('开发对话输入框'), 'HEIC 支持反馈：编码缺一个通道')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    // A supplement carries the wait identity it saw (#876) but is never an
    // answer: no question_id, no reply action.
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: 'HEIC 支持反馈：编码缺一个通道', expected_wait_id: 'q-heic' })
    expect(body).not.toHaveProperty('question_id')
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
    renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('开发对话输入框'), '方案 B')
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
    const view = renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('开发对话输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // The question is replaced while the receipt is lost: the retry must
    // reconcile the exact original request, never silently reroute it to
    // the new question or resend as a plain comment.
    view.update(makeConv({ issue_id: '42' }), activeQuestion('q-new'), [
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
    const view = renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('开发对话输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // While the old reply awaits reconciliation the main action is not a
    // plain send: it is explicitly a reply-reconcile operation, and the
    // help text says so.
    expect(screen.getByRole('button', { name: '核对答复' })).toBeEnabled()
    expect(screen.queryByRole('button', { name: '发送' })).not.toBeInTheDocument()
    expect(screen.getByText('核对答复 · 结果未确认')).toBeInTheDocument()
    // The question is replaced: the labelled reconcile entry stays, still
    // bound to the original request. Ctrl+Enter triggers the same
    // reconciliation as the button — it must not become a plain comment.
    view.update(makeConv({ issue_id: '42' }), activeQuestion('q-new'), [
      lead('请选择新模型方案', 'q-new', ['方案 A', '方案 B']),
    ])
    expect(screen.getByRole('button', { name: '核对答复' })).toBeEnabled()
    fireEvent.keyDown(screen.getByLabelText('开发对话输入框'), { key: 'Enter', ctrlKey: true })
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
    const view = renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    await user.type(screen.getByLabelText('开发对话输入框'), '方案 B')
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('答复')
    // The question is gone from the desk: the pending reply must remain
    // explicitly reconcilable on its original identity, not relabelled as
    // a plain comment send.
    view.update(makeConv({ issue_id: '42' }), makeItem({ status: 'available' }))
    expect(screen.queryByTestId('send-answer')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '核对答复' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '核对答复' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [first, retry] = fetchMock.mock.calls.map(([, init]) => JSON.parse(String(init?.body)))
    expect(first).toMatchObject({ action: 'reply', expected_status: 'running', expected_wait_id: 'q-old' })
    expect(retry).toEqual(first)
  })

  it('refuses to fork an answer while an identical plain comment has an unknown receipt, then reconciles the original comment', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, 'HEIC 支持反馈')
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'note.png', { type: 'image/png' })] } })
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('工单留言')
    const [first] = fetchMock.mock.calls
    const firstPayload = JSON.parse(String((first![1]?.body as FormData).get('payload')))
    // The answer gesture must not skip the unresolved plain comment: it
    // never issues a second request beside the original talk identity.
    await user.click(screen.getByTestId('send-answer'))
    expect(screen.getByRole('alert')).toHaveTextContent('上一条相同内容的工单留言结果未确认')
    expect(fetchMock).toHaveBeenCalledOnce()
    // The ordinary send reconciles the exact original comment: same
    // endpoint, same request id, same payload.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [retryPath, retryInit] = fetchMock.mock.calls[1]
    expect(retryPath).toBe('/api/conversations/talk')
    expect(first![0]).toBe('/api/conversations/talk')
    const retryPayload = JSON.parse(String((retryInit?.body as FormData).get('payload')))
    expect(retryPayload.request_id).toBe(firstPayload.request_id)
    expect(retryPayload).toEqual(firstPayload)
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(0)
  })

  it('keeps an explicit reply with attachments on the original upload identity when the question is replaced during a lost receipt', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-old'), [
      lead('请选择模型方案', 'q-old', ['方案 A', '方案 B']),
    ])
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '方案 B，附截图')
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    await user.click(screen.getByTestId('send-answer'))
    // The files-only upload rides the talk path; its receipt is lost.
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('附件发送')
    const [uploadPath, uploadInit] = fetchMock.mock.calls[0]
    expect(uploadPath).toBe('/api/conversations/talk')
    const uploadPayload = JSON.parse(String((uploadInit?.body as FormData).get('payload')))
    expect(uploadPayload).toMatchObject({ text: '', expected_wait_id: 'q-old' })
    // The question is replaced while the upload receipt is unknown. The
    // reply hold captured with the upload ('running', q-old) no longer
    // matches the shown question: the retry reconciles the original
    // upload (same endpoint and request id) and then blocks the reply
    // text from landing on the new question.
    view.update(makeConv({ issue_id: '42' }), activeQuestion('q-new'), [
      lead('请选择新模型方案', 'q-new', ['方案 A', '方案 B']),
    ])
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [retryPath, retryInit] = fetchMock.mock.calls[1]
    expect(retryPath).toBe('/api/conversations/talk')
    const retryPayload = JSON.parse(String((retryInit?.body as FormData).get('payload')))
    expect(retryPayload.request_id).toBe(uploadPayload.request_id)
    expect(retryPayload.expected_wait_id).toBe('q-old')
    expect(fetchMock.mock.calls.filter(([p]) => p === '/api/actions')).toHaveLength(0)
    expect(screen.getByRole('alert')).toHaveTextContent('工单状态已变化')
    expect(screen.getByTestId('sent-attachments')).toHaveTextContent('draft.png')
  })

  it('delivers the reply body exactly once after a successful attachment upload on an unchanged running question', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '方案 B，附截图')
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    await user.click(screen.getByTestId('send-answer'))
    // Upload succeeds and the question is unchanged: the comparable hold
    // ('running', q-heic) still matches, so the reply text is delivered —
    // exactly once, carrying the original question's status and wait id.
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [uploadPath, replyPath] = fetchMock.mock.calls.map(([p]) => p)
    expect(uploadPath).toBe('/api/conversations/talk')
    expect(replyPath).toBe('/api/actions')
    const uploadPayload = JSON.parse(String((fetchMock.mock.calls[0][1]?.body as FormData).get('payload')))
    expect(uploadPayload).toMatchObject({ text: '', expected_wait_id: 'q-heic' })
    const replyBody = JSON.parse(String(fetchMock.mock.calls[1][1]?.body))
    expect(replyBody).toMatchObject({
      action: 'reply',
      text: '方案 B，附截图',
      expected_status: 'running',
      expected_wait_id: 'q-heic',
    })
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('delivers the reply body exactly once after retrying an attachment upload whose receipt was lost, question unchanged', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), activeQuestion('q-heic'), [
      lead('请选择模型方案', 'q-heic', ['方案 A', '方案 B']),
    ])
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '方案 B，附截图')
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    await user.click(screen.getByTestId('send-answer'))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('附件发送')
    const [uploadPath, uploadInit] = fetchMock.mock.calls[0]
    expect(uploadPath).toBe('/api/conversations/talk')
    const uploadPayload = JSON.parse(String((uploadInit?.body as FormData).get('payload')))
    // The question never changed: the retry reconciles the original
    // upload identity (same endpoint, same request id, same
    // expected_wait_id) and then delivers the reply body once, bound to
    // the original question and status — never a second upload or a
    // second reply.
    await user.click(screen.getByTestId('send-answer'))
    // The reconciled upload lands (2nd call) and the body follows once
    // (3rd, /api/actions) without any further click.
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3))
    const [retryPath, retryInit] = fetchMock.mock.calls[1]
    expect(retryPath).toBe('/api/conversations/talk')
    const retryPayload = JSON.parse(String((retryInit?.body as FormData).get('payload')))
    expect(retryPayload.request_id).toBe(uploadPayload.request_id)
    expect(retryPayload.expected_wait_id).toBe('q-heic')
    const replyBody = JSON.parse(String(fetchMock.mock.calls[2][1]?.body))
    expect(replyBody).toMatchObject({
      action: 'reply',
      text: '方案 B，附截图',
      expected_status: 'running',
      expected_wait_id: 'q-heic',
    })
    expect(fetchMock.mock.calls.map(([p]) => p)).toEqual(['/api/conversations/talk', '/api/conversations/talk', '/api/actions'])
  })
})
