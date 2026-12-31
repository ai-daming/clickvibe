import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

// #1145: Web 需求对话不再变身 devMode，与独立工单干活页彻底分离。
// - A requirements conversation (legacy issue_id or a multi-ticket issues
//   list) always stays the pure Intake form: 需求讨论 header, one private
//   composer, no ticket tabs / ticket canvas / delivery approval card, and
//   no ticket actions.
// - The conversation shows read-only records of every ticket it produced
//   (legacy + verified associations, deduped), and each record jumps to the
//   exact (project, issue) standalone ticket work page.
// - The standalone page keeps every ticket execution interaction and talks
//   on the conversation route; a failed first read or refresh shows a clear
//   error while the composer input is kept.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

const waitingItem = (id: string, title: string): Item =>
  makeItem({ issue: { id, title, body: '' }, status: 'needs_input', question_id: `q-${id}` })

// The sidebar row button (work-start group toggles share the row title in
// their aria-label, so anchor to the row itself).
async function openRow(name: RegExp | string): Promise<HTMLElement> {
  await flushInitialLoad()
  const row = screen
    .getAllByRole('button', { name })
    .find((button) => button.className.includes('cv-link'))
  if (!row) throw new Error(`conversation row not rendered: ${name}`)
  return row
}

const boundConv = (patch: Partial<ConvView> = {}): ConvView =>
  makeConv({
    id: 'c1',
    issue_id: '42',
    issues: [{ id: '42' }, { id: '7' }],
    continued_discussion: true,
    messages: [{ at: '2025-01-01T00:00:00Z', role: 'user', text: '继续讨论新需求' }],
    ...patch,
  })

describe('#1145 intake stays pure requirements form', () => {
  it('a bound conversation with multiple tickets never mounts ticket execution UI', async () => {
    const conv = boundConv()
    const items = [waitingItem('42', '登录页记住我'), waitingItem('7', '导出日历')]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openRow(/#42/))
    await screen.findByLabelText('需求讨论输入框')

    // Pure requirements form: 需求讨论 header with the discussion status
    // (not the first ticket's title/status), no ticket tabs, no ticket
    // action menu, no ticket canvas, no delivery approval card.
    const chat = within(screen.getByRole('region', { name: '对话' }))
    expect(chat.getByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(chat.getByText('讨论中')).toBeInTheDocument()
    expect(chat.queryByText('Team 开发中 · 无需操作')).toBeNull()
    expect(chat.queryByText('#42 登录页记住我')).toBeNull()
    expect(screen.queryByRole('tablist', { name: '工单内容' })).toBeNull()
    expect(screen.queryByRole('button', { name: '更多操作' })).toBeNull()
    expect(screen.queryByTestId('canvas-issue')).toBeNull()
    expect(screen.queryByTestId('delivery-approval-card')).toBeNull()
    expect(screen.queryByTestId('conversation-todos')).toBeNull()
    // The discussion stream is never fetched for a requirements conversation.
    expect(vi.mocked(fetch).mock.calls.some(([p]) => String(p).startsWith('/api/issues/discussion'))).toBe(false)
  })

  it('shows deduped read-only records (legacy first) and jumps to the exact standalone page', async () => {
    const conv = boundConv()
    const items = [waitingItem('42', '登录页记住我'), waitingItem('7', '导出日历')]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/conversations/c1') return jsonResponse(conv)
      if (url === '/api/issues/discussion') {
        const issue = new URLSearchParams(path.split('?')[1]).get('issue')
        return jsonResponse({ ...conv, project: 'demo', issue_id: issue, item: items.find((i) => i.issue.id === issue), messages: [] })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openRow(/#42/))
    await screen.findByLabelText('需求讨论输入框')

    // Both tickets are visible read-only records, deduped, legacy first,
    // in the header and in the requirements rail.
    const records = screen.getByTestId('conv-issues')
    expect(records).toHaveTextContent('#42')
    expect(records).toHaveTextContent('#7')
    expect(within(records).getAllByRole('button')).toHaveLength(2)
    expect(screen.getByTestId('canvas-issue-records')).toHaveTextContent('#42')
    expect(screen.getByTestId('canvas-issue-records')).toHaveTextContent('#7')

    // The record jumps to the exact (project, issue) standalone ticket page.
    await user.click(within(records).getByRole('button', { name: '关联工单 #7，查看工单' }))
    expect(await screen.findByRole('heading', { name: '#7 导出日历' })).toBeInTheDocument()
    expect(await screen.findByRole('tablist', { name: '工单内容' })).toBeInTheDocument()
    expect(screen.getByTestId('conversation-todos')).toBeInTheDocument()
    expect(vi.mocked(fetch).mock.calls.some(([p]) => String(p).includes('issue=7'))).toBe(true)
    // The requirements conversation itself never mounted the ticket surface.
  })

  it('a legacy conversation with only issue_id keeps the record and the pure form', async () => {
    const conv = makeConv({ id: 'legacy', issue_id: '42', continued_discussion: true })
    const items = [waitingItem('42', '登录页记住我')]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (path.includes('/api/conversations/legacy')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) {
        return jsonResponse({ ...conv, project: 'demo', issue_id: '42', item: items[0], messages: [] })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openRow(/#42/))
    await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(screen.queryByRole('tablist', { name: '工单内容' })).toBeNull()
    // The legacy issue_id is still a read-only record with a jump entry.
    expect(screen.getByTestId('conv-issues')).toHaveTextContent('#42')
    await user.click(screen.getByRole('button', { name: '关联工单 #42，查看工单' }))
    expect(await screen.findByRole('heading', { name: '#42 登录页记住我' })).toBeInTheDocument()
  })

  it('an ordinary send on a bound conversation always talks on the conversation id', async () => {
    const conv = boundConv()
    const items = [waitingItem('42', '登录页记住我')]
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/conversations/c1') return jsonResponse(conv)
      if (url === '/api/conversations/talk') {
        const body = JSON.parse(String(init?.body))
        expect(body).toMatchObject({ project: 'demo', conversation_id: 'c1' })
        expect(body).not.toHaveProperty('issue')
        return jsonResponse({ conversation_id: 'c1', reply: '已收到' })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openRow(/#42/))
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '再建一张工单')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(input).toHaveValue(''))
    expect(vi.mocked(fetch).mock.calls.some(([p]) => String(p) === '/api/conversations/talk')).toBe(true)
  })

  it('keeps the typed input when the send fails, without switching the page mode', async () => {
    const conv = boundConv()
    const items = [waitingItem('42', '登录页记住我')]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/conversations/c1') return jsonResponse(conv)
      if (url === '/api/conversations/talk') return jsonResponse({ error: '需求服务暂时不可用' }, 503)
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openRow(/#42/))
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '失败也要保留这段文字')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('结果未确认')
    // The draft contract: the unsent input stays in the composer and the
    // page never becomes a ticket execution shell.
    expect(input).toHaveValue('失败也要保留这段文字')
    expect(screen.queryByRole('tablist', { name: '工单内容' })).toBeNull()
  })

  it('a standalone ticket first-read failure shows a diagnosable error with retry', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [waitingItem('42', '登录页记住我')] })
      if (path.startsWith('/api/issues/discussion')) return jsonResponse({ error: '工单数据不可用' }, 503)
      throw new Error('unexpected fetch: ' + path)
    }))
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('服务暂时不可用')
    expect(screen.getByRole('button', { name: '重试读取' })).toBeInTheDocument()
  })

  it('list rows stay pure intake while their read-only ticket records jump to the exact standalone pages, including history', async () => {
    const conv = boundConv()
    const items = [waitingItem('42', '登录页记住我'), waitingItem('7', '导出日历')]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/status') return jsonResponse({ projects: [] })
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/conversations/c1') return jsonResponse(conv)
      if (url === '/api/issues/discussion') {
        const issue = new URLSearchParams(path.split('?')[1]).get('issue')
        return jsonResponse({
          id: 'c1', project: 'demo', issue_id: issue,
          item: items.find((i) => i.issue.id === issue),
          messages: [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: `工单 #${issue} 的讨论` }],
        })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await flushInitialLoad()
    const side = within(screen.getByRole('complementary', { name: '会话列表' }))
    const sideRecords = side.getByTestId('conv-list-issues')
    expect(sideRecords).toHaveTextContent('#42')
    expect(sideRecords).toHaveTextContent('#7')

    // A list record opens the exact (project, issue) standalone work page.
    await user.click(side.getByRole('button', { name: '在独立工单页打开 7' }))
    expect(await screen.findByRole('heading', { name: '#7 导出日历' })).toBeInTheDocument()
    expect(await screen.findByText('工单 #7 的讨论')).toBeInTheDocument()
    expect(vi.mocked(fetch).mock.calls.some(([p]) => String(p) === '/api/issues/discussion?project=demo&issue=7')).toBe(true)

    // The row itself still opens the pure requirements conversation.
    await user.click(await openRow(/#42/))
    await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(screen.queryByTestId('canvas-issue')).toBeNull()

    // History rows carry the same read-only records and exact jumps.
    await user.click(screen.getByRole('button', { name: '全部会话' }))
    const main = within(screen.getByTestId('workspace'))
    expect(main.getByTestId('conv-list-issues')).toHaveTextContent('#42')
    expect(main.getByTestId('conv-list-issues')).toHaveTextContent('#7')
    await user.click(main.getByRole('button', { name: '在独立工单页打开 7' }))
    expect(await screen.findByRole('heading', { name: '#7 导出日历' })).toBeInTheDocument()
  })

  it('keeps the standalone ticket page, timeline and typed input when a ticket send fails', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42', continued_discussion: true })
    const items = [waitingItem('42', '登录页记住我')]
    const calls: Array<{ path: string; body: Record<string, unknown> }> = []
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      const url = path.split('?')[0]
      if (url === '/api/status') return jsonResponse({ projects: [] })
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/issues/discussion') {
        return jsonResponse({
          id: 'c1', project: 'demo', issue_id: '42', item: items[0],
          messages: [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: '工单讨论保留' }],
        })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      if (url === '/api/conversations/talk') {
        calls.push({ path, body: JSON.parse(String(init?.body)) as Record<string, unknown> })
        return jsonResponse({ error: '工单通道暂时不可用' }, 503)
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    expect(await screen.findByRole('heading', { name: '#42 登录页记住我' })).toBeInTheDocument()
    const input = await screen.findByLabelText('需求讨论输入框')
    await user.type(input, '失败也要保留的工单留言')
    await user.click(screen.getByRole('button', { name: '发送' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('结果未确认')
    expect(alert).toHaveTextContent('服务暂时不可用')
    // Draft contract: input stays, the page remains the ticket work page.
    expect(input).toHaveValue('失败也要保留的工单留言')
    expect(screen.getByRole('heading', { name: '#42 登录页记住我' })).toBeInTheDocument()
    expect(screen.getByTestId('canvas-issue')).toBeInTheDocument()
    expect(screen.getByText('工单讨论保留')).toBeInTheDocument()
    // Sent on the independent (project, issue) ticket channel.
    expect(calls).toHaveLength(1)
    expect(calls[0].body).toMatchObject({ project: 'demo', issue: '42', text: '失败也要保留的工单留言' })
    expect(calls[0].body).not.toHaveProperty('conversation_id')
  })

  it('keeps the standalone ticket timeline and draft on a refresh failure and recovers in place', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42', continued_discussion: true })
    const items = [makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'running' })]
    let failReads = false
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/status') return jsonResponse({ projects: [] })
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/items?project=demo')) return jsonResponse({ items })
      if (url === '/api/issues/discussion') {
        if (failReads) return jsonResponse({ error: '讨论刷新失败' }, 503)
        return jsonResponse({
          id: 'c1', project: 'demo', issue_id: '42', item: items[0],
          messages: [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: '工单讨论保留' }],
        })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      if (url === '/api/actions') return jsonResponse({ ok: true })
      if (url === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    expect(await screen.findByText('工单讨论保留')).toBeInTheDocument()
    const input = screen.getByLabelText('需求讨论输入框')
    await user.type(input, '刷新失败保留的草稿')

    // Trigger a real ticket refresh through the execution action menu while
    // the discussion read fails.
    failReads = true
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '暂停' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('当前显示最近一次读到的记录')
    expect(screen.getByText('工单讨论保留')).toBeInTheDocument()
    expect(input).toHaveValue('刷新失败保留的草稿')
    expect(screen.getByRole('heading', { name: '#42 登录页记住我' })).toBeInTheDocument()
    expect(screen.queryByRole('heading', { name: '需求讨论' })).toBeNull()

    // Recovery re-reads in place without dropping the input.
    failReads = false
    await user.click(screen.getByRole('button', { name: '重试读取' }))
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
    expect(screen.getByLabelText('需求讨论输入框')).toBe(input)
    expect(input).toHaveValue('刷新失败保留的草稿')
    expect(screen.getByRole('heading', { name: '#42 登录页记住我' })).toBeInTheDocument()
  })
})
