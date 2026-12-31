import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import { resetPendingWritesForTest } from './components/intakeOperation'
import SafeMarkdown from './components/SafeMarkdown'
import type { DetailReadSignal } from './components/chatIssueState'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import { act } from 'react'

afterEach(() => {
  vi.unstubAllGlobals()
  resetPendingWritesForTest()
})

function renderChat(conv = makeConv(), item?: ReturnType<typeof makeItem>, options: { standalone?: boolean } = {}) {
  const callbacks = {
    onRefresh: vi.fn(), readIntakeSnapshot: vi.fn(), onActionBusyChange: vi.fn(), onConflict: vi.fn(), onApprovalError: vi.fn(), onLocate: vi.fn(),
  }
  const approveIntent = { current: null }
  let startedSeq = 0
  let lastRead: DetailReadSignal | null = null
  let currentConv = conv
  let currentItem = item
  const detailRead = () => ({ started: () => startedSeq, last: lastRead })
  const pane = (nextConv: typeof conv, nextItem = currentItem) => (
    <ChatPane
      conv={nextConv}
      item={nextItem}
      // #1145: a bound conv rendered with its item exercises the ticket
      // execution surfaces, which now live only on the standalone
      // (project, issue) ticket work page; requirements-conversation cases
      // opt out explicitly with { standalone: false }.
      standalone={options.standalone ?? !!(nextConv.issue_id && nextItem)}
      modelEnabled
      actionBusy={false}
      approveIntent={approveIntent}
      detailRead={detailRead()}
      {...callbacks}
    />
  )
  const view = render(pane(conv))
  const rerender = () => view.rerender(pane(currentConv, currentItem))
  return {
    ...callbacks,
    update: (nextConv: typeof conv, nextItem = item) => {
      currentConv = nextConv
      currentItem = nextItem
      rerender()
    },
    readStarted: () => {
      startedSeq += 1
    },
    readSucceeded: (signal: Partial<DetailReadSignal> = {}) => {
      const seq = signal.seq ?? ++startedSeq
      startedSeq = Math.max(startedSeq, seq)
      lastRead = {
        project: signal.project ?? currentConv.project,
        issue: signal.issue ?? currentConv.issue_id ?? currentItem?.issue.id ?? '42',
        seq,
      }
      rerender()
    },
  }
}

describe('ChatPane: no-fragmentation flow', () => {
  it('keeps one composer after issue binding and sends requirements talk on the original conversation', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      const body = JSON.parse(String(init?.body))
      // #953: ordinary input only reaches the conversation's assistant —
      // never a ticket comment, never an issue-scoped write.
      expect(body).not.toHaveProperty('issue')
      expect(body).toMatchObject({ project: 'demo', conversation_id: 'c1', text: '继续补充一个边界情况' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem()
    const conv = makeConv({ issue_id: '42', continued_discussion: true, messages: [{ at: '2025-01-01T01:00:00Z', role: 'assistant', text: '已建单' }] })
    const user = userEvent.setup()
    renderChat(conv, item, { standalone: false })
    // The composer is still there — no hidden input, no forced tab jump.
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    expect(screen.getByTestId('issue-divider')).toHaveTextContent('已创建 Issue #42')
    await user.type(screen.getByLabelText('需求讨论输入框'), '继续补充一个边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('shows the draft card with duplicates, gating new-issue confirmation on the ack and keeping unsent text', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/confirm')
      expect(JSON.parse(String(init?.body))).toMatchObject({ conversation_id: 'c1', version: 2, ack: ['7'] })
      return jsonResponse({ issue: { id: '42', title: '', body: '' } })
    })
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({
      messages: [{ at: '', role: 'assistant', text: '', draft_version: 2 }],
      drafts: [
        {
          version: 2,
          title: '加导出按钮',
          body: '契约正文',
          at: '',
          duplicates: [{ id: '7', title: '相似的旧需求' }],
        },
      ],
    })
    const user = userEvent.setup()
    const view = renderChat(conv)
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '尚未发送的补充' } })
    expect(screen.getByTestId('draft-card')).toHaveTextContent('草稿 v2')
    expect(screen.getByTestId('draft-card')).toHaveTextContent('相似的旧需求')
    // No ack → confirm is disabled and no request is sent.
    await user.click(screen.getByTestId('draft-confirm-new'))
    expect(fetchMock).not.toHaveBeenCalled()
    expect(screen.getByLabelText('已核对相似 Issue，确认为不同需求')).not.toBeChecked()
    await user.click(screen.getByLabelText('已核对相似 Issue，确认为不同需求'))
    await user.click(screen.getByTestId('draft-confirm-new'))
    expect(await screen.findByText(/已收到 Issue #42 的回执/)).toBeVisible()
    expect(screen.getByTestId('draft-confirm-new')).toBeDisabled()
    view.update({ ...conv, issue_id: '42', continued_discussion: true })
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('尚未发送的补充')
  })

  it('adds a pasted file to the pending list after binding', () => {
    renderChat(makeConv({ issue_id: '42', continued_discussion: true }), makeItem(), { standalone: false })
    const input = screen.getByLabelText('需求讨论输入框')
    const file = new File(['log'], 'trace.txt', { type: 'text/plain' })
    fireEvent.paste(input, {
      clipboardData: { files: [file], items: [], getData: () => '' },
    })
    expect(screen.getByText(/trace\.txt/)).toBeInTheDocument()
    expect(screen.getByText(/1 项 ·/)).toBeInTheDocument()
  })

  it('sends start development with the round token when convergent', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/conversations/start')
        expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r1' })
        return jsonResponse({ conversation_id: 'c1', reply: '' })
      }),
    )
    const conv = makeConv({ dev_round: 'r1', messages: [{ at: '', role: 'assistant', text: '需求收敛' }] })
    const user = userEvent.setup()
    renderChat(conv)
    await user.click(screen.getByRole('button', { name: '开始开发' }))
    await vi.waitFor(() => expect(vi.mocked(fetch)).toHaveBeenCalled())
  })
})

describe('ChatPane: decision cards', () => {
  it('binds approval to the exact candidate head the user saw', async () => {
    const item = makeItem({ status: 'approval', pr: { id: 'p1', branch: 'b', head: 'abc123def456', base: 'base' } })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        const body = JSON.parse(String(init?.body))
        expect(body).toMatchObject({ project: 'demo', issue: '42', action: 'approve', head: 'abc123def456', expected_status: 'approval' })
        return jsonResponse({ ok: true })
      }),
    )
    const conv = makeConv({ issue_id: '42' })
    const user = userEvent.setup()
    renderChat(conv, item)
    expect(screen.getByTestId('delivery-approval-card')).toHaveTextContent('abc123def4')
    await user.click(screen.getByRole('button', { name: '批准交付' }))
    await vi.waitFor(() => {
      expect(vi.mocked(fetch)).toHaveBeenCalledTimes(1)
      expect(JSON.parse(String(vi.mocked(fetch).mock.calls[0][1]?.body)).head).toBe('abc123def456')
    })
  })

  it('shows the current body separately from the proposal title, body diff and reason', async () => {
    const conv = makeConv({ issue_id: '42' })
    const base = makeItem({ issue: { id: '42', title: '当前标题', body: '当前正文' } })
    const user = userEvent.setup()
    const view = renderChat(conv, base)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    const body = screen.getByRole('tabpanel', { name: '工单正文' })
    expect(within(body).getByRole('heading', { name: '当前标题' })).toBeVisible()
    expect(within(body).getByText('当前正文')).toBeVisible()
    expect(within(body).queryByTestId('decision-proposal')).not.toBeInTheDocument()

    const long = 'long-unbroken-' + 'x'.repeat(220)
    view.update(conv, makeItem({
      issue: { id: '42', title: '当前标题', body: '当前正文' },
      proposal: { title: '建议标题', body: `新正文\n${long}`, reason: '补充验收边界', digest: 'd0', id: 'p9' },
    }))
    const card = within(body).getByTestId('decision-proposal')
    expect(card).toHaveTextContent('当前标题')
    expect(card).toHaveTextContent('建议标题')
    expect(card).toHaveTextContent('当前正文')
    expect(card).toHaveTextContent('补充验收边界')
    expect(within(card).getByText(new RegExp(long))).toBeVisible()
    expect(within(card).getByRole('button', { name: '采纳修改' })).toBeEnabled()
    expect(within(card).getByRole('button', { name: '拒绝修改' })).toBeEnabled()
    for (const pre of card.querySelectorAll('pre')) {
      expect(pre.className).toContain('whitespace-pre-wrap')
      expect(pre.className).toContain('break-words')
    }
  })

  it('submits the proposal id on adopt and reject and blocks a repeat while the old proposal is still displayed', async () => {
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const user = userEvent.setup()
    const view = renderChat(conv, item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    const [path, init] = fetchMock.mock.calls[0]
    expect(path).toBe('/api/issues/body')
    expect(JSON.parse(String(init?.body))).toEqual({
      project: 'demo', issue: '42', accept: true, digest: 'p9', request_id: expect.any(String),
    })
    expect(view.onRefresh).toHaveBeenCalled()
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()
    // The refresh has not replaced the old snapshot yet: the old proposal
    // token stays blocked rather than sending a duplicate write.
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // After the refresh shows the replacement proposal, a fresh explicit
    // click decides that proposal with its own token.
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(screen.queryByText(/已采纳当前提案/)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ accept: false, digest: 'p10' })
  })

  it('hides the adoption notice when the proposal disappears or is replaced', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const user = userEvent.setup()
    const view = renderChat(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    }))
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()

    // Refresh clears the decided proposal: the old message was about p9 and
    // must not linger as if it described an empty or newer state.
    view.update(conv, makeItem({ status: 'needs_input' }))
    expect(screen.queryByText(/已采纳当前提案/)).not.toBeInTheDocument()

    // A later proposal p10 is undecided: the old p9 adoption message must
    // never describe p10 as already accepted.
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(screen.queryByText(/已采纳当前提案/)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
  })

  it('does not fall back to the issue digest when a proposal has no version id', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0' },
    })
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.getByText(/缺少版本标识/)).toBeVisible()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('refuses an updated proposal without submitting the decision to the replacement', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ error: 'proposal updated' }, 409))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv, item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('未提交到新提案')
    expect(alert).toHaveTextContent('提案已更新')
    expect(view.onRefresh).toHaveBeenCalled()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()

    // A poll/refresh replaces the proposal; the old 409 decision is never
    // replayed automatically. A new explicit click binds the new id.
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(await screen.findByRole('alert')).toHaveTextContent('提案已更新')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ accept: true, digest: 'p10' })
  })

  it('a rejected-while-applying 409 keeps the same token decidable for the explicit read-back recovery', async () => {
    // The Server refused because the proposal is still being written: the
    // answer carries the body-applying phase and the console must neither
    // mark the token obsolete nor block a same-token confirm afterwards.
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(
        jsonResponse(
          { phase: 'body-applying', error: '正文修改正在写入，请先核对写入结果再拒绝' },
          409,
          // The browser reads the phase from this header (the body is
          // cancelled, never awaited); the JSON phase stays for older clients.
          { 'X-Error-Phase': 'body-applying' },
        ),
      )
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv, item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('未执行')
    expect(alert).toHaveTextContent('正在写入')
    expect(view.onRefresh).toHaveBeenCalled()
    // The token is NOT superseded: the same proposal stays decidable.
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()

    // Same-token recovery: an explicit adopt of the still-applying proposal
    // confirms by read-back and succeeds without a new token.
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ accept: true, digest: 'p9' })
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()
  })

  it('treats a failed body decision as unconfirmed and requires a successful reread and acknowledgement before another attempt', async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv, item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('结果未确认')
    expect(alert).toHaveTextContent('不会自动重复写入')
    const first = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(alert).toHaveTextContent(`请求 ID ${first.request_id}`)
    expect(view.onRefresh).toHaveBeenCalled()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    // No reread yet: the acknowledgement stays disabled and cannot unlock.
    const ack = screen.getByRole('button', { name: '已核对，允许重新决定' })
    expect(ack).toBeDisabled()
    await user.click(ack)
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeDisabled()

    // Even a replacement proposal stays blocked until a successful reread
    // of this ticket and the user's explicit confirmation.
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    view.readSucceeded()
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await user.click(screen.getByRole('button', { name: '已核对，允许重新决定' }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ accept: true, digest: 'p10' })
    const second = JSON.parse(String(fetchMock.mock.calls[1][1]?.body))
    expect(second.request_id).not.toBe(first.request_id)
  })

  it('never unlocks a 409 stale proposal through acknowledgement or a late old snapshot', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ error: 'proposal updated' }, 409))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const p9 = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv, p9)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('提案已更新')
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()

    // A successful reread that still returns the refused token cannot make
    // it decidable; there is no acknowledgement path for this old version.
    view.readSucceeded()
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // A newer proposal is decidable on its own token, but a late stale poll
    // returning p9 later still keeps p9 locked.
    const p10 = makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    })
    view.update(conv, p10)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    view.update(conv, p9)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // The real newest p10 returning after the brief stale p9 was never
    // marked old: it is decidable again on its own token.
    view.update(conv, p10)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({
      accept: true, digest: 'p10',
    })
  })

  it('keeps an unknown same-proposal decision locked until this ticket is reread and ignores old polls or other tickets', async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv, item)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    // A poll started before the write must not satisfy the post-write reread.
    view.readStarted()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('结果未确认')
    const first = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(alert).toHaveTextContent(`请求 ID ${first.request_id}`)
    const ack = screen.getByRole('button', { name: '已核对，允许重新决定' })
    expect(ack).toBeDisabled()
    // Old in-flight poll completing after the failure.
    view.readSucceeded({ seq: 1 })
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    // Another ticket's successful detail read.
    view.readSucceeded({ issue: '43' })
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    // Same proposal after a failed or hanging refresh still cannot unlock.
    view.update(conv, item)
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    const refreshes = view.onRefresh.mock.calls.length
    await user.click(screen.getByRole('button', { name: '重新读取工单' }))
    expect(view.onRefresh.mock.calls.length).toBeGreaterThan(refreshes)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()

    // The same ticket's successful detail reread started after the write
    // unlocks the confirmation; the decision is still not resent blindly.
    view.readSucceeded({ issue: '42' })
    expect(screen.getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await user.click(screen.getByRole('button', { name: '已核对，允许重新决定' }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ accept: true, digest: 'p9' })
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body)).request_id).not.toBe(first.request_id)
  })

  it('requires a reread when polling replaces the proposal before the user decides', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv = makeConv({ issue_id: '42' })
    const user = userEvent.setup()
    const view = renderChat(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    }))
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(await screen.findByRole('alert')).toHaveTextContent('提案已更新')
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(fetchMock).not.toHaveBeenCalled()
    // A brief late snapshot of the old p9 is still protected as stale, but
    // it must not erase p10's pending review or let p10 bypass confirmation.
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    view.update(conv, makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '已核对，允许重新决定' }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toMatchObject({ accept: true, digest: 'p10' })
  })

  it('keeps pending proposal state scoped to its own issue when switching to another', async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(makeConv({ issue_id: '42' }), makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    }))
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')

    view.update(
      makeConv({ issue_id: '43' }),
      makeItem({ issue: { id: '43', title: '另一张工单', body: '另一正文' }, status: 'needs_input',
        proposal: { title: '改 43', body: '43 新正文', digest: 'd1', id: 'p43' } }),
    )
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ issue: '43', digest: 'p43' })
  })

  it('keeps an unknown decision scoped to its ticket across switching away and back until its own reread and acknowledgement', async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv42 = makeConv({ issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', issue_id: '43' })
    const item42 = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const item43 = makeItem({
      issue: { id: '43', title: '另一张工单', body: '43 正文' },
      status: 'needs_input',
      proposal: { title: '改 43', body: '43 新正文', digest: 'd1', id: 'p43' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    const first = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(await screen.findByRole('alert')).toHaveTextContent(`请求 ID ${first.request_id}`)

    // Switching away leaves the other ticket fully independent.
    view.update(conv43, item43)
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeEnabled()

    // Returning shows the same original operation and request id, still locked.
    view.update(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    const restored = await screen.findByRole('alert')
    expect(restored).toHaveTextContent('结果未确认')
    expect(restored).toHaveTextContent('原操作：拒绝修改')
    expect(restored).toHaveTextContent(`请求 ID ${first.request_id}`)
    const ack = screen.getByRole('button', { name: '已核对，允许重新决定' })
    expect(ack).toBeDisabled()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeDisabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // Other tickets or another project's same-number issue cannot unlock it.
    view.readSucceeded({ issue: '43' })
    expect(ack).toBeDisabled()
    view.readSucceeded({ project: 'beta', issue: '42' })
    expect(ack).toBeDisabled()

    // This ticket's successful reread enables confirmation, not an automatic retry.
    view.readSucceeded({ project: 'demo', issue: '42' })
    expect(ack).toBeEnabled()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await user.click(ack)
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const second = JSON.parse(String(fetchMock.mock.calls[1][1]?.body))
    expect(second).toMatchObject({ issue: '42', digest: 'p9' })
    expect(second.request_id).not.toBe(first.request_id)
  })

  it('keeps a late unknown outcome on its original ticket after switching away without polluting the new ticket', async () => {
    let rejectPost!: (reason?: unknown) => void
    const parked = new Promise<Response>((_resolve, reject) => { rejectPost = reject })
    const fetchMock = vi.fn()
      .mockReturnValueOnce(parked)
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv42 = makeConv({ issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', issue_id: '43' })
    const item42 = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const item43 = makeItem({
      issue: { id: '43', title: '另一张工单', body: '43 正文' },
      status: 'needs_input',
      proposal: { title: '改 43', body: '43 新正文', digest: 'd1', id: 'p43' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    const first = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    // In flight on #42 must not block #43's own proposal decision.
    view.update(conv43, item43)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ issue: '43', digest: 'p43' })
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()

    await act(async () => {
      rejectPost(new TypeError('Failed to fetch'))
      await parked.catch(() => undefined)
    })
    // The new ticket keeps its own result and shows no trace of #42.
    expect(screen.getByText(/已采纳当前提案/)).toBeVisible()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.queryByText(`请求 ID ${first.request_id}`)).not.toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledTimes(2)

    view.update(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    const restored = await screen.findByRole('alert')
    expect(restored).toHaveTextContent('结果未确认')
    expect(restored).toHaveTextContent(`请求 ID ${first.request_id}`)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
  })

  it('keeps a 409 old proposal locked across switching away and back, even when a stale snapshot returns', async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(jsonResponse({ error: 'proposal updated' }, 409))
      .mockResolvedValueOnce(jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv42 = makeConv({ issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', issue_id: '43' })
    const p9 = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const p10 = makeItem({
      status: 'needs_input',
      proposal: { title: '再改', body: '另一版正文', digest: 'd0', id: 'p10' },
    })
    const other = makeItem({
      issue: { id: '43', title: '另一张工单', body: '43 正文' },
      status: 'needs_input',
      proposal: { title: '改 43', body: '43 新正文', digest: 'd1', id: 'p43' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv42, p9)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('未提交到新提案')

    view.update(conv43, other)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()

    // Returning with the same refused p9 remains locked with no unlock path.
    view.update(conv42, p9)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('提案已更新')
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    view.readSucceeded({ issue: '42' })
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()

    // A fresh p10 is decidable, and leaving/returning with a stale p9 keeps it locked.
    view.update(conv42, p10)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    view.update(conv43, other)
    view.update(conv42, p9)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // Returning to the real newest p10 after that brief stale p9 snapshot
    // must not leave p10 marked superseded: it decides on its own token.
    view.update(conv42, p10)
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({
      project: 'demo', issue: '42', accept: true, digest: 'p10',
    })
  })

  it('keeps a successful decision deduplicated across switching away and back', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const conv42 = makeConv({ issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', issue_id: '43' })
    const item42 = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const item43 = makeItem({
      issue: { id: '43', title: '另一张工单', body: '43 正文' },
      status: 'needs_input',
      proposal: { title: '改 43', body: '43 新正文', digest: 'd1', id: 'p43' },
    })
    const user = userEvent.setup()
    const view = renderChat(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    view.update(conv43, item43)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(screen.queryByText(/已采纳当前提案/)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeEnabled()

    // The stale p9 snapshot still carries the settled token: no repeat write.
    view.update(conv42, item42)
    await user.click(screen.getByRole('tab', { name: '工单正文' }))
    expect(await screen.findByText(/已采纳当前提案/)).toBeVisible()
    expect(screen.getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '拒绝修改' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('keeps comments and delivery approval separate from the body decision', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem({
      status: 'approval',
      pr: { id: 'p1', branch: 'b', head: 'abc123def456', base: 'base' },
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42', continued_discussion: true }), item)
    expect(screen.getByText('工单消息 · 公开')).toBeVisible()
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '请补充验收' } })
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const talkBody = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(talkBody).not.toHaveProperty('accept')
    expect(talkBody).not.toHaveProperty('conversation_id')
    expect(talkBody).toMatchObject({ project: 'demo', issue: '42', text: '请补充验收' })
    await user.click(screen.getByRole('button', { name: '批准交付' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(fetchMock.mock.calls[1][0]).toBe('/api/actions')
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({ action: 'approve', head: 'abc123def456' })
  })

  it('shows the waiting-for-you decision card above the composer', () => {
    const item = makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '请确认范围', wait_id: 'q1' } })
    renderChat(makeConv({ issue_id: '42' }), item)
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('答复后等待领取')
  })
})

describe('ChatPane: more menu', () => {
  it('collects execution actions separately from the composer', async () => {
    const item = makeItem({ status: 'running' })
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), item)
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    const menu = screen.getByRole('menu')
    expect(menu).toHaveTextContent('暂停')
    expect(menu).toHaveTextContent('取消工单')
    expect(within(menu).getByRole('menuitem', { name: '记录部分交付' })).toBeVisible()
  })
})

describe('#835 composer recipients and operation scope', () => {
  it('keeps the private draft when the same conversation binds to an issue', () => {
    const privateConv = makeConv()
    const view = renderChat(privateConv, undefined, { standalone: false })
    expect(screen.getByText('需求讨论 · 私有')).toBeVisible()
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '补充一个边界情况' } })
    fireEvent.paste(input, { clipboardData: { files: [new File(['draft'], 'unsent.txt')], items: [] } })
    view.update({ ...privateConv, issue_id: '42', continued_discussion: true }, makeItem())
    expect(screen.getByText('需求讨论 · 私有')).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('补充一个边界情况')
    expect(screen.getByRole('button', { name: '移除 unsent.txt' })).toBeEnabled()
  })

  it.each([
    ['running', '方案与开发验证'],
    ['running', '独立审查中'],
    ['running', '等待合入'],
    ['available', '待领取'],
    ['starting', '启动中'],
    ['paused', '已暂停'],
    ['approval', '等待批准'],
  ])('routes %s / %s as private conversation talk, never a ticket comment', async (status, stage) => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    renderChat(makeConv({ issue_id: '42', continued_discussion: true }), makeItem({ status, progress: { stage, pulse: '', needs_action: false } }), { standalone: false })
    expect(screen.getByText('需求讨论 · 私有')).toBeVisible()
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '请确认当前进展' } })
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls).toHaveLength(1)
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(body).not.toHaveProperty('issue')
    expect(body).toMatchObject({ project: 'demo', conversation_id: 'c1', text: '请确认当前进展' })
  })

  it.each([['other', '42'], ['demo', '43']])('keeps late failures and attachments out of %s#%s', async (project, issue) => {
    let fail!: (reason: Error) => void
    const fetchMock = vi.fn(() => new Promise<Response>((_, reject) => { fail = reject }))
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), makeItem(), { standalone: false })
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '只属于 demo 的会话消息' } })
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    expect(screen.getByRole('button', { name: '移除 draft.png' })).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    view.update(makeConv({ project, issue_id: issue, continued_discussion: true }), makeItem({
      project, issue: { id: issue, title: '另一张工单', body: '' },
    }))
    await act(async () => fail(new TypeError('Failed to fetch')))
    if (project === 'demo') {
      // Same conversation, different ticket association: the unsent
      // content follows the conversation (#953), so it is kept here.
      expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('只属于 demo 的会话消息')
      // The unresolved send keeps the composer locked for reconciliation,
      // but the content (and the pending attachment) is preserved.
      expect(screen.getByRole('button', { name: '移除 draft.png' })).toBeDisabled()
      expect(screen.getByRole('button', { name: '核对原操作' })).toBeEnabled()
    } else {
      // A different conversation never inherits another conversation's
      // unsent content or late failure.
      expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
      expect(screen.queryByRole('button', { name: '移除 draft.png' })).not.toBeInTheDocument()
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    }
  })

  it('keeps an external issue draft when the server assigns a conversation ID', () => {
    const external = makeConv({ id: 'external', issue_id: '42', kind: 'development', continued_discussion: true })
    const view = renderChat(external, makeItem(), { standalone: false })
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '原工单草稿' } })
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    view.update({ ...external, id: 'server-id' })
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('原工单草稿')
    expect(screen.getByRole('button', { name: '移除 draft.png' })).toBeVisible()
  })

  it('keeps an unconfirmed pause separate from chat and marks the original request for review', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => { throw new TypeError('Failed to fetch') })
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), makeItem())
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '保留原聊天草稿' } })
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    fireEvent.click(screen.getByRole('menuitem', { name: '暂停' }))
    expect(await screen.findByText(/暂停工单结果未确认/)).toBeVisible()
    const [path, init] = fetchMock.mock.calls[0]
    const action = JSON.parse(String(init?.body))
    expect(path).toBe('/api/actions')
    expect(action).toMatchObject({ action: 'pause', expected_status: 'running' })
    expect(action).not.toHaveProperty('text')
    expect(screen.getByText(`请求 ID ${action.request_id}`)).toBeVisible()
    expect(input).toHaveValue('保留原聊天草稿')
    const more = screen.getByRole('button', { name: '更多操作' })
    if (more.getAttribute('aria-expanded') === 'false') fireEvent.click(more)
    const pause = screen.getByRole('menuitem', { name: '暂停' })
    expect(pause).toBeDisabled()
    fireEvent.click(pause)
    expect(view.onRefresh).toHaveBeenCalledOnce()
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it.each(['received', 'unknown'])('submits only the partial delivery explanation when the receipt is %s', async (receipt) => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => {
      if (receipt === 'unknown') throw new TypeError('Failed to fetch')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem({ pr: { id: '7', head: 'candidate-head', branch: 'branch', base: 'dev' } })
    const view = renderChat(makeConv({ issue_id: '42', continued_discussion: true }), item)
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '保留聊天草稿' } })
    const openPartial = () => {
      fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
      fireEvent.click(screen.getByRole('menuitem', { name: '记录部分交付' }))
      return screen.getByLabelText('剩余事项')
    }
    fireEvent.change(openPartial(), { target: { value: '  留待人工复核  ' } })
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '确认记录部分交付' })) })
    expect(view.onRefresh).toHaveBeenCalledOnce()
    const [path, init] = fetchMock.mock.calls[0]
    expect(path).toBe('/api/actions')
    const action = JSON.parse(String(init?.body))
    expect(action).toMatchObject({
      project: 'demo', issue: '42', action: 'partial', text: '留待人工复核',
      expected_status: 'running', head: 'candidate-head', request_id: expect.any(String),
    })
    expect(input).toHaveValue('保留聊天草稿')
    if (receipt === 'received') {
      expect(screen.queryByRole('form', { name: '记录部分交付' })).not.toBeInTheDocument()
      expect(openPartial()).toHaveValue('')
    } else {
      expect(screen.getByLabelText('剩余事项')).toHaveValue('  留待人工复核  ')
      expect(screen.getByText(`请求 ID ${action.request_id}`)).toBeVisible()
      const confirm = screen.getByRole('button', { name: '确认记录部分交付' })
      expect(confirm).toBeDisabled()
      fireEvent.click(confirm)
      view.update(makeConv({ issue_id: '43' }), makeItem({ issue: { id: '43', title: '另一张工单', body: '' } }))
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
      expect(openPartial()).toHaveValue('')
    }
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('answers a question only with text; attachments must go to the conversation first', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    renderChat(makeConv({ issue_id: '42', continued_discussion: true }), makeItem({
      status: 'needs_input',
      result: { kind: 'needs_input', question: '请确认发布区域', wait_id: 'a' },
    }))
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '华东' } })
    fireEvent.paste(input, { clipboardData: { files: [new File(['shot'], 'draft.png', { type: 'image/png' })] } })
    fireEvent.click(screen.getByTestId('send-answer'))
    expect(await screen.findByRole('alert')).toHaveTextContent('答复只发送文字')
    expect(fetchMock).not.toHaveBeenCalled()
    // The text and the attachments survive a refused answer gesture.
    expect(input).toHaveValue('华东')
    expect(screen.getByRole('button', { name: '移除 draft.png' })).toBeEnabled()
    // A plain send delivers them to the ticket channel, never as an answer.
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String((fetchMock.mock.calls[0][1]?.body as FormData).get('payload')))
    expect(body).not.toHaveProperty('conversation_id')
    expect(body).not.toHaveProperty('expected_wait_id')
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: '华东' })
  })
})


describe('#876 execution results and wait identity', () => {
  const conv = makeConv({ issue_id: '42' })
  const conv2 = makeConv({ issue_id: '42', continued_discussion: true })
  const ask = (wait_id: string) => ({ kind: 'needs_input', question: '请确认发布区域', wait_id })

  it.each([
    ['failed', '执行失败', '托管检查超时', ''],
    ['no_changes', '待人工确认', '当前实现已满足验收条件', '无需改动'],
    ['needs_input', '待人工确认', '未记录具体事项', ''],
  ])('shows %s without presenting it as a question', (kind, title, detail, reason) => {
    renderChat(conv, makeItem({ status: 'needs_input', result: { kind, detail, wait_id: 'hold-a' } }))
    const card = screen.getByTestId('decision-result')
    expect(card).toHaveTextContent(title)
    expect(card).toHaveTextContent(detail)
    if (reason) expect(card).toHaveTextContent(reason)
    expect(within(card).getByRole('button', { name: '恢复工单' })).toBeEnabled()
    expect(screen.queryByPlaceholderText('输入答复…')).not.toBeInTheDocument()
    expect(screen.queryByText('等待你答复')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
  })

  it('resumes a no-changes result directly from the card for the displayed wait', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(conv, makeItem({ status: 'needs_input', result: { kind: 'no_changes', wait_id: 'hold-a' } }))
    await userEvent.setup().click(within(screen.getByTestId('decision-result')).getByRole('button', { name: '恢复工单' }))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0][0]).toBe('/api/actions')
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toMatchObject({
      project: 'demo', issue: '42', action: 'resume', expected_status: 'needs_input', expected_wait_id: 'hold-a',
    })
    expect(view.onRefresh).toHaveBeenCalled()
    view.update(conv, makeItem({ status: 'running' }))
    expect(screen.queryByRole('button', { name: '恢复工单' })).not.toBeInTheDocument()
  })

  it('hides recovery for a delivered item with a stale wait', () => {
    renderChat(conv, makeItem({ status: 'needs_input', outcome: 'delivered' }))
    expect(screen.queryByRole('button', { name: '恢复工单' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.queryByRole('menuitem', { name: '恢复' })).not.toBeInTheDocument()
  })

  it.each(['failed', 'no_changes'])('never invents a question for a %s result with stray question text', (kind) => {
    renderChat(conv, makeItem({
      status: 'needs_input',
      result: { kind, detail: '可核实的说明', question: '不应出现的问题', wait_id: 'hold-a' },
    }))
    expect(screen.getByTestId('decision-result')).toHaveTextContent('可核实的说明')
    expect(screen.getByTestId('decision-result')).not.toHaveTextContent('不应出现的问题')
    expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument()
    expect(screen.queryByPlaceholderText('输入答复…')).not.toBeInTheDocument()
  })

  it('keeps automatic waits distinct from human questions and offers no resume', () => {
    renderChat(conv, makeItem({
      status: 'blocked',
      detail: '托管 CI 正在运行',
      wait_kind: 'checks',
      wait_next: '2026-12-24T05:00:00Z',
      result: { kind: 'needs_input', question: '旧问题不应出现', wait_id: 'old-ask' },
    }))
    expect(screen.getByTestId('decision-result')).toHaveTextContent('等待 CI')
    expect(screen.getByTestId('decision-result')).not.toHaveTextContent('旧问题不应出现')
    expect(screen.getByTestId('decision-result')).toHaveTextContent('系统会在条件满足后继续')
    expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.queryByRole('menuitem', { name: '恢复' })).not.toBeInTheDocument()
  })

  it('keeps legacy needs_input proposal operations while binding the current wait', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem({
      status: 'needs_input',
      detail: '等待确认正文修改',
      proposal: { title: '改', body: '新正文', reason: '修正', digest: 'd0', id: 'p9' },
    })
    renderChat(conv2, item)
    expect(screen.getByTestId('decision-result')).toHaveTextContent('待人工确认')
    // #953: an unclassified hold no longer turns the composer into a
    // public reply. The plain send goes to the conversation; the explicit
    // answer and the ticket actions stay separate gestures.
    expect(screen.getByText('工单消息 · 公开')).toBeVisible()
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '说明：保留原正文' } })
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '发送' })) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: '说明：保留原正文' })
    expect(body).not.toHaveProperty('conversation_id')
    expect(body).not.toHaveProperty('action')
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
  })

  it('keeps plain talk and the explicit answer separate when a poll replaces the question', async () => {
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(conv2, makeItem({ status: 'needs_input', result: ask('a') }))
    const input = screen.getByLabelText('需求讨论输入框')
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('请确认发布区域')
    // A plain send never answers the question, whatever wait it saw.
    fireEvent.change(input, { target: { value: '华东' } })
    view.update(conv2, makeItem({ status: 'needs_input', result: ask('b') }))
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '发送' })) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const talk = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(talk).toMatchObject({ project: 'demo', issue: '42', text: '华东' })
    expect(talk).not.toHaveProperty('conversation_id')
    expect(talk).not.toHaveProperty('expected_wait_id')
    expect(talk).not.toHaveProperty('question_id')
    // Answering the replaced question is a separate explicit gesture bound
    // to the wait identity actually shown.
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '选新方案' } })
    await act(async () => { fireEvent.click(screen.getByTestId('send-answer')) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    expect(fetchMock.mock.calls[1][0]).toBe('/api/actions')
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toMatchObject({
      action: 'reply', text: '选新方案', expected_status: 'needs_input', expected_wait_id: 'b',
    })
  })

  it('never turns a failed hold into an invented question or reply', async () => {
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => jsonResponse(path === '/api/conversations/talk' ? { conversation_id: 'c1', reply: '' } : { ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv2, makeItem({
      status: 'needs_input',
      result: { kind: 'failed', detail: '托管检查超时', wait_id: 'failed-hold' },
    }))
    // No question is invented, so there is no answer gesture either.
    expect(screen.queryByTestId('send-answer')).not.toBeInTheDocument()
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '检查服务已恢复' } })
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '发送' })) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String(fetchMock.mock.calls[0][1]?.body))
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: '检查服务已恢复' })
    expect(body).not.toHaveProperty('conversation_id')
    expect(body).not.toHaveProperty('expected_wait_id')
  })

  it('delivers an attachment-only send to the conversation even when a question appears', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(conv2, makeItem())
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.paste(input, { clipboardData: { files: [new File(['log'], 'trace.txt', { type: 'text/plain' })] } })
    // A question appearing mid-edit never reroutes the pending send into
    // an issue write or an answer.
    view.update(conv2, makeItem({ question_id: 'new-question' }))
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '发送' })) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String((fetchMock.mock.calls[0][1]?.body as FormData).get('payload')))
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: '' })
    expect(body).not.toHaveProperty('conversation_id')
    expect(body).not.toHaveProperty('expected_wait_id')
    expect((fetchMock.mock.calls[0][1]?.body as FormData).getAll('files')).toHaveLength(1)
  })

  it('keeps a running Lead question answer on the explicit path and the talk on the thread', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv2, makeItem({ status: 'running', question_id: 'lead-q', result: ask('lead-q') }))
    const input = screen.getByLabelText('需求讨论输入框')
    fireEvent.paste(input, { clipboardData: { files: [new File(['log'], 'trace.txt', { type: 'text/plain' })] } })
    fireEvent.change(input, { target: { value: '华东' } })
    // Plain send goes to the conversation thread, never the ticket.
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: '发送' })) })
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    expect(fetchMock.mock.calls[0][0]).toBe('/api/conversations/talk')
    const body = JSON.parse(String((fetchMock.mock.calls[0][1]?.body as FormData).get('payload')))
    expect(body).toMatchObject({ project: 'demo', issue: '42', text: '华东' })
    expect(body).not.toHaveProperty('conversation_id')
    expect(body).not.toHaveProperty('expected_wait_id')
    expect(body).not.toHaveProperty('question_id')
    expect((fetchMock.mock.calls[0][1]?.body as FormData).getAll('files')).toHaveLength(1)
  })

  it('keeps historical detail and its existing recovery action when there is no result', () => {
    renderChat(conv2, makeItem({ status: 'needs_input', detail: '早期执行记录' }))
    expect(screen.getByTestId('decision-result')).toHaveTextContent('早期执行记录')
    expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument()
    expect(screen.getByLabelText('需求讨论输入框')).toBeEnabled()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
  })

  it('keeps a failed plain send intact across a question replacement', async () => {
    const fetchMock = vi.fn(async () => { throw new TypeError('Failed to fetch') })
    vi.stubGlobal('fetch', fetchMock)
    const view = renderChat(conv2, makeItem({ status: 'needs_input', result: ask('a') }))
    const input = screen.getByLabelText('需求讨论输入框')
    // A plain send with a question shown is one conversation message
    // (text and attachments together) that never answers the question.
    fireEvent.change(input, { target: { value: '华东' } })
    fireEvent.paste(input, { clipboardData: { files: [new File(['log'], 'trace.txt')] } })
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByText(/发送讨论材料（trace\.txt）结果未确认/)).toBeVisible()
    view.update(conv2, makeItem({ status: 'needs_input', result: ask('b') }))
    // The unsent content stays in the composer for the conversation —
    // question replacement does not consume or reroute it.
    expect(screen.getByLabelText('需求讨论输入框')).toBeDisabled()
    expect(screen.getAllByText(/trace\.txt/).length).toBeGreaterThan(0)
    expect(screen.getByRole('button', { name: '核对原操作' })).toBeEnabled()
  })

  it.each(['paused', 'blocked'])('shows consequences and binds the action for %s', async (status) => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv, makeItem(status === 'paused' ? {
      status, detail: '人工暂停', result: { wait_id: 'manual-hold' },
    } : {
      status, detail: '上游调用超时', wait_kind: 'retry', wait_next: '2026-12-24T05:00:00Z',
    }))
    expect(screen.getByTestId('decision-result')).toHaveTextContent(status === 'paused' ? '留言不会恢复工单' : '系统会在条件满足后继续')
    expect(screen.queryByTestId('decision-waiting')).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    const resume = screen.queryByRole('menuitem', { name: '恢复' })
    if (status === 'blocked') {
      expect(screen.queryByRole('button', { name: '恢复工单' })).not.toBeInTheDocument()
      expect(resume).not.toBeInTheDocument()
      return
    }
    expect(screen.getByRole('button', { name: '恢复工单' })).toBeEnabled()
    await act(async () => { fireEvent.click(resume!) })
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toMatchObject({
      action: 'resume', expected_status: 'paused', expected_wait_id: 'manual-hold',
    })
  })

  it('requires reopening a resume menu when the same status gains another wait ID', async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const paused = (wait_id: string) => makeItem({ status: 'paused', result: { wait_id } })
    const view = renderChat(conv, paused('old-hold'))
    const menuButton = screen.getByRole('button', { name: '更多操作' })
    fireEvent.click(menuButton)
    view.update(conv, paused('new-hold'))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeDisabled()
    expect(fetchMock).not.toHaveBeenCalled()
    fireEvent.click(menuButton)
    fireEvent.click(menuButton)
    await act(async () => { fireEvent.click(screen.getByRole('menuitem', { name: '恢复' })) })
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toMatchObject({ expected_wait_id: 'new-hold' })
  })

  it.each(['running', 'needs_input'])('reconciles an unknown %s answer using the original wait ID', async (status) => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => jsonResponse({ ok: true }))
      .mockRejectedValueOnce(new TypeError('Failed to fetch'))
    vi.stubGlobal('fetch', fetchMock)
    const snapshot = (id: string) => makeItem({ status, question_id: status === 'running' ? id : undefined, result: ask(id) })
    const view = renderChat(conv2, snapshot('a'))
    fireEvent.change(screen.getByLabelText('需求讨论输入框'), { target: { value: '华东' } })
    await act(async () => { fireEvent.click(screen.getByTestId('send-answer')) })
    expect(await screen.findByTestId('intent-pending')).toBeVisible()
    view.update(conv2, snapshot('b'))
    await act(async () => { fireEvent.click(screen.getByTestId('send-answer')) })
    const [first, retry] = fetchMock.mock.calls
    expect(first[0]).toBe('/api/actions')
    expect(retry[0]).toBe(first[0])
    expect(JSON.parse(String(first[1]?.body))).toMatchObject({ action: 'reply', expected_wait_id: 'a' })
    expect(JSON.parse(String(retry[1]?.body))).toEqual(JSON.parse(String(first[1]?.body)))
  })
})

describe('Markdown XSS safety', () => {
  it('never turns raw HTML into executable markup', () => {
    render(<SafeMarkdown text={'hello <img src=x onerror=window.__xss=1> <script>window.__xss=1</script> [x](javascript:alert(1))'} />)
    expect(document.querySelectorAll('img').length).toBe(0)
    expect(document.querySelectorAll('script').length).toBe(0)
    expect(screen.getByText(/hello/)).toBeInTheDocument()
    expect(document.querySelector('a[href^="javascript:"]')).toBeNull()
  })
})

describe('#1100 publish receipt pause and recovery', () => {
  const conv = makeConv({ issue_id: '42' })
  const compare = 'https://github.com/ai-daming/clickvibe/compare/dev...clickvibe/ab12?expand=1'

  it('offers the resume entry and direct manual-open link for a paused publish receipt', () => {
    renderChat(conv, makeItem({
      status: 'paused',
      detail: `自动等待 6 次后仍未恢复，已暂停等待人工处理：publish receipt unconfirmed: lookup found no PR。可通过恢复入口继续（系统会先核对实际远端状态再继续交付链，不重复已完成的写入），或取消任务。若确认远端没有该 PR，请从分支 clickvibe/ab12 手动发起 PR（描述含 Refs #42）：${compare}；完成后点击恢复，系统只读核对，不会重复发布`,
    }))
    const card = screen.getByTestId('decision-result')
    expect(card).toHaveTextContent('恢复入口')
    expect(card).toHaveTextContent('手动发起 PR')
    expect(card).toHaveTextContent('Refs #42')
    const link = within(card).getByRole('link', { name: compare })
    expect(link).toHaveAttribute('href', compare)
    expect(link).toHaveAttribute('target', '_blank')
    expect(screen.queryByText('无需人工介入')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '恢复工单' })).toBeEnabled()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.getByRole('menuitem', { name: '恢复' })).toBeEnabled()
  })

  it('keeps the bounded publish verification an automatic wait with no resume entry', () => {
    renderChat(conv, makeItem({
      status: 'blocked',
      detail: '第 1 次自动退避，将于 2026-12-24 05:00:00 +08:00 重试：发布回执未确认：publish receipt unconfirmed: lookup found no PR。',
      wait_kind: 'publish',
      wait_next: '2026-12-23T21:00:00Z',
    }))
    const card = screen.getByTestId('decision-result')
    expect(card).toHaveTextContent('系统会在条件满足后继续')
    expect(card).toHaveTextContent('publish receipt unconfirmed')
    expect(within(card).queryByRole('link')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '恢复工单' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '更多操作' }))
    expect(screen.queryByRole('menuitem', { name: '恢复' })).not.toBeInTheDocument()
  })
})
