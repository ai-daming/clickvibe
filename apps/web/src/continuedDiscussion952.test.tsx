import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import { normalizeConvView } from './lib/derive'
import type { ConvView } from './api/types'

// #952: everything below is gated on the server-advertised
// continued_discussion flag. When the server omits it, the bound
// conversation keeps the legacy single-issue routes and behaviour
// (issue-comment composer only, no repeated start).

afterEach(() => {
  vi.unstubAllGlobals()
})

function renderChat(conv: ConvView, item = makeItem(), options: { onOpenIssue?: (project: string, issue: string) => void } = {}) {
  const onRefresh = vi.fn()
  const view = render(
    <ChatPane
      conv={conv}
      item={item}
      modelEnabled={true}
      actionBusy={false}
      onActionBusyChange={vi.fn()}
      approveIntent={{ current: null }}
      onConflict={vi.fn()}
      onApprovalError={vi.fn()}
      onRefresh={onRefresh}
      readIntakeSnapshot={async () => undefined}
      onOpenIssue={options.onOpenIssue}
    />,
  )
  return { ...view, onRefresh }
}

// Unique conversation ids keep the module-level pending-write store
// isolated between tests.
let seq = 0
function continuedConv(patch: Partial<ConvView> = {}): ConvView {
  seq += 1
  return normalizeConvView(makeConv({
    id: `c-continued-${seq}`,
    issue_id: '42',
    continued_discussion: true,
    issues: [
      { id: '42', url: 'https://github.com/acme/demo/issues/42', at: '2025-01-01T00:00:00Z' },
      { id: '43', at: '2025-01-02T00:00:00Z' },
    ],
    ...patch,
  }))
}

describe('#952 legacy behaviour without the flag', () => {
  it('keeps the issue-only composer and no start button on a bound conversation', () => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    renderChat(makeConv({ id: 'c-legacy', issue_id: '42', dev_round: 'r-legacy' }))
    expect(screen.queryByTestId('composer-target')).not.toBeInTheDocument()
    // A valid dev_round alone never revives the start button in legacy mode.
    expect(screen.queryByTestId('start-development')).not.toBeInTheDocument()
    expect(screen.getByLabelText('开发对话输入框')).toBeInTheDocument()
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('does not show associations when the server omits the issues field', () => {
    renderChat(makeConv({ id: 'c-legacy-issues', issue_id: '42' }))
    expect(screen.queryByTestId('conv-issues')).not.toBeInTheDocument()
  })
})

describe('#952 continued discussion opt-in', () => {
  it('shows the server-verified associations read-only, with the legacy issue marked current, and fetches nothing', () => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    renderChat(continuedConv())
    const list = screen.getByTestId('conv-issues')
    expect(list).toHaveTextContent('#42（当前）')
    expect(list).toHaveTextContent('#43')
    const current = screen.getByRole('link', { name: '关联工单 #42（当前）' })
    expect(current).toHaveAttribute('href', 'https://github.com/acme/demo/issues/42')
    expect(current).toHaveAttribute('target', '_blank')
    // No URL: rendered as read-only text, never an inferred link.
    expect(screen.queryByRole('link', { name: /#43/ })).not.toBeInTheDocument()
    // Read-only display never issues writes or lookups by itself.
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('navigates to an association through the existing read-only project+issue entry', async () => {
    const user = userEvent.setup()
    const onOpenIssue = vi.fn()
    renderChat(continuedConv({ issues: [{ id: '42' }, { id: '43' }] }), makeItem(), { onOpenIssue })
    await user.click(screen.getByRole('button', { name: '关联工单 #43，查看工单' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '43')
  })

  it('sends a private continued message to the conversation endpoint, never as an issue comment', async () => {
    const user = userEvent.setup()
    const conv = continuedConv()
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ conversation_id: conv.id, reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv)
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    const input = screen.getByLabelText('需求讨论输入框')
    await user.type(input, '追问：测试覆盖了哪些平台？')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    // No files: the private send is a plain JSON POST.
    const payload = JSON.parse(String(fetchMock.mock.calls[0]![1]?.body))
    expect(payload).toMatchObject({ project: 'demo', conversation_id: conv.id, text: '追问：测试覆盖了哪些平台？' })
    expect(payload).not.toHaveProperty('issue')
  })

  it('keeps the retryable input and continuation when the discussion service fails', async () => {
    const user = userEvent.setup()
    const conv = continuedConv()
    const fetchMock = vi.fn(async () => {
      throw new TypeError('Failed to fetch')
    })
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv)
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    const input = screen.getByLabelText('需求讨论输入框')
    await user.type(input, '结果未确认的追问')
    await user.click(screen.getByRole('button', { name: '发送' }))
    // Unknown outcome: the pending write stays reconcilable and the typed
    // input survives; the explicit issue operations and records remain usable.
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(input).toHaveValue('结果未确认的追问')
    // Issue-side explicit operations stay reachable (header menu).
    expect(screen.getByRole('button', { name: '更多操作' })).toBeEnabled()
  })

  it('separates the composer content when switching between the private thread and the work item', async () => {
    const user = userEvent.setup()
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    renderChat(continuedConv())
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    await user.type(screen.getByLabelText('需求讨论输入框'), '私有内容不能变成公开评论')
    // Switching targets drops composed content: private text must never be
    // sent to the public issue path by a target change.
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    expect(screen.getByLabelText('开发对话输入框')).toHaveValue('')
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('allows a repeated explicit start with the valid round while bound', async () => {
    const user = userEvent.setup()
    const conv = continuedConv({ dev_round: 'r2' })
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      return jsonResponse({
        conversation_id: conv.id,
        reply: '已开工',
        item: { project: 'demo', issue: { id: '42', title: '登录页记住我', body: '' }, status: 'starting', pr: { id: '', branch: '', head: '', base: '' } },
      })
    })
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv)
    const start = screen.getByTestId('start-development')
    expect(start).toBeEnabled()
    await user.click(start)
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    expect(JSON.parse(String(fetchMock.mock.calls[0]![1]?.body))).toMatchObject({
      conversation_id: conv.id,
      round: 'r2',
    })
  })

  it('keeps the issue-comment route as the default target for a bound continued conversation', async () => {
    const user = userEvent.setup()
    const conv = continuedConv()
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    renderChat(conv)
    // Default owner stays issue-side: a plain send is a work-item comment.
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '补充说明')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const payload = JSON.parse(String(fetchMock.mock.calls[0]![1]?.body))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '补充说明' })
    expect(payload).not.toHaveProperty('conversation_id')
  })
})
