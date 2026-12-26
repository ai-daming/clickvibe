import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { useState } from 'react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import { normalizeConvView } from './lib/derive'
import { resetPendingWritesForTest } from './components/intakeOperation'
import type { ConvView } from './api/types'

// #953: a private talk whose outcome is unknown keeps the draft. History
// text and attachment names also match older lines or identical messages
// sent from another entry point, so they never settle this send; only the
// matching POST receipt does. The user decides after an explicit check.

afterEach(() => {
  resetPendingWritesForTest()
  vi.unstubAllGlobals()
})

let seq = 0

function continuedConv(patch: Partial<ConvView> = {}): ConvView {
  seq += 1
  return normalizeConvView(makeConv({
    id: `c-refscope-${seq}`,
    issue_id: '42',
    continued_discussion: true,
    issues: [{ id: '42', url: 'https://github.com/acme/demo/issues/42', at: '2025-01-01T00:00:00Z' }],
    ...patch,
  }))
}

function renderChat(conv: ConvView, readIntakeSnapshot?: (id: string) => Promise<ConvView | undefined>) {
  // Like the intake harness: after an explicit check the pane renders the
  // verified snapshot, so the pending state resolves against what the desk
  // actually shows.
  function Desk({ snapshot }: { snapshot: ConvView }) {
    const [checked, setChecked] = useState<{ origin: ConvView; view: ConvView }>()
    const read = async (id: string) => {
      const view = await (readIntakeSnapshot ?? (async () => undefined))(id)
      if (view) setChecked({ origin: snapshot, view })
      return view
    }
    return <ChatPane conv={checked?.origin === snapshot ? checked.view : snapshot} item={makeItem()} modelEnabled
      actionBusy={false} onActionBusyChange={vi.fn()} approveIntent={{ current: null }} onConflict={vi.fn()}
      onApprovalError={vi.fn()} onRefresh={vi.fn()} readIntakeSnapshot={read} />
  }
  return render(<Desk snapshot={conv} />)
}

function fill(input: HTMLElement, value: string, file?: File) {
  fireEvent.change(input, { target: { value } })
  if (file) fireEvent.paste(input, { clipboardData: { files: [file], items: [] } })
}

const disabled = () => jsonResponse({
  error: '需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；本条消息已保留在会话中，恢复后可继续。已有工单仍可查看和讨论',
  phase: 'discuss',
}, 503)

describe('#953 unknown private talk outcomes keep the draft', () => {
  it('does not mistake the previous same-text message with the same attachment name for this receipt', async () => {
    // The history already holds the identical line from an earlier send:
    // matching text and names cannot prove the new send was journaled.
    const conv = continuedConv({
      messages: [{
        id: 'm-old', seq: 1, at: '2025-01-01T00:00:00Z', role: 'user', text: '再看下这个附件',
        attachments: [{ id: 'old', name: 'shot.png', ref: '/api/conversations/old/materials/old' }],
      }],
    })
    const fetchMock = vi.fn(async () => disabled())
    vi.stubGlobal('fetch', fetchMock)
    // The check finds no new message at all — nothing was journaled.
    const read = vi.fn(async () => conv)
    const user = userEvent.setup()
    renderChat(conv, read)
    fill(screen.getByLabelText('需求讨论输入框'), '再看下这个附件', new File(['shot'], 'shot.png'))
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    // Draft and file survive: the older identical line is not this receipt.
    // Pending materials stay locked until the user's explicit decision.
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('再看下这个附件')
    expect(screen.getByRole('button', { name: '移除 shot.png' })).toBeDisabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    // The user's explicit decision releases the composer: the text stays
    // editable so resending remains their own deliberate action.
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('再看下这个附件')
    expect(screen.getByRole('button', { name: '移除 shot.png' })).toBeEnabled()
    expect(screen.queryByRole('button', { name: '核对原操作' })).not.toBeInTheDocument()
  })

  it('keeps the draft when another entry added the same text between the snapshot and the check', async () => {
    const conv = continuedConv()
    const foreign = normalizeConvView({ ...conv, messages: [{
      id: 'm-foreign', seq: 1, at: '2025-01-02T00:00:00Z', role: 'user', text: '跟进一下',
    }] })
    const fetchMock = vi.fn(async () => disabled())
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(conv, async () => foreign)
    fill(screen.getByLabelText('需求讨论输入框'), '跟进一下')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    // Navigating away and back restores the unsent copy alongside the
    // foreign history line; nothing settles automatically.
    view.rerender(
      <ChatPane
        conv={foreign}
        item={makeItem()}
        modelEnabled
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={vi.fn()}
        readIntakeSnapshot={async () => foreign}
      />,
    )
    expect(await screen.findByRole('button', { name: '核对原操作' })).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('跟进一下')
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('跟进一下')
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('still settles automatically on the matching POST receipt', async () => {
    const conv = continuedConv()
    const fetchMock = vi.fn(async () => jsonResponse({ conversation_id: conv.id, reply: '已收到' }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv)
    fill(screen.getByLabelText('需求讨论输入框'), '成功送达的消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    expect(screen.queryByRole('button', { name: '核对原操作' })).not.toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('keeps the draft when the check read itself fails', async () => {
    const conv = continuedConv()
    const fetchMock = vi.fn(async () => disabled())
    vi.stubGlobal('fetch', fetchMock)
    const read = vi.fn(async () => {
      throw new Error('读取失败')
    })
    const user = userEvent.setup()
    renderChat(conv, read)
    fill(screen.getByLabelText('需求讨论输入框'), '核对失败也要保留')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/暂时无法核对原会话的发送讨论消息/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('核对失败也要保留')
  })

  it('treats a bare 499 cancellation as unconfirmed and keeps the draft for the explicit check', async () => {
    const conv = continuedConv()
    const recorded = normalizeConvView({ ...conv, round: { state: 'running' as const, seq: 1 } })
    const fetchMock = vi.fn(async () => jsonResponse({ error: '本条消息已记录，本次等待被取消' }, 499))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv, async () => recorded)
    fill(screen.getByLabelText('需求讨论输入框'), '排队后被取消的消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('排队后被取消的消息')
    // While the round is still running, checking reports it truthfully.
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/原会话仍在处理/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('排队后被取消的消息')
  })

  // A 2xx whose body lacks or mismatches the conversation receipt does not
  // prove failure: the write may already be journaled, so the draft stays
  // behind the explicit check instead of unlocking an immediate resend.
  it.each([
    ['missing', {}],
    ['mismatched', { conversation_id: 'c-someone-else' }],
  ] as const)('keeps the draft when a 2xx talk receipt has a %s conversation_id', async (_name, body) => {
    const conv = continuedConv()
    const fetchMock = vi.fn(async () => jsonResponse(body))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv, async () => conv)
    fill(screen.getByLabelText('需求讨论输入框'), '回执不完整的消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('回执不完整的消息')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('回执不完整的消息')
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('回执不完整的消息')
    expect(screen.queryByRole('button', { name: '核对原操作' })).not.toBeInTheDocument()
    // The send itself is never retried automatically.
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('keeps the draft when a 2xx talk response is not parseable JSON', async () => {
    // The generic read-back already turns a non-JSON 2xx body into a 2xx
    // ApiError, which the write classifies as an unknown outcome.
    const conv = continuedConv()
    const fetchMock = vi.fn(async () => new Response('<html>gateway</html>', {
      status: 200, headers: { 'Content-Type': 'text/html' },
    }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv)
    fill(screen.getByLabelText('需求讨论输入框'), '返回体损坏的消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('返回体损坏的消息')
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})
