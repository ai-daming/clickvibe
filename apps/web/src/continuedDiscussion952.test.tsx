import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import Workspace from './components/Workspace'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import { normalizeConvView } from './lib/derive'
import type { ConvView, Item } from './api/types'

// #952: everything below is gated on the server-advertised
// continued_discussion flag. When the server omits it, the bound
// conversation keeps the legacy single-issue routes and behaviour
// (issue-comment composer only, no repeated start). Under the opt-in the
// ordinary composer belongs to the owner-private conversation_id route; a
// work-item comment requires an explicit target selection and keeps its
// original target while reconciling.

afterEach(() => {
  vi.unstubAllGlobals()
})

let seq = 0

function continuedConv(patch: Partial<ConvView> = {}): ConvView {
  seq += 1
  return normalizeConvView(makeConv({
    id: `c-continued-${seq}`,
    issue_id: '42',
    continued_discussion: true,
    issues: [
      { id: '42', url: 'https://github.com/acme/demo/issues/42', at: '2025-01-01T00:00:00Z' },
      { id: '43', url: 'https://github.com/acme/demo/issues/43', at: '2025-01-02T00:00:00Z' },
    ],
    ...patch,
  }))
}

interface RenderOptions {
  item?: Item
  modelEnabled?: boolean
  readIntakeSnapshot?: (id: string) => Promise<ConvView | undefined>
  onOpenIssue?: (project: string, issue: string) => void
  mountKey?: string | number
  onRefresh?: ReturnType<typeof vi.fn>
}

function pane(conv: ConvView, options: RenderOptions = {}) {
  return (
    <ChatPane
      key={options.mountKey ?? 0}
      conv={conv}
      item={options.item ?? makeItem()}
      modelEnabled={options.modelEnabled ?? true}
      actionBusy={false}
      onActionBusyChange={vi.fn()}
      approveIntent={{ current: null }}
      onConflict={vi.fn()}
      onApprovalError={vi.fn()}
      onRefresh={options.onRefresh ?? vi.fn()}
      readIntakeSnapshot={options.readIntakeSnapshot ?? (async () => undefined)}
      onOpenIssue={options.onOpenIssue}
    />
  )
}

function renderChat(conv: ConvView, options: RenderOptions = {}) {
  const onRefresh = vi.fn()
  const view = render(pane(conv, { ...options, onRefresh }))
  return {
    ...view,
    onRefresh,
    update: (next: ConvView, nextItem?: Item) =>
      view.rerender(pane(next, { ...options, item: nextItem ?? options.item, onRefresh })),
  }
}

function callInit(call: readonly unknown[]): RequestInit | undefined {
  return call[1] as RequestInit | undefined
}

function postedBody(init?: RequestInit) {
  const body = init?.body
  if (body instanceof FormData) return JSON.parse(String(body.get('payload')))
  return JSON.parse(String(body ?? '{}'))
}

function postedFiles(init?: RequestInit) {
  return init?.body instanceof FormData ? init.body.getAll('files') as File[] : []
}

describe('#952 legacy behaviour without the flag', () => {
  it('keeps the issue-only composer, issue comment route and no start button on a bound conversation', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ id: `c-legacy-${++seq}`, issue_id: '42', dev_round: 'r-legacy' }))
    expect(screen.queryByTestId('composer-target')).not.toBeInTheDocument()
    // A valid dev_round alone never revives the start button in legacy mode.
    expect(screen.queryByTestId('start-development')).not.toBeInTheDocument()
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '遗留工单留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const payload = postedBody(callInit(fetchMock.mock.calls[0]!))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '遗留工单留言' })
    expect(payload).not.toHaveProperty('conversation_id')
  })

  it('does not show associations when the server omits the issues field', () => {
    renderChat(makeConv({ id: `c-legacy-issues-${++seq}`, issue_id: '42' }))
    expect(screen.queryByTestId('conv-issues')).not.toBeInTheDocument()
  })

  it('keeps an issue-detail snapshot on the explicit issue-comment route even if the flag is present', async () => {
    const fetchMock = vi.fn(async () => jsonResponse({ ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const external = makeConv({
      id: `issue:demo#42-${++seq}`,
      kind: 'development',
      issue_id: '42',
      continued_discussion: true,
      dev_round: 'r-dev-view',
    })
    renderChat(external)
    expect(screen.queryByTestId('composer-target')).not.toBeInTheDocument()
    expect(screen.queryByTestId('start-development')).not.toBeInTheDocument()
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '工单详情入口的明确留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const payload = postedBody(callInit(fetchMock.mock.calls[0]!))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '工单详情入口的明确留言' })
    expect(payload).not.toHaveProperty('conversation_id')
  })
})

describe('#952 continued discussion opt-in', () => {
  it('shows the server-verified associations read-only, with the legacy issue marked current, and fetches nothing', () => {
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    renderChat(continuedConv(), { onOpenIssue: vi.fn() })
    const list = screen.getByTestId('conv-issues')
    expect(list).toHaveTextContent('#42（当前）')
    expect(list).toHaveTextContent('#43')
    const current = screen.getByRole('link', { name: '关联工单 #42（当前）' })
    expect(current).toHaveAttribute('href', 'https://github.com/acme/demo/issues/42')
    expect(current).toHaveAttribute('target', '_blank')
    const secondaryLink = screen.getByRole('link', { name: '关联工单 #43，在新页面查看' })
    expect(secondaryLink).toHaveAttribute('href', 'https://github.com/acme/demo/issues/43')
    const secondaryEntry = screen.getByRole('button', { name: '关联工单 #43，查看工单' })
    expect(secondaryEntry).toBeEnabled()
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('navigates to an association through the existing read-only project+issue entry', async () => {
    const user = userEvent.setup()
    const onOpenIssue = vi.fn()
    renderChat(continuedConv({ issues: [{ id: '42' }, { id: '43' }] }), { onOpenIssue })
    await user.click(screen.getByRole('button', { name: '关联工单 #43，查看工单' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '43')
  })

  it('defaults a plain send to private conversation_id on entry and after reopening, never as a comment', async () => {
    const conv = continuedConv()
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ conversation_id: conv.id, reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const first = renderChat(conv)
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: '工单留言' })).toHaveAttribute('aria-pressed', 'false')
    expect(screen.getByText('需求讨论 · 私有')).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toBeEnabled()
    await user.type(screen.getByLabelText('需求讨论输入框'), '测试覆盖了哪些平台？')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    await waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    first.unmount()
    // Reopening the bound conversation defaults to the same private target.
    renderChat(conv)
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    await user.type(screen.getByLabelText('需求讨论输入框'), '合并、测试和模型分别如何？')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const bodies = fetchMock.mock.calls.map((call) => postedBody(callInit(call)))
    expect(bodies[0]).toMatchObject({ project: 'demo', conversation_id: conv.id, text: '测试覆盖了哪些平台？' })
    expect(bodies[1]).toMatchObject({ project: 'demo', conversation_id: conv.id, text: '合并、测试和模型分别如何？' })
    for (const body of bodies) {
      expect(body).not.toHaveProperty('issue')
      expect(body).not.toHaveProperty('request_id')
    }
  })

  it('keeps the ordinary private target and unsent input through issue binding', async () => {
    const unbound = normalizeConvView(makeConv({ id: `c-binding-${++seq}` }))
    const bound = continuedConv({ id: unbound.id })
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ conversation_id: unbound.id, reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(unbound)
    await user.type(screen.getByLabelText('需求讨论输入框'), '绑定前的私有输入')
    fireEvent.paste(screen.getByLabelText('需求讨论输入框'), {
      clipboardData: { files: [new File(['p'], 'before-binding.txt')] },
    })
    view.update(bound)
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.queryByLabelText('开发对话输入框')).not.toBeInTheDocument()
    const input = screen.getByLabelText('需求讨论输入框')
    expect(input).toHaveValue('绑定前的私有输入')
    expect(screen.getByRole('button', { name: '移除 before-binding.txt' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const payload = postedBody(callInit(fetchMock.mock.calls[0]!))
    expect(payload).toMatchObject({ project: 'demo', conversation_id: unbound.id, text: '绑定前的私有输入' })
    expect(payload).not.toHaveProperty('issue')
    expect(payload).not.toHaveProperty('request_id')
  })

  it('requires explicit work-item selection and keeps private drafts/attachments from crossing targets', async () => {
    const conv = continuedConv()
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv)
    const privateInput = screen.getByLabelText('需求讨论输入框')
    await user.type(privateInput, '私有内容不能变成公开评论')
    fireEvent.paste(privateInput, { clipboardData: { files: [new File(['private'], 'private-only.txt')] } })
    expect(screen.getByRole('button', { name: '移除 private-only.txt' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    const devInput = screen.getByLabelText('开发对话输入框')
    expect(devInput).toHaveValue('')
    expect(screen.queryByRole('button', { name: '移除 private-only.txt' })).not.toBeInTheDocument()
    await user.type(devInput, '工单草稿')
    fireEvent.paste(devInput, { clipboardData: { files: [new File(['issue'], 'issue-only.txt')] } })
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
    expect(screen.queryByRole('button', { name: '移除 issue-only.txt' })).not.toBeInTheDocument()
    expect(fetchMock).not.toHaveBeenCalled()
    // The work-item comment is sent only after this explicit selection.
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    await user.type(screen.getByLabelText('开发对话输入框'), '补充说明')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledOnce())
    const payload = postedBody(callInit(fetchMock.mock.calls[0]!))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '补充说明' })
    expect(payload).not.toHaveProperty('conversation_id')
    expect(payload).not.toHaveProperty('question_id')
  })

  it('keeps an unresolved work-item comment on its issue target and original request id across polling', async () => {
    const conv = continuedConv()
    let calls = 0
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      calls += 1
      if (calls === 1) throw new TypeError('Failed to fetch')
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(conv)
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    const input = screen.getByLabelText('开发对话输入框')
    await user.type(input, '未确认的工单留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByTestId('intent-pending')).toHaveTextContent('工单留言')
    expect(screen.getByRole('button', { name: '工单留言' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '工单留言' })).toBeDisabled()
    // A poll must not move the unresolved operation to the default target.
    view.update(conv, makeItem({ status: 'available' }))
    expect(screen.getByLabelText('开发对话输入框')).toHaveValue('未确认的工单留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const [first, second] = fetchMock.mock.calls.map((call) => postedBody(callInit(call)))
    expect(second).toEqual(first)
    expect(second).toMatchObject({ project: 'demo', issue: '42', text: '未确认的工单留言' })
    expect(second).not.toHaveProperty('conversation_id')
  })

  it('recovers pending private input under the private target after remount and never sends it to the issue', async () => {
    const conv = continuedConv({ id: `c-remount-${++seq}` })
    let sends = 0
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      sends += 1
      const payload = postedBody(init)
      expect(payload).toMatchObject({ project: 'demo', conversation_id: conv.id, text: '网络失败后的私有输入' })
      expect(payload).not.toHaveProperty('issue')
      if (sends === 1) throw new TypeError('Failed to fetch')
      return jsonResponse({ conversation_id: conv.id, reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const read = vi.fn(async () => conv)
    const user = userEvent.setup()
    const first = renderChat(conv, { readIntakeSnapshot: read })
    await user.type(screen.getByLabelText('需求讨论输入框'), '网络失败后的私有输入')
    fireEvent.paste(screen.getByLabelText('需求讨论输入框'), {
      clipboardData: { files: [new File(['p'], 'private.txt')] },
    })
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('网络失败后的私有输入')
    expect(screen.getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
    first.unmount()
    renderChat(conv, { readIntakeSnapshot: read })
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    const input = screen.getByLabelText('需求讨论输入框')
    expect(input).toHaveValue('网络失败后的私有输入')
    expect(input).toBeDisabled()
    expect(screen.getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
    await user.click(screen.getByRole('button', { name: '已核对，继续编辑' }))
    expect(input).toBeEnabled()
    expect(input).toHaveValue('网络失败后的私有输入')
    expect(screen.getByRole('button', { name: '移除 private.txt' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(''))
    expect(read).toHaveBeenCalledOnce()
    expect(postedFiles(callInit(fetchMock.mock.calls[1]!))).toHaveLength(1)
  })

  it('keeps explicit work-item comment and header operations usable while discussion service is disabled', async () => {
    const conv = continuedConv({ dev_round: 'r-service' })
    const item = makeItem({ status: 'running' })
    const fetchMock = vi.fn(async (path: string) => {
      if (path === '/api/conversations/talk') return jsonResponse({ ok: true })
      if (path === '/api/actions') return jsonResponse({ ok: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(conv, { item, modelEnabled: false })
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('alert')).toHaveTextContent('需求讨论暂时不可用')
    expect(screen.getByLabelText('需求讨论输入框')).toBeDisabled()
    expect(screen.getByTestId('start-development')).toBeDisabled()
    expect(screen.getByRole('button', { name: '更多操作' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '暂停' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1))
    expect(postedBody(callInit(fetchMock.mock.calls[0]!))).toMatchObject({ project: 'demo', issue: '42', action: 'pause' })
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    expect(screen.queryByText(/需求讨论暂时不可用/)).not.toBeInTheDocument()
    expect(screen.getByTestId('start-development')).toBeDisabled()
    const devInput = screen.getByLabelText('开发对话输入框')
    expect(devInput).toBeEnabled()
    await user.type(devInput, '服务停用时的明确留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
    const payload = postedBody(callInit(fetchMock.mock.calls[1]!))
    expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '服务停用时的明确留言' })
    expect(payload).not.toHaveProperty('conversation_id')
  })

  it('settles a journaled private message from refreshed history instead of replaying it after a disabled error', async () => {
    const conv = continuedConv({
      id: `c-journaled-${++seq}`,
      messages: [
        {
          id: 'm-old',
          seq: 1,
          at: '2025-01-01T00:00:00Z',
          role: 'user',
          text: '服务停用时保留输入',
          attachments: [{ id: 'old-material', name: 'keep.txt', ref: '/api/conversations/old/materials/old-material' }],
        },
        { id: 'm-a', seq: 2, at: '2025-01-01T00:01:00Z', role: 'assistant', text: '旧回复' },
      ],
    })
    const recorded = normalizeConvView({
      ...conv,
      messages: [
        ...conv.messages,
        {
          id: 'm-new',
          seq: 3,
          at: '2025-01-02T00:00:00Z',
          role: 'user',
          text: '服务停用时保留输入',
          request_id: 'q-journaled-1',
          attachments: [{ id: 'new-material', name: 'keep.txt', ref: '/api/conversations/new/materials/new-material' }],
        },
      ],
    })
    let posts = 0
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe('/api/conversations/talk')
      posts += 1
      if (posts === 1) {
        return new Response(JSON.stringify({
          error: '需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；本条消息已保留在会话中，恢复后可继续。已有工单仍可查看和讨论',
          phase: 'discuss',
        }), { status: 503, headers: { 'Content-Type': 'application/json' } })
      }
      return jsonResponse({ conversation_id: conv.id, reply: '已收到' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const read = vi.fn(async () => recorded)
    const user = userEvent.setup()
    renderChat(conv, { readIntakeSnapshot: read })
    const input = screen.getByLabelText('需求讨论输入框')
    await user.type(input, '服务停用时保留输入')
    fireEvent.paste(input, { clipboardData: { files: [new File(['keep'], 'keep.txt')] } })
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(posts).toBe(1)
    await user.click(screen.getByRole('button', { name: '核对原操作' }))
    expect(await screen.findByText(/原消息已记录在原会话历史中，未重复发送/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
    expect(screen.queryByRole('button', { name: '移除 keep.txt' })).not.toBeInTheDocument()
    expect(posts).toBe(1)
    // Once reconciled, only a new follow-up is sent — the journaled line is not replayed.
    await user.type(screen.getByLabelText('需求讨论输入框'), '恢复后的新问题')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(posts).toBe(2))
    const next = postedBody(callInit(fetchMock.mock.calls[1]!))
    expect(next).toMatchObject({ project: 'demo', conversation_id: conv.id, text: '恢复后的新问题' })
    expect(next).not.toHaveProperty('issue')
  })

  it('does not replay a journaled private message when the conversation is reopened with its accepted history', async () => {
    const conv = continuedConv({ id: `c-reopen-journaled-${++seq}` })
    const recorded = normalizeConvView({
      ...conv,
      messages: [{
        id: 'm-journaled',
        seq: 1,
        at: '2025-01-02T00:00:00Z',
        role: 'user',
        text: '停用期间写入的消息',
      }],
    })
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({
      error: '需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；本条消息已保留在会话中，恢复后可继续。已有工单仍可查看和讨论',
      phase: 'discuss',
    }), { status: 503, headers: { 'Content-Type': 'application/json' } }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const first = renderChat(conv)
    await user.type(screen.getByLabelText('需求讨论输入框'), '停用期间写入的消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    first.unmount()
    renderChat(recorded, { readIntakeSnapshot: async () => recorded })
    expect(await screen.findByText(/原消息已记录在原会话历史中，未重复发送/)).toBeVisible()
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
    expect(screen.queryByText(/结果未确认/)).not.toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('keeps an explicit issue draft and target when a pending private send is later confirmed by history', async () => {
    const conv = continuedConv({ id: `c-late-private-${++seq}` })
    const recorded = normalizeConvView({
      ...conv,
      messages: [{
        id: 'm-journaled-late',
        seq: 1,
        at: '2025-01-02T00:00:00Z',
        role: 'user',
        text: '私有已落盘消息',
        request_id: 'q-journaled-late',
      }],
    })
    const fetchMock = vi.fn(async () => new Response(JSON.stringify({
      error: '需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；本条消息已保留在会话中，恢复后可继续。已有工单仍可查看和讨论',
      phase: 'discuss',
    }), { status: 503, headers: { 'Content-Type': 'application/json' } }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(conv)
    await user.type(screen.getByLabelText('需求讨论输入框'), '私有已落盘消息')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    await user.click(screen.getByRole('button', { name: '工单留言' }))
    const issueInput = screen.getByLabelText('开发对话输入框')
    await user.type(issueInput, '工单草稿保留')
    view.update(recorded)
    await waitFor(() => expect(screen.getByLabelText('开发对话输入框')).toHaveValue('工单草稿保留'))
    expect(screen.getByRole('button', { name: '工单留言' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'false')
    expect(fetchMock).toHaveBeenCalledOnce()
    await user.click(screen.getByRole('button', { name: '私有需求讨论' }))
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('')
    expect(screen.getByText(/原消息已记录在原会话历史中/)).toBeVisible()
    expect(fetchMock).toHaveBeenCalledOnce()
  })

  it('allows repeated explicit start with the current valid round and gates duplicate/stale starts', async () => {
    const conv = continuedConv({ dev_round: 'r2' })
    let starts = 0
    let release!: (response: Response) => void
    const pending = new Promise<Response>((resolve) => { release = resolve })
    const turn = {
      conversation_id: conv.id,
      reply: '已开工',
      item: {
        project: 'demo',
        issue: { id: '42', title: '登录页记住我', body: '' },
        status: 'starting',
        pr: { id: '', branch: '', head: '', base: '' },
      },
    }
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      starts += 1
      expect(postedBody(init).conversation_id).toBe(conv.id)
      if (starts === 1) return pending
      return jsonResponse(turn)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const view = renderChat(conv)
    const start = screen.getByTestId('start-development')
    expect(start).toBeEnabled()
    await user.click(start)
    await waitFor(() => expect(starts).toBe(1))
    expect(postedBody(callInit(fetchMock.mock.calls[0]!))).toMatchObject({ conversation_id: conv.id, round: 'r2' })
    expect(start).toBeDisabled()
    await user.click(start)
    expect(starts).toBe(1)
    await act(async () => { release(jsonResponse(turn)) })
    // The settled request stays locked until the conversation supplies its next valid round.
    await waitFor(() => expect(screen.getByTestId('start-development')).toBeDisabled())
    view.update({ ...conv, dev_round: 'r3' })
    await waitFor(() => expect(screen.getByTestId('start-development')).toBeEnabled())
    await user.click(screen.getByTestId('start-development'))
    await waitFor(() => expect(starts).toBe(2))
    expect(postedBody(callInit(fetchMock.mock.calls[1]!))).toEqual({ conversation_id: conv.id, round: 'r3' })
  })
})

describe('#952 explicit feedback to a secondary association through the existing issue entry', () => {
  it('targets the secondary issue explicitly without moving private pending input or replaying it', async () => {
    const convId = `c-workspace-${++seq}`
    const base = continuedConv({
      id: convId,
      issue_id: '42',
      issues: [
        { id: '42', url: 'https://github.com/acme/demo/issues/42', at: '2025-01-01T00:00:00Z' },
        { id: '43', url: 'https://github.com/acme/demo/issues/43', at: '2025-01-02T00:00:00Z' },
      ],
    })
    const item42 = makeItem({ issue: { id: '42', title: '登录页记住我', body: '正文' }, status: 'running' })
    const item43 = makeItem({ issue: { id: '43', title: '次级关联工单', body: '次级正文' }, status: 'available' })
    const writes: Array<{ path: string; payload: Record<string, unknown> }> = []
    let privateAttempts = 0
    const fetchMock = vi.fn(async (raw: string, init?: RequestInit) => {
      const u = new URL(raw, 'http://localhost')
      const path = u.pathname
      if ((init?.method ?? 'GET') === 'POST') {
        const payload = postedBody(init)
        writes.push({ path, payload })
        if (path === '/api/conversations/talk' && payload.conversation_id === convId) {
          privateAttempts += 1
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      }
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/status') return jsonResponse({ projects: [] })
      if (path === '/api/conversations') return jsonResponse({ conversations: [base] })
      if (path === `/api/conversations/${convId}`) return jsonResponse(base)
      if (path === '/api/items') return jsonResponse({ items: [item42, item43] })
      if (path === '/api/issues/discussion') {
        const issue = u.searchParams.get('issue')
        if (issue === '42') {
          return jsonResponse({ project: 'demo', issue_id: '42', id: 'issue:demo#42', kind: 'development', messages: [], item: item42 })
        }
        if (issue === '43') {
          return jsonResponse({ project: 'demo', issue_id: '43', id: 'issue:demo#43', kind: 'development', messages: [], item: item43 })
        }
        return jsonResponse({ error: 'not found' }, 404)
      }
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/logs') return jsonResponse({ events: [], complete: true })
      return jsonResponse({})
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    const privateInput = await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    await user.type(privateInput, '私有停用输入只属于 #42')
    fireEvent.paste(privateInput, { clipboardData: { files: [new File(['p'], 'private-only.txt')] } })
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    expect(privateAttempts).toBe(1)
    // The secondary association opens the existing read-only issue entry (explicit target).
    await user.click(screen.getByRole('button', { name: '关联工单 #43，查看工单' }))
    const issueInput = await screen.findByLabelText('开发对话输入框')
    expect(screen.queryByTestId('composer-target')).not.toBeInTheDocument()
    expect(issueInput).toHaveValue('')
    expect(screen.queryByRole('button', { name: '移除 private-only.txt' })).not.toBeInTheDocument()
    expect(screen.queryByText(/私有停用输入只属于 #42/)).not.toBeInTheDocument()
    await user.type(issueInput, '明确反馈给次级工单 #43')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(writes.some((w) => w.payload.text === '明确反馈给次级工单 #43')).toBe(true))
    const feedback = writes.find((w) => w.payload.text === '明确反馈给次级工单 #43')!
    expect(feedback.path).toBe('/api/conversations/talk')
    expect(feedback.payload).toMatchObject({ project: 'demo', issue: '43', text: '明确反馈给次级工单 #43' })
    expect(feedback.payload).not.toHaveProperty('conversation_id')
    expect(feedback.payload.request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(privateAttempts).toBe(1)
    // Returning to the original conversation recovers the pending private input under the private target.
    await user.click(screen.getByRole('button', { name: /#42 登录页记住我/ }))
    const restored = await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByRole('button', { name: '私有需求讨论' })).toHaveAttribute('aria-pressed', 'true')
    expect(restored).toHaveValue('私有停用输入只属于 #42')
    expect(restored).toBeDisabled()
    expect(screen.getByRole('button', { name: '移除 private-only.txt' })).toBeDisabled()
    expect(writes.filter((w) => w.payload.conversation_id === convId)).toHaveLength(1)
  })
})
