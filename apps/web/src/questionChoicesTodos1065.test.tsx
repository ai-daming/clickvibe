import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ConversationTodos from './components/team/ConversationTodos'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { Item, Message } from './api/types'

// #1065 wave: the 关联工单待办 entry (ConversationTodos) offers one-click
// choices beside TodoReply only on the shared replyChoiceTarget facts — a
// running live question or a truly persisted needs_input hold whose verified
// wait identity matches the original Lead comment's options read from the
// existing /api/issues/discussion. Clicks send the same WaitID + question_id
// the Server's persisted option branch verifies; 409 conflicts and unknown
// outcomes keep the draft; legacy holds without verifiable original options
// keep free input; proposal/approval rows never fetch or offer choices.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

function postBody(init?: RequestInit): Record<string, unknown> {
  const raw = init?.body
  if (typeof raw === 'string') return JSON.parse(raw)
  throw new Error('expected a JSON body')
}

const lead = (requestId: string, extra: Partial<Message> = {}): Message => ({
  at: '2026-01-01T10:00:00Z',
  role: 'lead',
  text: '采用哪种登录方式？',
  request_id: requestId,
  ...extra,
})

function renderTodos(item: Item, discussion: { messages?: Message[] } | 'error', posts: Record<string, unknown>[] = []) {
  const onRefresh = vi.fn()
  const onConflict = vi.fn()
  const discussionCalls: string[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input)
    if (path === '/api/actions') {
      posts.push(postBody(init))
      return jsonResponse({ ok: true })
    }
    if (path.includes('/api/issues/discussion?')) {
      discussionCalls.push(path)
      if (discussion === 'error') return jsonResponse({ message: '读取失败' }, 500)
      return jsonResponse({ project: 'demo', issue_id: '42', ...discussion })
    }
    throw new Error('unexpected fetch: ' + path)
  }))
  const conv = makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }] })
  const view = render(
    <ConversationTodos
      conv={conv}
      itemFor={() => item}
      onConflict={onConflict}
      onRefresh={onRefresh}
    />,
  )
  return { onRefresh, onConflict, discussionCalls, view }
}

describe('#1065 关联工单待办 one-click choices', () => {
  const persistedItem = (): Item =>
    makeItem({
      status: 'needs_input',
      question_id: 'hold-7',
      result: { kind: 'needs_input', question: '采用哪种登录方式？', wait_id: 'w9', detail: '请确认' },
    })

  it('offers the persisted hold its original comment choices and submits the same WaitID + question_id, refreshing on success', async () => {
    const user = userEvent.setup()
    const posts: Record<string, unknown>[] = []
    const { onRefresh } = renderTodos(
      persistedItem(),
      { messages: [lead('w9', { options: ['方案 A', '方案 B'], recommended_option: '方案 B' })] },
      posts,
    )
    const group = await screen.findByTestId('todo-reply-options')
    expect(Array.from(group.querySelectorAll('[data-testid="todo-reply-option"]')).map((b) => b.textContent))
      .toEqual(['方案 A', '★推荐 · 方案 B'])
    await user.click(screen.getByRole('button', { name: '★推荐 · 方案 B' }))
    await waitFor(() => expect(posts).toHaveLength(1))
    // One identity for the click: the verified wait id is both the bound
    // question and the expected wait — exactly the Server's persisted rule.
    expect(posts[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '方案 B',
      question_id: 'w9',
      expected_wait_id: 'w9',
      expected_status: 'needs_input',
    })
    expect(typeof posts[0].request_id).toBe('string')
    await waitFor(() => expect(onRefresh).toHaveBeenCalled())
    // The free-input fallback stays.
    expect(screen.getByLabelText('答复内容')).toBeInTheDocument()
  })

  it('keeps the 409 refusal local: conflict surfaced, draft kept, refresh offered by the host', async () => {
    const user = userEvent.setup()
    const posts: Record<string, unknown>[] = []
    const { onConflict } = renderTodos(
      persistedItem(),
      { messages: [lead('w9', { options: ['方案 A', '方案 B'] })] },
      posts,
    )
    await screen.findByTestId('todo-reply-options')
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input)
      if (path === '/api/actions') {
        posts.push(postBody(init))
        return jsonResponse({ message: '当前等待的问题已变更，请刷新后对当前问题答复' }, 409)
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    await user.type(screen.getByLabelText('答复内容'), '自由输入的答复')
    await user.click(screen.getByRole('button', { name: '方案 A' }))
    await waitFor(() => expect(screen.getByTestId('todo-reply-error')).toBeInTheDocument())
    expect(onConflict).toHaveBeenCalled()
    // The free-text draft survives; the option click never hijacks it.
    expect((screen.getByLabelText('答复内容') as HTMLTextAreaElement).value).toBe('自由输入的答复')
  })

  it('surfaces an unknown outcome as a read-only recheck and never auto-retries', async () => {
    const user = userEvent.setup()
    const posts: Record<string, unknown>[] = []
    renderTodos(
      persistedItem(),
      { messages: [lead('w9', { options: ['方案 A', '方案 B'] })] },
      posts,
    )
    await screen.findByTestId('todo-reply-options')
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch') }))
    await user.click(screen.getByRole('button', { name: '方案 A' }))
    const recheck = await screen.findByTestId('todo-reply-recheck')
    expect(screen.getByTestId('todo-reply-error').textContent).toContain('答复结果未知')
    await user.click(recheck)
    expect(posts).toHaveLength(0)
  })

  it('a legacy hold without verifiable original options keeps free input only', async () => {
    const posts: Record<string, unknown>[] = []
    const { discussionCalls } = renderTodos(
      persistedItem(),
      { messages: [lead('other-round', { options: ['方案 A', '方案 B'] })] },
      posts,
    )
    await screen.findByTestId('todo-reply')
    // The discussion was read (existing entry), but no comment binds to this
    // hold's verified wait — no clickable choices, free input stays.
    expect(discussionCalls).toHaveLength(1)
    expect(screen.queryByTestId('todo-reply-options')).toBeNull()
    expect(screen.getByRole('button', { name: '发送答复' })).toBeDisabled()
  })

  it('an unreadable discussion never blocks the reply: no choices, free input intact', async () => {
    renderTodos(persistedItem(), 'error')
    await screen.findByTestId('todo-reply')
    expect(screen.queryByTestId('todo-reply-options')).toBeNull()
    expect(screen.getByLabelText('答复内容')).toBeEnabled()
  })

  it('a poll that replaces the question drops the stale choices before the user clicks', async () => {
    const posts: Record<string, unknown>[] = []
    const item = persistedItem()
    const { view } = renderTodos(
      item,
      { messages: [lead('w9', { options: ['方案 A', '方案 B'], recommended_option: '方案 A' })] },
      posts,
    )
    await screen.findByTestId('todo-reply-options')
    // The same conversation's next poll shows a replaced wait identity.
    view.rerender(
      <ConversationTodos
        conv={makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }] })}
        itemFor={() => ({ ...item, result: { kind: 'needs_input', question: '新问题', wait_id: 'w10', detail: '请确认' } })}
        onConflict={vi.fn()}
        onRefresh={vi.fn()}
      />,
    )
    await waitFor(() => expect(screen.queryByTestId('todo-reply-options')).toBeNull())
    // Whatever the delay, the stale option can no longer write: it is gone.
    expect(screen.queryByRole('button', { name: '★推荐 · 方案 A' })).toBeNull()
  })

  it('proposal and approval rows never read the discussion or offer choices', () => {
    const posts: Record<string, unknown>[] = []
    const proposal = makeItem({
      status: 'needs_input',
      result: { kind: 'needs_input', question: '提案 ask', wait_id: 'wp', detail: 'x' },
      proposal: { title: '正文提案', body: '正文', digest: 'd1' },
    })
    const { discussionCalls } = renderTodos(proposal, { messages: [lead('wp', { options: ['A'] })] }, posts)
    expect(screen.queryByTestId('todo-reply-options')).toBeNull()
    expect(discussionCalls).toHaveLength(0)
  })
})
