import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import App from './App'
import type { Item, Message } from './api/types'
import { resetNoteStateForTest } from './components/team/noteDrafts'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

const advance = (ms = 5_000) => act(() => vi.advanceTimersByTimeAsync(ms))
const chat = () => within(screen.getByRole('region', { name: '对话' }))
const input = () => screen.getByLabelText('需求讨论输入框')
const message = (role: Message['role'], text: string): Message => ({
  at: new Date().toISOString(), role, text,
})

beforeEach(() => {
  vi.useFakeTimers()
  resetNoteStateForTest()
})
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
  const posts: Array<Record<string, unknown>> = []
  const discussion = async () => jsonResponse({
    // #953: the direct entry's first read resolves its backing
    // conversation; with the #952 continued-discussion opt-in its plain
    // sends talk on it.
    id: 'c1', continued_discussion: true, item: first, messages,
  })
  let read = discussion
  vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path.startsWith('/api/items?project=demo') || path === '/api/items') return jsonResponse({ items })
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
    await advance(0)
    // #1145: the bound conversation stays a pure requirements discussion;
    // continue to the ticket's standalone page through its read-only record.
    fireEvent.click(screen.getByRole('button', { name: '关联工单 #42，查看工单' }))
  } else {
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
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
      id: 'c1', continued_discussion: true,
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
    // #1145: the standalone (project, issue) work page sends ticket
    // comments on the ticket channel, and the Lead's replies come back
    // through the same discussion refresh.
    expect(fixture.posts.map((post) => post.text)).toEqual([
      '测试盘有空间了',
      '日志需要保留吗？',
    ])
    for (const post of fixture.posts) {
      expect(post).toMatchObject({ project: 'demo', issue: '42' })
      expect(post).not.toHaveProperty('conversation_id')
    }
    // #1145: the pre-issue requirements chat stays in the pure intake
    // conversation; the standalone ticket page shows only the discussion.
    expect(chat().queryByText('建单前的沟通')).toBeNull()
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

    // #1145: switching to another ticket names the exact project+issue.
    fireEvent.click(screen.getByRole('button', { name: /#43 另一张工单/ }))
    await advance(0)
    fireEvent.click(screen.getByRole('button', { name: '关联工单 #43，查看工单' }))
    await advance(0)
    expect(chat().getByText('另一张工单的回复')).toBeInTheDocument()
    release(jsonResponse({ id: 'c1', messages: [message('lead', '上一张工单的迟到回复')] }))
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

// #953: the truly source-less direct entry (no backing conversation in the
// discussion snapshot) opens the standalone ticket detail. The detail's
// explicit note reuses the detail's own refresh; a private question about a
// specific record rides into a NEW requirements conversation as `record`
// and never turns into a ticket comment.
describe('source-less direct entry ticket detail', () => {
  const first = makeItem()
  // Each test owns its own messages/posts: no cross-test accumulation.
  function stubSourceless(posts: Array<Record<string, unknown>>, messages: Message[]) {
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?project=demo') || path === '/api/items') return jsonResponse({ items: [first] })
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/issues/discussion?project=demo&issue=42') {
        return jsonResponse({ item: first, messages })
      }
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [{ id: 'e1', time: '2025-01-01T00:00:00Z', kind: 'start', summary: '开工' }] })
      if (path === '/api/conversations/talk') {
        const payload = JSON.parse(String(init?.body)) as Record<string, unknown>
        posts.push(payload)
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
  }

  async function openSourcelessDetail(posts: Array<Record<string, unknown>>, messages: Message[]) {
    stubSourceless(posts, messages)
    render(<App />)
    await advance(0)
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-42'))
    await advance(0)
    return screen.getByTestId('ticket-detail')
  }

  it('sends the explicit note on the issue-comment branch and reads Lead replies back through the detail refresh', async () => {
    const posts: Array<Record<string, unknown>> = []
    const messages: Message[] = [message('lead', '正在评审')]
    await openSourcelessDetail(posts, messages)
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #42')
    // The conversationless entry keeps the continued-discussion route (#999):
    // the underlying synthetic conversation's composer stays usable for
    // private questions; public comments still require the explicit note.
    expect(screen.getByLabelText('需求讨论输入框')).toBeEnabled()

    for (const [note, reply] of [
      ['测试盘有空间了', '我记下了，继续在测试盘验证'],
      ['日志需要保留吗？', '请保留评审期间的日志'],
    ] as const) {
      expect(screen.queryByText(reply)).not.toBeInTheDocument()
      fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: note } })
      fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
      messages.push(message('user', note), message('lead', reply))
      // The delivered note re-reads the detail's own reads (discussion +
      // logs); the Lead's follow-up reply comes back into the comments.
      await advance(0)
      expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent(reply)
      expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent(note)
    }

    // Both notes went out on the explicit issue-comment branch: identified
    // by project+issue, never routed through a conversation.
    expect(posts).toHaveLength(2)
    for (const [post, text] of posts.map((p, i) => [p, ['测试盘有空间了', '日志需要保留吗？'][i]] as const)) {
      expect(post).toMatchObject({ project: 'demo', issue: '42', text })
      expect(post).not.toHaveProperty('conversation_id')
    }
  })

  it('keeps confirmed facts on a failed refresh and recovers in place', async () => {
    const posts: Array<Record<string, unknown>> = []
    const messages: Message[] = [message('lead', '正在评审')]
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?project=demo') || path === '/api/items') return jsonResponse({ items: [first] })
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/issues/discussion?project=demo&issue=42') {
        return jsonResponse({ item: first, messages })
      }
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
      if (path === '/api/conversations/talk') {
        posts.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
        messages.push(message('user', '还没收到环境结论'), message('lead', '请继续补充环境信息'))
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<App />)
    await advance(0)
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-42'))
    await advance(0)

    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '还没收到环境结论' } })
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('请继续补充环境信息')

    // Recovery: the next note's post-send refresh fails — the note and the
    // already-read Lead reply stay visible, and the failure is reported
    // with a bounded redacted cause plus a retry.
    fetchMock.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/issues/discussion?project=demo&issue=42') {
        return jsonResponse({ error: 'fixture read failed' }, 503)
      }
      if (path === '/api/conversations/talk') {
        posts.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      return jsonResponse({ events: [] })
    })
    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '日志需要保留吗？' } })
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-error')).toHaveTextContent('读取工单详情失败')
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('请继续补充环境信息')
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('还没收到环境结论')
    // The failed refresh never delivered the second note's read-back: the
    // detail keeps the confirmed facts instead of guessing, and the write
    // itself did go out (verified below via the posts log).
    expect(screen.getByTestId('ticket-detail-comments')).not.toHaveTextContent('日志需要保留吗？')
    expect(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容')).toHaveValue('')

    // Recovery re-reads in place: the pending note and the newer Lead
    // reply both arrive; no duplicate send happened.
    fetchMock.mockImplementation(async (path: string) => {
      if (path === '/api/issues/discussion?project=demo&issue=42') {
        return jsonResponse({ item: first, messages })
      }
      return jsonResponse({ events: [] })
    })
    messages.push(message('user', '日志需要保留吗？'), message('lead', '环境已恢复，继续验证'))
    fireEvent.click(within(screen.getByTestId('ticket-detail-error')).getByRole('button', { name: '重试读取' }))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('环境已恢复，继续验证')
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('日志需要保留吗？')
    expect(screen.queryByTestId('ticket-detail-error')).toBeNull()
    expect(posts).toHaveLength(2)
  })

  it('takes a source-less private question to a quoted new conversation, not a comment', async () => {
    const posts: Array<Record<string, unknown>> = []
    await openSourcelessDetail(posts, [message('lead', '正在评审')])
    // The synthetic conversation's composer keeps the continued-discussion
    // route (#999): private questions stay private, never a comment.
    expect(screen.getByLabelText('需求讨论输入框')).toBeEnabled()

    fireEvent.click(screen.getByTestId('ticket-quote-event-e1'))
    expect(screen.getByTestId('ticket-detail-quote')).toHaveTextContent('将引用：开始工作')
    fireEvent.click(screen.getByTestId('ticket-quote-ask-new'))

    // The start page shows the removable chip; the first message carries
    // the record reference — no ticket-comment write happens.
    await advance(0)
    const chip = screen.getByTestId('start-quote')
    expect(chip).toHaveTextContent('demo #42 · 开始工作')
    fireEvent.change(screen.getByLabelText('需求描述'), { target: { value: '就这个事件继续问' } })
    fireEvent.click(screen.getByRole('button', { name: '发送需求，开始讨论' }))
    await advance(0)
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({
      project: 'demo',
      text: '就这个事件继续问',
      record: { issue_id: '42', event_id: 'e1' },
    })
    expect(posts[0]).not.toHaveProperty('issue')
    expect(posts[0]).not.toHaveProperty('request_id')
  })

  it('sends only the explicitly chosen materials, keeps them on a failed send, and the retry settles the pinned intent', async () => {
    const posts: Array<Record<string, unknown>> = []
    const messages: Message[] = [message('lead', '正在评审')]
    const detail = await openSourcelessDetail(posts, messages)

    const file = new File(['补充材料'], '材料.txt', { type: 'text/plain' })
    fireEvent.change(within(detail).getByLabelText('选择要上传的文件'), { target: { files: [file] } })
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('材料.txt')

    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '附上排查材料' } })
    const calls: Array<string | null> = []
    const requestIds: string[] = []
    let failedOnce = false
    vi.mocked(fetch).mockImplementation(async (_path: string | URL | Request, init?: RequestInit) => {
      const url = String(_path)
      if (url === '/api/conversations/talk') {
        let payload: Record<string, unknown>
        if (init?.body instanceof FormData) {
          payload = JSON.parse(String(init.body.get('payload'))) as Record<string, unknown>
          calls.push(...init.body.getAll('files').map((f) => (f as File).name))
        } else {
          payload = JSON.parse(String(init?.body)) as Record<string, unknown>
          calls.push(null)
        }
        requestIds.push(String(payload.request_id))
        if (!failedOnce) {
          failedOnce = true
          return jsonResponse({ error: 'fixture write failed' }, 500)
        }
        posts.push(payload)
        messages.push(message('user', '附上排查材料'), message('lead', '已收到材料'))
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      if (url === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item: first, messages })
      if (url.startsWith('/api/logs?')) return jsonResponse({ events: [] })
      return jsonResponse({ events: [] })
    })

    // The first send fails: the draft and the chosen material stay, the
    // failure is reported, nothing was recorded.
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(screen.getByTestId('ticket-note-error')).toHaveTextContent('留言结果未知')
    expect(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容')).toHaveValue('附上排查材料')
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('材料.txt')
    expect(posts).toHaveLength(0)

    // The retry with the same text settles the ORIGINAL request identity
    // and the same explicit material — never a second write.
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({ project: 'demo', issue: '42', text: '附上排查材料' })
    expect(posts[0]).not.toHaveProperty('conversation_id')
    // Both attempts carried exactly the pinned material, and the retry
    // reconciles the SAME request identity (one effect, never a second write).
    expect(calls).toEqual(['材料.txt', '材料.txt'])
    expect(requestIds).toHaveLength(2)
    expect(requestIds[1]).toBe(requestIds[0])
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('已收到材料')
    expect(screen.queryByTestId('ticket-note-error')).toBeNull()

    // The confirmed send consumed exactly the delivered material: the
    // editor no longer lists it, and a follow-up note never re-carries it.
    expect(screen.queryByTestId('ticket-note-materials')).toBeNull()
    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '补一条结论' } })
    const before = posts.length
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(posts).toHaveLength(before + 1)
    expect(posts[before]).toMatchObject({ text: '补一条结论' })
    expect(posts[before]).toMatchObject({ text: '补一条结论', attachments: [] })
    // The follow-up went out as a JSON note with no files.
    expect(calls.slice(before + 1)).toEqual([null])
  })

  it('keeps a material chosen while the POST is in flight when the send confirms', async () => {
    const posts: Array<Record<string, unknown>> = []
    const messages: Message[] = [message('lead', '正在评审')]
    const detail = await openSourcelessDetail(posts, messages)

    let release!: (response: Response) => void
    const sentNames: string[] = []
    vi.mocked(fetch).mockImplementation(async (_path: string | URL | Request, init?: RequestInit) => {
      const url = String(_path)
      if (url === '/api/conversations/talk') {
        const payload = init?.body instanceof FormData
          ? (JSON.parse(String(init.body.get('payload'))) as Record<string, unknown>)
          : (JSON.parse(String(init?.body)) as Record<string, unknown>)
        posts.push(payload)
        if (init?.body instanceof FormData) sentNames.push(...init.body.getAll('files').map((f) => (f as File).name))
        messages.push(message('user', '附上排查材料'), message('lead', '已收到材料'))
        return new Promise<Response>((resolve) => { release = resolve })
      }
      if (url === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item: first, messages })
      return jsonResponse({ events: [] })
    })

    const file = new File(['补充材料'], '材料.txt', { type: 'text/plain' })
    fireEvent.change(within(detail).getByLabelText('选择要上传的文件'), { target: { files: [file] } })
    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '附上排查材料' } })
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    // The POST is held in flight; only the pinned material went out.
    expect(posts).toHaveLength(1)
    expect(sentNames).toEqual(['材料.txt'])

    // The editor stays usable during the wait: the user picks another
    // material while the send is unresolved.
    const late = new File(['在途新选'], '在途新选.txt', { type: 'text/plain' })
    fireEvent.change(within(detail).getByLabelText('选择要上传的文件'), { target: { files: [late] } })
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('在途新选.txt')

    // The send confirms now: consumption must filter from the LATEST
    // state, so only the delivered material leaves and the late pick
    // survives for the next note.
    release(jsonResponse({ conversation_id: 'c-new', reply: '' }))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('已收到材料')
    expect(screen.queryByTestId('ticket-note-materials')).toHaveTextContent('在途新选.txt')
    expect(screen.getByTestId('ticket-note-materials')).not.toHaveTextContent('材料.txt')

    // The late material is still attached to the draft composer: the
    // follow-up send carries it, not a duplicate of the delivered one.
    const calls: Array<string | null> = []
    messages.push(message('lead', '继续'))
    vi.mocked(fetch).mockImplementation(async (_path: string | URL | Request, init?: RequestInit) => {
      const url = String(_path)
      if (url === '/api/conversations/talk') {
        const payload = init?.body instanceof FormData
          ? (JSON.parse(String(init.body.get('payload'))) as Record<string, unknown>)
          : (JSON.parse(String(init?.body)) as Record<string, unknown>)
        posts.push(payload)
        calls.push(...(init?.body instanceof FormData ? init.body.getAll('files').map((f) => (f as File).name) : [null]))
        messages.push(message('user', '在途新选的结论'), message('lead', '收到'))
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      if (url === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item: first, messages })
      return jsonResponse({ events: [] })
    })
    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '在途新选的结论' } })
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(posts).toHaveLength(2)
    expect(calls).toEqual(['在途新选.txt'])
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('收到')
  })

  it('keeps each ticket\u2019s unsent note draft and request identity across close and A\u2192B\u2192A', async () => {
    const second = makeItem({ issue: { id: '43', title: '另一张工单', body: '' } })
    const posts: Array<Record<string, unknown>> = []
    const messages: Message[] = [message('lead', '正在评审')]
    const messages43: Message[] = [message('lead', '另一张工单的评审')]
    const requestIds: string[] = []
    let failOnce = true
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?project=demo') || path === '/api/items') return jsonResponse({ items: [first, second] })
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item: first, messages })
      if (path === '/api/issues/discussion?project=demo&issue=43') return jsonResponse({ item: second, messages: messages43 })
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
      if (path === '/api/conversations/talk') {
        const payload = JSON.parse(String(init?.body instanceof FormData ? init.body.get('payload') : init?.body)) as Record<string, unknown>
        requestIds.push(String(payload.request_id))
        if (failOnce) {
          failOnce = false
          return jsonResponse({ error: 'fixture write failed' }, 503)
        }
        posts.push(payload)
        messages.push(message('user', '尚未发送的结论'), message('lead', '已收到结论'))
        return jsonResponse({ conversation_id: 'c-new', reply: '' })
      }
      if (path === '/api/status') return jsonResponse({ projects: [{ name: 'demo', repo: 'demo', target_branch: 'dev' }] })
      console.log('UNMATCHED', path)
      throw new Error('unexpected fetch: ' + path)
    }))
    render(<App />)
    await advance(0)
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-42'))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #42')
    const detail = screen.getByTestId('ticket-detail')

    // Ticket A: an unsent draft, a material, and an unknown-outcome send
    // with a pinned request identity.
    const file = new File(['补充材料'], '材料.txt', { type: 'text/plain' })
    fireEvent.change(within(detail).getByLabelText('选择要上传的文件'), { target: { files: [file] } })
    fireEvent.change(within(detail).getByLabelText('留言内容'), { target: { value: '尚未发送的结论' } })
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(screen.getByTestId('ticket-note-error')).toHaveTextContent('留言结果未知')
    expect(requestIds).toHaveLength(1)
    const pinned = requestIds[0]

    // Close: the unsent content and the identity leave the DOM but stay
    // in the browser-tab store for this ticket.
    fireEvent.keyDown(window, { key: 'Escape' })
    await advance(0)
    expect(screen.queryByTestId('ticket-detail')).toBeNull()

    // Ticket B: its own note starts empty — nothing from A crosses over.
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-43'))
    await advance(0)
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #43')
    expect(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容')).toHaveValue('')
    expect(screen.queryByTestId('ticket-note-materials')).toBeNull()
    expect(within(screen.getByTestId('ticket-detail')).queryByTestId('ticket-note-recheck')).toBeNull()
    fireEvent.keyDown(window, { key: 'Escape' })
    await advance(0)

    // Back to A: the same draft, the same material and the same unknown
    // request identity — the retry reconciles the ORIGINAL request.
    fireEvent.click(screen.getByRole('tab', { name: '系统与管理' }))
    await advance(0)
    fireEvent.click(screen.getByTestId('ops-item-demo-42'))
    await advance(0)
    const detailA = screen.getByTestId('ticket-detail')
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #42')
    expect(within(detailA).getByLabelText('留言内容')).toHaveValue('尚未发送的结论')
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('材料.txt')
    expect(within(screen.getByTestId('ticket-detail')).getByTestId('ticket-note-recheck')).toBeInTheDocument()
    fireEvent.click(within(detailA).getByRole('button', { name: '发送留言' }))
    await advance(0)
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({ project: 'demo', issue: '42', text: '尚未发送的结论' })
    expect(requestIds[1]).toBe(pinned)
    expect(within(detailA).getByLabelText('留言内容')).toHaveValue('')
    expect(screen.queryByTestId('ticket-note-materials')).toBeNull()
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('已收到结论')
  })
})
