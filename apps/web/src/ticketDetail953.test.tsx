// #953: standalone ticket detail — open/close from Canvas, removable record
// quotes back to the original conversation or into a new requirements
// conversation, and the separately edited TicketNote. The original
// conversation stays mounted, so its composer draft and scroll position
// survive the detail round trip.
import { afterEach, describe, expect, it, vi } from 'vitest'
import { useState } from 'react'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import TicketDetail, { groupBySession, quoteLabel } from './components/TicketDetail'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { LogEventView } from './api/types'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

const event = (patch: Partial<LogEventView>): LogEventView => ({
  id: 'e1',
  time: '2026-01-01T10:00:00Z',
  kind: 'start',
  agent: 'worker',
  role: 'worker',
  text: '开始实现',
  ...patch,
})

describe('groupBySession', () => {
  it('groups consecutive events sharing a session and keeps latest work first', () => {
    const groups = groupBySession([
      event({ id: 'a', session: 's2' }),
      event({ id: 'b', session: 's2' }),
      event({ id: 'c', session: '' }),
      event({ id: 'd', session: 's1' }),
    ])
    expect(groups.map((group) => [group.session, group.events.length])).toEqual([
      ['s2', 2],
      ['', 1],
      ['s1', 1],
    ])
  })
})

describe('quoteLabel', () => {
  it('names the record kind', () => {
    expect(quoteLabel('demo', '42', { ref: { issue_id: '42', event_id: 'e9' }, label: '事件 start' }))
      .toBe('demo #42 · 事件 start')
    expect(quoteLabel('demo', '42', { ref: { issue_id: '42', question_id: 'q1' }, label: '团队问题' }))
      .toBe('demo #42 · 团队问题')
    expect(quoteLabel('demo', '42', { ref: { issue_id: '42', todo_id: '42' }, label: '工单待办' }))
      .toBe('demo #42 · 工单待办')
  })
})

describe('TicketDetail', () => {
  const item = makeItem({
    status: 'needs_input',
    question_id: 'q7',
    result: { kind: 'needs_input', question: '需要确认登录方式' },
  })
  const discussion = { item, messages: [{ id: 'm1', at: '2026-01-01T09:00:00Z', role: 'lead', text: '哪种登录方式？', options: ['短信', '密码'] }] }

  function detailFetch() {
    return vi.fn(async (path: string) => {
      if (path.endsWith('/api/issues/discussion?project=demo&issue=42') || path.startsWith('/api/issues/discussion?')) {
        return jsonResponse({ project: 'demo', issue_id: '42', item, messages: discussion.messages })
      }
      if (path.startsWith('/api/logs?')) {
        return jsonResponse({ events: [event({ id: 'e1', session: 's1', kind: 'progress', summary: '写完表单' }), event({ id: 'e2', session: 's1' })] })
      }
      throw new Error('unexpected fetch: ' + path)
    })
  }

  it('shows local times and explains failed saves while keeping technical records quotable', async () => {
    const time = '2026-12-28T10:23:09.077838232Z'
    const local = new Date(time)
    const stamp = [local.getHours(), local.getMinutes()].map(n => String(n).padStart(2, '0')).join(':')
    const records = [
      event({ id: 'file', time, kind: 'original', summary: 'originals/453c8b9a' }),
      event({ id: 'log', time, kind: 'journal', summary: '{"kind":"lifecycle"}' }),
      event({ id: 'save', time, kind: 'note', agent: 'team', summary:
        'development progress save failed for candidate 7cce24ba7a: upload: progress save: progress: Worker 3 start is not an ancestor of Worker 3 head' }),
      event({ id: 'done', time, kind: 'note', summary: 'worker editor-certificates done: 完成证书验证' }),
    ]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => path.startsWith('/api/logs?')
      ? jsonResponse({ events: records })
      : jsonResponse({ item, messages: [{ at: '2026-12-28T18:23:09+08:00', role: 'server', text: '已安排补测' }] })))
    const onAsk = vi.fn()
    render(<TicketDetail project="demo" issue="42" conversationId="c1" onClose={vi.fn()} onAsk={onAsk} />)
    expect(await screen.findByTestId('ticket-detail-comments')).toHaveTextContent('2026-12-28 ' + stamp)
    const batch = screen.getByTestId('ticket-detail-batch')
    expect(batch).toHaveTextContent('2026-12-28 ' + stamp)
    expect(screen.getByText(/未能保存开发进度.*开工时的版本/)).toBeVisible()
    expect(screen.getByText('完成证书验证')).toBeVisible()
    expect(screen.getByText(records[2].summary!)).not.toBeVisible()
    expect(screen.getByText(records[0].summary!)).not.toBeVisible()
    expect(screen.getByText(records[1].summary!)).not.toBeVisible()
    const user = userEvent.setup()
    await user.click(screen.getByText(/技术记录.*2 条/))
    expect(screen.getByText(records[1].summary!)).toBeVisible()
    await user.click(screen.getByTestId('ticket-quote-event-log'))
    await user.click(screen.getByTestId('ticket-quote-ask-original'))
    expect(onAsk).toHaveBeenCalledWith({ ref: { issue_id: '42', event_id: 'log' }, label: '执行日志' }, 'original')
  })

  it('shows goal, status, team question, comments and journaled event groups, and quotes a record', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ project: 'demo', issue_id: '42', item, messages: discussion.messages })
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [event({ id: 'e1', session: 's1', kind: 'progress', summary: '写完表单' }), event({ id: 'e2', session: 's1' })] })
      throw new Error('unexpected fetch: ' + path)
    }))
    const onAsk = vi.fn()
    const onClose = vi.fn()
    render(<TicketDetail project="demo" issue="42" conversationId="c1" onClose={onClose} onAsk={onAsk} />)

    expect(await screen.findByTestId('ticket-detail-goal')).toHaveTextContent('登录页记住我')
    expect(screen.getByTestId('ticket-detail-question')).toHaveTextContent('需要确认登录方式')
    expect(screen.getByTestId('ticket-detail-team-questions')).toHaveTextContent('哪种登录方式？')
    const batch = screen.getByTestId('ticket-detail-batch')
    expect(batch).toHaveTextContent('开工批次 1')
    expect(batch.querySelector('summary')).toHaveAttribute('title', 's1')
    expect(batch.querySelector('summary')).not.toHaveTextContent('s1')
    expect(batch).toHaveTextContent('写完表单')

    // Quote the journaled event and hand it back to the original conversation.
    await userEvent.setup().click(screen.getByTestId('ticket-quote-event-e1'))
    expect(screen.getByTestId('ticket-detail-quote')).toHaveTextContent('工作进展')
    fireEvent.click(screen.getByTestId('ticket-quote-ask-original'))
    expect(onAsk).toHaveBeenCalledWith({ ref: { issue_id: '42', event_id: 'e1' }, label: '工作进展' }, 'original')
    expect(onClose).not.toHaveBeenCalled()
  })

  it('quoting the team question, removing it, and Escape close keep the host untouched', async () => {
    vi.stubGlobal('fetch', detailFetch())
    const onAsk = vi.fn()
    const onClose = vi.fn()
    const user = userEvent.setup()
    render(<TicketDetail project="demo" issue="42" conversationId="c1" onClose={onClose} onAsk={onAsk} />)
    await screen.findByTestId('ticket-detail-goal')

    await user.click(screen.getByTestId('ticket-quote-question'))
    expect(screen.getByTestId('ticket-detail-quote')).toHaveTextContent('团队问题')
    await user.click(screen.getByTestId('ticket-quote-remove'))
    expect(screen.queryByTestId('ticket-detail-quote')).toBeNull()

    fireEvent.keyDown(window, { key: 'Escape' })
    expect(onClose).toHaveBeenCalledTimes(1)
    expect(onAsk).not.toHaveBeenCalled()
  })

  it('a ticket without a source conversation closes instead of going back', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({ messages: [] })))
    const onAsk = vi.fn()
    const onClose = vi.fn()
    const user = userEvent.setup()
    render(<TicketDetail project="demo" issue="42" onClose={onClose} onAsk={onAsk} />)
    await screen.findByTestId('ticket-detail-goal')

    expect(screen.getByTestId('ticket-detail-close')).toHaveTextContent('关闭详情')
    expect(screen.queryByTestId('ticket-detail-back')).toBeNull()
    expect(screen.queryByTestId('ticket-quote-ask-original')).toBeNull()

    await user.click(screen.getByTestId('ticket-detail-close'))
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('keeps the last good facts and offers a retry when one read fails', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ project: 'demo', issue_id: '42', item, messages: [] })
      return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
    }))
    render(<TicketDetail project="demo" issue="42" onClose={() => {}} onAsk={() => {}} />)
    expect(await screen.findByTestId('ticket-detail-error')).toHaveTextContent('读取工单详情失败（demo #42）')
    expect(screen.getByTestId('ticket-detail-goal')).toHaveTextContent('登录页记住我')
  })

  it('refuses a discussion read for a different ticket', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ project: 'other', issue_id: '99', messages: [] })
      return jsonResponse({ events: [] })
    }))
    render(<TicketDetail project="demo" issue="42" onClose={() => {}} onAsk={() => {}} />)
    expect(await screen.findByTestId('ticket-detail-error')).toHaveTextContent('详情与当前工单不匹配')
  })
})

describe('Workspace ticket detail round trip', () => {
  const conv = makeConv({ id: 'c1', issue_id: '42', continued_discussion: true })
  const item = makeItem({ status: 'running' })

  function workspaceFetch() {
    return vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url === '/api/items') return jsonResponse({ items: [item] })
      if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
      if (url === '/api/issues/discussion') return jsonResponse({ id: conv.id, project: 'demo', issue_id: '42', item, messages: [] })
      if (url === '/api/logs') return jsonResponse({ events: [event({ id: 'e1', session: 's1', kind: 'progress', summary: '写完表单' })] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      if (url === '/api/conversations/talk') {
        return jsonResponse({ conversation_id: 'c1', reply: '收到', ready_to_develop: false })
      }
      throw new Error('unexpected fetch: ' + path)
    })
  }

  it('keeps the standalone ticket draft across its detail, returns a quote to the original requirements conversation, and removes the quote', async () => {
    vi.stubGlobal('fetch', workspaceFetch())
    const user = userEvent.setup()
    render(<Workspace />)
    await flushInitialLoad()
    await user.click(screen.getByRole('button', { name: /#42 登录页记住我/ }))
    await screen.findByLabelText('需求讨论输入框')

    // The requirements conversation stays pure intake.
    expect(screen.getByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(screen.queryByTestId('canvas-issue')).toBeNull()

    // Continue to the exact standalone ticket page through the read-only
    // record. Its own draft is independent of the requirements composer.
    await user.click(screen.getByRole('button', { name: '关联工单 #42，查看工单' }))
    await screen.findByRole('heading', { name: '#42 登录页记住我' })
    const ticketInput = screen.getByLabelText('需求讨论输入框') as HTMLTextAreaElement
    await user.type(ticketInput, '请继续这个事件')
    await user.click(screen.getByTestId('canvas-open-detail'))
    const dialog = await screen.findByTestId('ticket-detail')
    expect(dialog).toHaveTextContent('登录页记住我')
    await user.click(screen.getByTestId('ticket-detail-back'))
    await waitFor(() => expect(screen.queryByTestId('ticket-detail')).toBeNull())
    // Closing the detail keeps the standalone ticket page and its draft.
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('请继续这个事件')

    // Reopen the detail and quote its event back to the original
    // requirements conversation: navigation lands there with the quote chip
    // and never leaks the ticket page's draft into the requirements input.
    await user.click(screen.getByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    await user.click(screen.getByTestId('ticket-quote-event-e1'))
    await user.click(screen.getByTestId('ticket-quote-ask-original'))
    await waitFor(() => expect(screen.getByTestId('composer-quote')).toBeInTheDocument())
    expect(screen.getByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(screen.getByTestId('composer-quote')).toHaveTextContent('工作进展')
    expect((screen.getByLabelText('需求讨论输入框') as HTMLTextAreaElement).value).toBe('')

    // Removing the chip clears it in both the composer and the workspace.
    await user.click(screen.getByTestId('composer-quote-remove'))
    await waitFor(() => expect(screen.queryByTestId('composer-quote')).toBeNull())

    // Reopening the detail from the ticket page shows no stale quote.
    await user.click(screen.getByRole('button', { name: '关联工单 #42，查看工单' }))
    await screen.findByRole('heading', { name: '#42 登录页记住我' })
    await user.click(screen.getByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    expect(screen.queryByTestId('ticket-detail-quote')).toBeNull()
  })

  it('carries the quote into a new requirements conversation and sends it as record', async () => {
    vi.stubGlobal('fetch', workspaceFetch())
    const user = userEvent.setup()
    // #1145: ticket detail round trips start from the exact (project,
    // issue) standalone ticket work page; the shell consumes the focus.
    function FocusDesk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({ project: 'demo', issue: '42', nonce: 1 })
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<FocusDesk />)
    await screen.findByLabelText('需求讨论输入框')
    await user.click(screen.getByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    await user.click(screen.getByTestId('ticket-quote-event-e1'))
    await user.click(screen.getByTestId('ticket-quote-ask-new'))

    // The new-conversation start page shows the chip and sends `record`.
    let chip
    try {
      chip = await screen.findByTestId('start-quote', {}, { timeout: 2000 })
    } catch (e) {
        throw e
    }
    expect(chip).toHaveTextContent('demo #42 · 工作进展')
    await user.type(screen.getByLabelText('需求描述'), '就这个事件继续问')
    await user.click(screen.getByRole('button', { name: '发送需求，开始讨论' }))
    await waitFor(() => {
      const talk = vi.mocked(fetch).mock.calls.find((call) => String(call[0]).includes('/api/conversations/talk'))
      expect(talk).toBeDefined()
      expect(String(talk![1]?.body)).toContain('"record"')
    })
    // After the send the quote has ridden into the conversation: the start
    // chip is gone (the composer owns the quote from there).
    await waitFor(() => expect(screen.queryByTestId('start-quote')).toBeNull())
  })
})
