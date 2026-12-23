import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import SafeMarkdown from './components/SafeMarkdown'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

afterEach(() => {
  vi.unstubAllGlobals()
})

function renderChat(conv = makeConv(), item?: ReturnType<typeof makeItem>) {
  const onRefresh = vi.fn()
  render(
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
    />,
  )
  return onRefresh
}

describe('ChatPane: no-fragmentation flow', () => {
  it('keeps one composer after issue binding and sends development talk with project + issue', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/talk')
      const body = JSON.parse(String(init?.body))
      // Dev talk locates by project + issue only; conversation_id is
      // intake-scoped and must not be sent once the issue exists.
      expect(body).not.toHaveProperty('conversation_id')
      expect(body).toMatchObject({ project: 'demo', issue: '42', text: '继续补充一个边界情况' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const item = makeItem()
    const conv = makeConv({ issue_id: '42', messages: [{ at: '2025-01-01T01:00:00Z', role: 'assistant', text: '已建单' }] })
    const user = userEvent.setup()
    renderChat(conv, item)
    // The composer is still there — no hidden input, no forced tab jump.
    expect(screen.getByLabelText('开发对话输入框')).toBeInTheDocument()
    expect(screen.getByTestId('issue-divider')).toHaveTextContent('已创建 Issue #42')
    await user.type(screen.getByLabelText('开发对话输入框'), '继续补充一个边界情况')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('shows the draft card with duplicates, gating new-issue confirmation on the ack', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/conversations/confirm')
        expect(JSON.parse(String(init?.body))).toMatchObject({ conversation_id: 'c1', version: 2, ack: ['7'] })
        return jsonResponse({ issue: { id: '42', title: '', body: '' } })
      }),
    )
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
    renderChat(conv)
    expect(screen.getByTestId('draft-card')).toHaveTextContent('草稿 v2')
    expect(screen.getByTestId('draft-card')).toHaveTextContent('相似的旧需求')
    // No ack → confirm is blocked with a visible nudge, no request is sent.
    await user.click(screen.getByTestId('draft-confirm-new'))
    expect(screen.getByLabelText('已核对相似 Issue，确认为不同需求')).not.toBeChecked()
    await user.click(screen.getByLabelText('已核对相似 Issue，确认为不同需求'))
    await user.click(screen.getByTestId('draft-confirm-new'))
    await vi.waitFor(() => expect(screen.getByRole('button', { name: '发送' })).not.toBeDisabled())
  })

  it('adds a pasted file to the pending list in development talk', () => {
    renderChat(makeConv({ issue_id: '42' }), makeItem())
    const input = screen.getByLabelText('开发对话输入框')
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
    expect(screen.getByTestId('decision-approve')).toHaveTextContent('abc123def4')
    await user.click(screen.getByRole('button', { name: '批准交付' }))
    await vi.waitFor(() => {
      expect(vi.mocked(fetch)).toHaveBeenCalledTimes(1)
      expect(JSON.parse(String(vi.mocked(fetch).mock.calls[0][1]?.body)).head).toBe('abc123def456')
    })
  })

  it('submits the proposal digest on adopt and reject', async () => {
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_path: string, init?: RequestInit) => {
        expect(JSON.parse(String(init?.body))).toMatchObject({ project: 'demo', issue: '42', digest: 'p9' })
        return jsonResponse({ ok: true })
      }),
    )
    const conv = makeConv({ issue_id: '42' })
    const user = userEvent.setup()
    renderChat(conv, item)
    await user.click(screen.getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(vi.mocked(fetch)).toHaveBeenCalledTimes(1))
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    await vi.waitFor(() => expect(vi.mocked(fetch)).toHaveBeenCalledTimes(2))
  })

  it('shows a proposal decision failure next to the composer', async () => {
    const item = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response('{}', { status: 500, headers: { 'Content-Type': 'application/json' } })),
    )
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), item)
    await user.click(screen.getByRole('button', { name: '拒绝修改' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
  })

  it('shows the waiting-for-you decision card above the composer', () => {
    const item = makeItem({ status: 'needs_input', question_id: 'q1', detail: '请确认范围' })
    renderChat(makeConv({ issue_id: '42' }), item)
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('Lead 正在等待你的答复')
  })
})

describe('ChatPane: more menu', () => {
  it('collects low-frequency engineering actions and never exposes partial delivery', async () => {
    const item = makeItem({ status: 'running' })
    const user = userEvent.setup()
    renderChat(makeConv({ issue_id: '42' }), item)
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    const menu = screen.getByRole('menu')
    expect(menu).toHaveTextContent('暂停')
    expect(menu).toHaveTextContent('取消工单')
    expect(screen.queryByRole('menuitem', { name: '记录部分交付' })).not.toBeInTheDocument()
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
