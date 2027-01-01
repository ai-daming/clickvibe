import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import TicketDetail from './components/TicketDetail'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// #1065: structured recommended options. The console renders a ★推荐 marker
// only on a live, identity-bound question whose recommendation matches one
// of its offered options; clicking submits the option verbatim bound to the
// shown question_id and expected_wait_id; the free-input fallback stays;
// legacy reads without the field render exactly as before.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

function renderChat(conv: ConvView, item: Item | undefined, issueMessages?: Message[]) {
  const onRefresh = vi.fn()
  render(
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
  return { onRefresh }
}

const lead = (text: string, requestId: string, extra: Partial<Message> = {}): Message => ({
  at: '2025-01-01T01:00:00Z',
  role: 'lead',
  text,
  request_id: requestId,
  ...extra,
})

describe('#1065 recommendation marker in the conversation timeline', () => {
  it('marks the recommended option on the live bound question and submits it bound to the live question', async () => {
    const user = userEvent.setup()
    const post = vi.fn<(body: Record<string, unknown>) => Promise<Response>>(async () => jsonResponse({ ok: true }))
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input)
      if (path === '/api/actions') {
        post(JSON.parse(init?.body as string))
        return jsonResponse({ ok: true })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    renderChat(conv, item, [
      lead('采用哪种登录方式？', 'q1', {
        options: ['方案 A', '方案 B'],
        recommended_option: '方案 B',
      }),
      lead('旧问题', 'q0', { options: ['旧方案'], recommended_option: '旧方案' }),
    ])
    const group = screen.getByTestId('question-options')
    const buttons = Array.from(group.querySelectorAll('[data-testid="question-option"]'))
    expect(buttons.map((b) => b.textContent)).toEqual(['方案 A', '★推荐 · 方案 B'])
    // The recommendation follows the written value, not position.
    await user.click(screen.getByRole('button', { name: '★推荐 · 方案 B' }))
    await waitFor(() => expect(post).toHaveBeenCalled())
    const body = post.mock.calls[0][0] as Record<string, unknown>
    expect(body.action).toBe('reply')
    expect(body.text).toBe('方案 B')
    expect(body.question_id).toBe('q1')
    expect(body.expected_wait_id).toBe('q1')
    expect(typeof body.request_id).toBe('string')
  })

  it('renders no marker when the recommendation is not one of the offered options', () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    renderChat(conv, item, [
      lead('采用哪种登录方式？', 'q1', {
        options: ['方案 A', '方案 B'],
        recommended_option: '方案 C',
      }),
    ])
    const group = screen.getByTestId('question-options')
    expect(group.textContent).not.toContain('★推荐')
    expect(Array.from(group.querySelectorAll('[data-testid="question-option"]')).map((b) => b.textContent))
      .toEqual(['方案 A', '方案 B'])
  })

  it('keeps legacy questions without the recommendation field unchanged', () => {
    const conv = makeConv({ issue_id: '42' })
    const item = makeItem({ status: 'running', question_id: 'q1' })
    renderChat(conv, item, [
      lead('采用哪种登录方式？', 'q1', { options: ['方案 A', '方案 B'] }),
    ])
    const group = screen.getByTestId('question-options')
    expect(group.textContent).not.toContain('★推荐')
  })
})

const event = (id: string) => ({
  id,
  time: '2026-01-01T10:00:00Z',
  kind: 'progress',
  agent: 'worker',
  role: 'worker',
  text: '进行中',
  session: 's1',
})

const detailItem = (patch: Partial<Item> = {}): Item =>
  makeItem({
    status: 'running',
    question_id: 'q1',
    result: { kind: 'needs_input', question: '采用哪种登录方式？', wait_id: 'w1' },
    ...patch,
  })

function renderDetail(item: Item, messages: Message[], actions?: (body: Record<string, unknown>) => Response) {
  const posts: Record<string, unknown>[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (path === '/api/actions') {
      const body = JSON.parse(init?.body as string) as Record<string, unknown>
      posts.push(body)
      return actions ? actions(body) : jsonResponse({ ok: true })
    }
    if (path.startsWith('/api/issues/discussion?')) {
      return jsonResponse({ project: 'demo', issue_id: '42', item, messages })
    }
    if (path.startsWith('/api/logs?')) return jsonResponse({ events: [event('e1')] })
    throw new Error('unexpected fetch: ' + path)
  }))
  render(<TicketDetail project="demo" issue="42" onClose={() => {}} onAsk={() => {}} />)
  return posts
}

describe('#1065 recommendation in the ticket detail (待我处理入口)', () => {
  it('shows the live question with clickable options and a ★推荐 marker, and submits bound to the shown question', async () => {
    const user = userEvent.setup()
    const item = detailItem()
    const posts = renderDetail(item, [
      lead('采用哪种登录方式？', 'q1', { options: ['方案 A', '方案 B'], recommended_option: '方案 B' }),
    ])
    const group = await screen.findByTestId('todo-reply-options')
    expect(Array.from(group.querySelectorAll('[data-testid="todo-reply-option"]')).map((b) => b.textContent))
      .toEqual(['方案 A', '★推荐 · 方案 B'])
    // The free-input fallback stays beside the choices.
    expect(screen.getByRole('button', { name: '发送答复' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: '★推荐 · 方案 B' }))
    await waitFor(() => expect(posts.length).toBe(1))
    expect(posts[0].action).toBe('reply')
    expect(posts[0].text).toBe('方案 B')
    expect(posts[0].question_id).toBe('q1')
    expect(posts[0].expected_wait_id).toBe('q1')
    expect(typeof posts[0].request_id).toBe('string')
  })

  it('offers a truly persisted handback the choices of its verified original Lead comment (same WaitID + question_id)', async () => {
    const user = userEvent.setup()
    const item = detailItem({
      status: 'needs_input',
      question_id: 'hold-7',
      result: { kind: 'needs_input', question: '采用哪种登录方式？', wait_id: 'w9' },
    })
    const posts = renderDetail(item, [
      lead('采用哪种登录方式？', 'w9', { options: ['方案 A', '方案 B'], recommended_option: '方案 B' }),
    ])
    const group = await screen.findByTestId('todo-reply-options')
    expect(Array.from(group.querySelectorAll('[data-testid="todo-reply-option"]')).map((b) => b.textContent))
      .toEqual(['方案 A', '★推荐 · 方案 B'])
    await user.click(screen.getByRole('button', { name: '方案 A' }))
    await waitFor(() => expect(posts.length).toBe(1))
    // The persisted click binds exactly the verified wait identity as BOTH
    // question_id and expected_wait_id — the Server's persisted option rule.
    expect(posts[0].text).toBe('方案 A')
    expect(posts[0].question_id).toBe('w9')
    expect(posts[0].expected_wait_id).toBe('w9')
  })

  it('keeps the needs_input handback on the free-input path when no original comment binds to its verified wait', async () => {
    const item = detailItem({
      status: 'needs_input',
      question_id: 'hold-7',
      result: { kind: 'needs_input', question: '需要确认登录方式', wait_id: 'w9' },
    })
    renderDetail(item, [
      lead('采用哪种登录方式？', 'q1', { options: ['方案 A', '方案 B'], recommended_option: '方案 B' }),
    ])
    await screen.findByTestId('todo-reply')
    expect(screen.queryByTestId('todo-reply-options')).toBeNull()
    expect(screen.getByRole('button', { name: '发送答复' })).toBeDisabled()
  })

  it('marks the recommendation read-only in 历史提问 and keeps legacy lines unchanged', async () => {
    const item = detailItem({ status: 'closed', result: undefined, question_id: undefined })
    renderDetail(item, [
      lead('旧问题一', 'q0', { options: ['甲', '乙'], recommended_option: '乙' }),
      lead('旧问题二', 'q0b', { options: ['丙', '丁'] }),
    ])
    const section = await screen.findByTestId('ticket-detail-team-questions')
    expect(section.textContent).toContain('★推荐 · 乙')
    expect(section.textContent).toContain('选项：甲 / ★推荐 · 乙')
    expect(section.textContent).toContain('选项：丙 / 丁')
    expect(section.textContent).not.toContain('★推荐 · 丁')
  })

  it('does not offer the choices when the discussion message is not bound to the live question', async () => {
    const item = detailItem()
    renderDetail(item, [
      lead('采用哪种登录方式？', 'qOther', { options: ['方案 A', '方案 B'], recommended_option: '方案 B' }),
    ])
    await screen.findByTestId('todo-reply')
    expect(screen.queryByTestId('todo-reply-options')).toBeNull()
  })
})
