import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'
import type { Item, Message } from './api/types'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

const advance = (ms = 5_000) => act(() => vi.advanceTimersByTimeAsync(ms))
const chat = () => within(screen.getByRole('region', { name: '对话' }))
const input = () => screen.getByLabelText('需求讨论输入框')
const message = (role: Message['role'], text: string): Message => ({
  at: new Date().toISOString(), role, text,
})

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

function setup(entry: 'bound' | 'direct') {
  const first = makeItem()
  const second = makeItem({ issue: { id: '43', title: '另一张工单', body: '' } })
  const items: Item[] = [first, second]
  const bound = makeConv({ issue_id: '42', continued_discussion: true, messages: [message('assistant', '建单前的沟通')] })
  const other = makeConv({ id: 'c2', issue_id: '43' })
  const messages = [message('lead', '正在评审')]
  const posts: Array<{ issue: string; text: string }> = []
  const discussion = async () => jsonResponse({
    // #953: the direct entry's first read resolves its backing
    // conversation; plain sends talk on it.
    id: 'c1', item: first, messages,
  })
  let read = discussion
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path === '/api/items?project=demo' || path === '/api/items') return jsonResponse({ items })
    if (path === '/api/conversations') return jsonResponse({ conversations: entry === 'bound' ? [bound, other] : [other] })
    if (path === '/api/conversations/c1') return jsonResponse(bound)
    if (path === '/api/conversations/c2') return jsonResponse(other)
    if (path.startsWith('/api/logs/collaboration?')) {
      return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
    }
    if (path === '/api/issues/discussion?project=demo&issue=42') return read()
    if (path === '/api/issues/discussion?project=demo&issue=43') {
      return jsonResponse({ item: second, messages: [message('lead', '另一张工单的回复')] })
    }
    if (path === '/api/conversations/talk') {
      const payload = JSON.parse(String(init?.body))
      posts.push(payload)
      messages.push(message('user', payload.text))
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    }
    throw new Error('unexpected fetch: ' + path)
  }))
  return { discussion, items, messages, posts, intercept(next: typeof read) { read = next } }
}

async function open(entry: 'bound' | 'direct') {
  render(<App />)
  await advance(0)
  if (entry === 'bound') {
    fireEvent.click(screen.getByRole('button', { name: /#42 登录页记住我/ }))
  } else {
    fireEvent.click(screen.getByRole('tab', { name: '系统中心' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-42'))
  }
  await advance(0)
  expect(chat().getByText('正在评审')).toBeInTheDocument()
}

async function send(text: string) {
  fireEvent.change(input(), { target: { value: text } })
  fireEvent.click(screen.getByRole('button', { name: '发送' }))
  await advance(0)
  expect(input()).toHaveValue('')
  expect(chat().getAllByText(text)).toHaveLength(1)
}

describe.each(['bound', 'direct'] as const)('discussion refresh from %s entry', (entry) => {
  it('retains a verified question only while list refreshes still identify the same wait', async () => {
    const fixture = setup(entry)
    const summary = (wait_id: string) => makeItem({ question_id: wait_id, result: { kind: 'needs_input', wait_id } })
    fixture.items[0] = summary('first')
    fixture.intercept(async () => jsonResponse({
      messages: fixture.messages,
      item: { ...summary('first'), result: { ...summary('first').result, question: '目标分支是什么？' } },
    }))
    await open(entry)
    expect(chat().getByTestId('decision-waiting')).toHaveTextContent('目标分支是什么？')
    fixture.intercept(async () => jsonResponse({ error: 'fixture read failed' }, 503))
    await advance(30_000)
    expect(screen.getByRole('alert')).toHaveTextContent('读取工单讨论失败')
    expect(screen.getByRole('alert')).toHaveTextContent('当前显示最近一次读到的记录')
    expect(chat().getByTestId('decision-waiting')).toHaveTextContent('目标分支是什么？')

    fixture.items[0] = summary('second')
    await advance(30_000)
    expect(chat().queryByTestId('decision-waiting')).not.toBeInTheDocument()
    expect(chat().getByTestId('decision-result')).toHaveTextContent('暂未读到具体问题')
    expect(chat().queryByText('目标分支是什么？')).not.toBeInTheDocument()
  })

  it('shows two successive Lead replies to comments sent from the open page', async () => {
    const fixture = setup(entry)
    await open(entry)
    const composer = input()
    for (const [question, reply] of [
      ['测试盘有空间了', '我记下了，继续在测试盘验证'],
      ['日志需要保留吗？', '请保留评审期间的日志'],
    ]) {
      await send(question)
      expect(chat().queryByText(reply)).not.toBeInTheDocument()
      fixture.messages.push(message('lead', reply))
      await advance()
      expect(chat().getAllByText(reply)).toHaveLength(1)
      expect(chat().getAllByText(question)).toHaveLength(1)
      expect(input()).toBe(composer)
    }
    // #953: comments sent from the open page go to the conversation, and
    // the Lead's replies come back through the same thread.
    expect(fixture.posts.map(({ text }) => text)).toEqual([
      '测试盘有空间了',
      '日志需要保留吗？',
    ])
    for (const post of fixture.posts) {
      expect(post.conversation_id).toBe('c1')
      expect(post).not.toHaveProperty('issue')
    }
    if (entry === 'bound') expect(chat().getByText('建单前的沟通')).toBeInTheDocument()
  })

  it('keeps the timeline and unsent draft on a failed read and recovers in place', async () => {
    const fixture = setup(entry)
    await open(entry)
    const draft = input()
    fireEvent.change(draft, { target: { value: '尚未发送的补充' } })
    fixture.intercept(async () => jsonResponse({ error: 'fixture read failed' }, 503))
    await advance()
    expect(screen.getByRole('alert')).toHaveTextContent('读取工单讨论失败')
    expect(chat().getByText('正在评审')).toBeInTheDocument()
    expect(input()).toBe(draft)
    expect(draft).toHaveValue('尚未发送的补充')

    fixture.intercept(fixture.discussion)
    fixture.messages.push(message('lead', '请继续补充环境信息'))
    await advance()
    expect(chat().getByText('请继续补充环境信息')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(input()).toBe(draft)
    expect(draft).toHaveValue('尚未发送的补充')
    expect(fixture.posts).toHaveLength(0)
  })

  it('discards a late refresh after switching to another issue', async () => {
    const fixture = setup(entry)
    await open(entry)
    let release!: (response: Response) => void
    fixture.intercept(() => new Promise<Response>((resolve) => { release = resolve }))
    await advance()
    expect(release).toBeTypeOf('function')

    fireEvent.click(screen.getByRole('button', { name: /#43 另一张工单/ }))
    await advance(0)
    expect(chat().getByText('另一张工单的回复')).toBeInTheDocument()
    release(jsonResponse({ messages: [message('lead', '上一张工单的迟到回复')] }))
    await advance(0)
    expect(chat().queryByText('上一张工单的迟到回复')).not.toBeInTheDocument()
    expect(chat().getByText('另一张工单的回复')).toBeInTheDocument()
  })

  it('does not let an earlier read overwrite a post-send refresh', async () => {
    const fixture = setup(entry)
    await open(entry)
    // The send's own read-back resolves with a snapshot captured BEFORE the
    // message; the timeline must keep the sent message anyway, and the
    // later Lead reply proves the newer state won.
    const stale = await fixture.discussion()
    fixture.intercept(() => Promise.resolve(stale))
    // Send manually: with the stale read-back still intercepted the fresh
    // message is intentionally absent from the timeline until the newer
    // refresh wins.
    fireEvent.change(input(), { target: { value: '这是刚刚发送的消息' } })
    fireEvent.click(screen.getByRole('button', { name: '发送' }))
    await advance(0)
    expect(input()).toHaveValue('')
    // The next refresh reads the current snapshot: the newer state wins.
    fixture.intercept(fixture.discussion)
    fixture.messages.push(message('lead', '已经收到刚刚发送的消息'))
    await advance()
    expect(chat().getByText('已经收到刚刚发送的消息')).toBeInTheDocument()
    expect(chat().getAllByText('这是刚刚发送的消息')).toHaveLength(1)
  })
})
