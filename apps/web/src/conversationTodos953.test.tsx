import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import ConversationTodos from './components/team/ConversationTodos'
import Workspace from './components/Workspace'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

// Issue #953 · targeted regression for the remaining wiring:
// 1. the original conversation shows each associated ticket's todos with an
//    explicit per-ticket reply (TodoReply) and an explicit hand-off note
//    (TicketNote) that sends only the named materials and never carries
//    conversation_id;
// 2. ChatPane's main send never turns into a reply reconciliation just
//    because its text coincides with an unresolved answer — the retry stays
//    behind the explicit 「核对原答复」 entry and ordinary sends (with
//    attachments) keep reaching the conversation's assistant;
// 3. a work-start group — including a second linked ticket — opens that
//    ticket's standalone detail instead of the legacy issue page, with the
//    conversation kept mounted underneath.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

function postBody(init?: RequestInit): Record<string, unknown> {
  const raw = init?.body
  if (typeof raw === 'string') return JSON.parse(raw)
  throw new Error('expected a JSON body, got ' + typeof raw)
}

describe('ConversationTodos: the original conversation todos per ticket', () => {
  const questionItem = makeItem({
    status: 'needs_input',
    question_id: 'q-1',
    result: { kind: 'needs_input', question: '登录态用哪种存储？', wait_id: 'q-1', detail: '请确认' },
  })
  const plainItem = makeItem({ issue: { id: '7', title: '导出日历', body: '' }, status: 'approval' })
  const conv = makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
  const itemFor = (project: string, issue: string): Item | undefined => {
    if (project !== 'demo') return undefined
    return issue === '42' ? questionItem : plainItem
  }

  function renderPanel(props: Partial<Parameters<typeof ConversationTodos>[0]> = {}) {
    const onRefresh = vi.fn()
    const view = render(
      <ConversationTodos conv={conv} itemFor={itemFor} onRefresh={onRefresh} {...props} />,
    )
    return { ...view, onRefresh }
  }

  it('shows one section per association: the pending question gets an explicit reply, others get the assistant hint', () => {
    renderPanel()
    expect(screen.getByTestId('conv-todo-42')).toHaveTextContent('#42')
    expect(screen.getByTestId('conv-todo-42')).toHaveTextContent('登录态用哪种存储？')
    expect(screen.getByTestId('todo-reply')).toBeInTheDocument()
    expect(screen.getByTestId('conv-todo-7')).toHaveTextContent('#7')
    expect(screen.getAllByTestId('todo-reply')).toHaveLength(1)
    expect(screen.getByTestId('conv-todo-7')).toHaveTextContent('该工单当前没有待答问题')
    // #999: the note composer no longer needs a local authorization
    // switch — it is present with its explicit target and scope label.
    expect(within(screen.getByTestId('conv-todo-7')).getByTestId('ticket-note')).toHaveTextContent('目标：demo #7')
  })

  it('replies through /api/actions with the question identity and refreshes on success', async () => {
    const calls: { path: string; body: Record<string, unknown> }[] = []
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/actions') {
        calls.push({ path, body: postBody(init) })
        return jsonResponse({ ok: true })
      }
      void init
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    const { onRefresh } = renderPanel()
    await user.type(screen.getByLabelText('答复内容'), '用 localStorage')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0].body).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '用 localStorage',
      expected_wait_id: 'q-1',
      expected_status: 'needs_input',
    })
    // The free-text reply binds by the wait identity, never by question_id
    // (that field is for direct option answers), and never by a
    // conversation route.
    expect(calls[0].body).not.toHaveProperty('question_id')
    expect(typeof calls[0].body.request_id).toBe('string')
    expect(calls[0].body).not.toHaveProperty('conversation_id')
    await waitFor(() => expect((screen.getByLabelText('答复内容') as HTMLTextAreaElement).value).toBe(''))
    expect(onRefresh).toHaveBeenCalled()
  })

  it('the hand-off note names its target and scope and sends only the named materials (#999: no local authorization switch)', async () => {
    const calls: { path: string; body: Record<string, unknown> }[] = []
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/conversations/talk') {
        calls.push({ path, body: postBody(init) })
        return jsonResponse({ conversation_id: 'note', reply: '' })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    renderPanel()
    const note = within(screen.getByTestId('conv-todo-7')).getByTestId('ticket-note')
    expect(note).toHaveTextContent('目标：demo #7')
    expect(note).toHaveTextContent('可见范围')
    await user.type(within(screen.getByTestId('conv-todo-7')).getByLabelText('留言内容'), '设计稿已同步到仓库 docs/')
    await user.click(within(screen.getByTestId('conv-todo-7')).getByRole('button', { name: '发送留言' }))
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    // The issue-comment write identity is (project, issue) — never a
    // conversation route, and nothing beyond the composer's own text.
    expect(calls[0].body).toMatchObject({ project: 'demo', issue: '7', text: '设计稿已同步到仓库 docs/' })
    expect(calls[0].body).not.toHaveProperty('conversation_id')
  })

  it('a follow-up text-only note does not re-attach the screenshot the first note already delivered (#999)', async () => {
    const calls: { body: Record<string, unknown>; files: File[] }[] = []
    vi.stubGlobal('fetch', vi.fn(async (_path: string, init?: RequestInit) => {
      const form = init?.body
      if (form instanceof FormData) {
        calls.push({ body: JSON.parse(String(form.get('payload'))), files: form.getAll('files') as File[] })
      } else {
        calls.push({ body: JSON.parse(String(form)), files: [] })
      }
      return jsonResponse({ conversation_id: 'note', reply: '' })
    }))
    const user = userEvent.setup()
    renderPanel()
    const todo = () => within(screen.getByTestId('conv-todo-7'))
    const drop = todo().getByLabelText('选择要上传的文件') as HTMLInputElement
    await user.upload(drop, new File(['png'], 'shot.png', { type: 'image/png' }))
    await user.type(todo().getByLabelText('留言内容'), '带截图留言')
    await user.click(todo().getByRole('button', { name: '发送留言' }))
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0].files.map((f) => f.name)).toEqual(['shot.png'])
    // The first send must settle (receipt handled) before composing the
    // second note.
    await vi.waitFor(() =>
      expect((todo().getByLabelText('留言内容') as HTMLTextAreaElement).value).toBe(''))
    // The confirmed send consumed exactly the delivered screenshot; a
    // second, text-only note goes out without it.
    await user.type(todo().getByLabelText('留言内容'), '纯文字留言')
    await user.click(todo().getByRole('button', { name: '发送留言' }))
    await vi.waitFor(() => expect(calls).toHaveLength(2))
    expect(calls[1].body).toMatchObject({ project: 'demo', issue: '7', text: '纯文字留言' })
    expect(calls[1].files).toEqual([])
    expect(todo().queryByTestId('ticket-note-materials')).toBeNull()
  })

  it('renders nothing for a conversation without associations', () => {
    render(
      <ConversationTodos
        conv={makeConv({ id: 'c2' })}
        itemFor={() => undefined}
      />,
    )
    expect(screen.queryByTestId('conversation-todos')).toBeNull()
  })
})

describe('ChatPane: a pending answer never hijacks the main send (#953)', () => {
  const activeQuestion = (): Item =>
    makeItem({
      status: 'running',
      question_id: 'q-live',
      result: { kind: 'needs_input', question: '请选择模型方案', wait_id: 'q-live' },
    })

  function renderChat(conv: ConvView, item?: Item) {
    const onRefresh = vi.fn()
    const view = render(
      <ChatPane
        conv={conv}
        item={item}
        standalone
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
    return { ...view, onRefresh }
  }

  function actionsCalls(): Record<string, unknown>[] {
    const mock = (globalThis.fetch as any).mock as any
    return mock.calls
      .filter(([path]: [string]) => path === '/api/actions')
      .map(([, init]: [string, RequestInit]) => postBody(init))
  }

  it('an unknown answer outcome keeps its identity behind the explicit retry; an identical plain send still reaches the ticket channel', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path === '/api/actions') return jsonResponse({ ok: false }, 500)
      if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: 'c1', reply: '' })
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    renderChat(makeConv({ id: 'c1', issue_id: '42', continued_discussion: true }), activeQuestion())
    const input = screen.getByLabelText('需求讨论输入框')
    await user.type(input, '就按方案 A，模型用 gpt-4o')
    await user.click(screen.getByRole('button', { name: '答复问题' }))
    // Unknown outcome: the banner names the reconciliation, and an explicit
    // retry entry appears beside it.
    await screen.findByTestId('intent-pending')
    const firstId = actionsCalls()[0].request_id

    // The main button stays a plain send even with coinciding text.
    expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()

    // The explicit retry reconciles the original request identity.
    await user.click(screen.getByTestId('intent-retry'))
    await vi.waitFor(() => expect(actionsCalls()).toHaveLength(2))
    expect(actionsCalls()[1].request_id).toBe(firstId)
    expect(actionsCalls()[1].text).toBe('就按方案 A，模型用 gpt-4o')

    // An ordinary follow-up whose text coincides with the unresolved answer
    // still goes to the assistant as a plain send — no new reply request.
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => {
      const paths = ((globalThis.fetch as any).mock.calls as [string][]).map(([p]) => p)
      expect(paths.filter((p) => p === '/api/conversations/talk')).toHaveLength(1)
    })
    expect(actionsCalls()).toHaveLength(2)
    // #1145: the standalone ticket work page sends on the issue channel,
    // never as an answer or as a requirements conversation turn.
    const talkBody = postBody(((globalThis.fetch as any).mock.calls as [string, RequestInit][])
      .find(([p]) => p === '/api/conversations/talk')![1])
    expect(talkBody).toMatchObject({ project: 'demo', issue: '42', text: '就按方案 A，模型用 gpt-4o' })
    expect(talkBody).not.toHaveProperty('conversation_id')
    expect(talkBody).not.toHaveProperty('expected_wait_id')

    // 「改为新消息」 drops the identity: the banner and retry entry go away.
    await user.click(screen.getByTestId('intent-reset'))
    expect(screen.queryByTestId('intent-pending')).toBeNull()
    expect(screen.queryByTestId('intent-retry')).toBeNull()
  })

  it('a plain send with an attachment goes to the ticket channel even while a reply result is unconfirmed', async () => {
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/actions') return jsonResponse({ ok: false }, 500)
      if (path === '/api/conversations/talk') {
        const form = init?.body
        if (!(form instanceof FormData)) throw new Error('expected multipart for file uploads')
        const payload = JSON.parse(String(form.get('payload')))
        expect(payload).toMatchObject({ project: 'demo', issue: '42', text: '补充：看附件' })
        expect(payload).not.toHaveProperty('conversation_id')
        expect(form.getAll('files').length).toBe(1)
        return jsonResponse({ conversation_id: 'c1', reply: '' })
      }
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    renderChat(makeConv({ id: 'c1', issue_id: '42', continued_discussion: true }), activeQuestion())
    await user.type(screen.getByLabelText('需求讨论输入框'), '就按方案 A')
    await user.click(screen.getByRole('button', { name: '答复问题' }))
    await screen.findByTestId('intent-pending')
    await user.type(screen.getByLabelText('需求讨论输入框'), '补充：看附件')
    const file = new File(['hello'], 'note.txt', { type: 'text/plain' })
    const drop = screen.getByLabelText('选择要上传的文件') as HTMLInputElement
    await user.upload(drop, file)
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => {
      const paths = ((globalThis.fetch as any).mock.calls as [string][]).map(([p]) => p)
      expect(paths.filter((p) => p === '/api/conversations/talk')).toHaveLength(1)
    })
    expect(actionsCalls()).toHaveLength(1)
  })
})

describe('Workspace: a second linked ticket group opens the standalone detail (#953)', () => {
  const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
  const items: Item[] = [
    makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'needs_input' }),
    makeItem({ issue: { id: '7', title: '导出日历', body: '' }, status: 'approval' }),
  ]

  function workspaceFetch() {
    return vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url === '/api/items') return jsonResponse({ items })
      if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
      if (url === '/api/issues/discussion') {
        const issue = new URLSearchParams(path.split('?')[1]).get('issue')
        const item = items.find((i) => i.issue.id === issue)
        // #1145/#952: the discussion carries the bound conversation id and
        // its verified associations, like the real server does.
        return jsonResponse({ ...conv, project: 'demo', issue_id: issue, item, messages: [] })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      throw new Error('unexpected fetch: ' + path)
    })
  }

  it('clicking the #7 group opens the detail for #7 while the conversation stays mounted', async () => {
    vi.stubGlobal('fetch', workspaceFetch())
    const user = userEvent.setup()
    render(<Workspace />)
    await flushInitialLoad()
    const opener = screen.getAllByRole('button', { name: /#42 登录页记住我/ })[0]
    await user.click(opener)
    await screen.findByLabelText('需求讨论输入框')

    // Expand the work-start groups and open the second ticket's group.
    await user.click(screen.getByRole('button', { name: /展开 .* 的开工分组/ }))
    const group = screen.getAllByRole('button', { name: /#7/ }).find((b) => b.className.includes('cv-work-group'))!
    await user.click(group)
    // #1145: the group opens the exact (project, issue) standalone ticket
    // work page for #7.
    await screen.findByRole('heading', { name: '#7 导出日历' })
    // The standalone page's todos rail carries both tickets of the group.
    expect(screen.getByTestId('conversation-todos')).toBeInTheDocument()
    expect(screen.getByTestId('conv-todo-42')).toBeInTheDocument()
    expect(screen.getByTestId('conv-todo-7')).toBeInTheDocument()
    // The ticket detail (with the quote-back conversation) opens from the
    // page's rail and returns to the standalone page.
    await user.click(screen.getByTestId('canvas-open-detail'))
    const dialog = await screen.findByTestId('ticket-detail')
    expect(dialog).toHaveTextContent('导出日历')
    expect(screen.getByTestId('ticket-detail-back')).toBeInTheDocument()
    await user.click(screen.getByTestId('ticket-detail-back'))
    await waitFor(() => expect(screen.queryByTestId('ticket-detail')).toBeNull())
    expect(screen.getByRole('heading', { name: '#7 导出日历' })).toBeInTheDocument()
  })
})

describe('#953 pinned retry identities and synthetic direct-entry detail', () => {
  function replyConvItem(patch: Partial<Item> = {}): Item {
    return makeItem({
      status: 'needs_input',
      question_id: 'q-1',
      result: { kind: 'needs_input', question: '登录态用哪种存储？', wait_id: 'q-1', detail: '请确认' },
      ...patch,
    })
  }

  it('a retry after an unknown outcome reconciles the pinned question wait, never the polled new question', async () => {
    let moved = false
    const movedItem = () => replyConvItem({ question_id: 'q-2', result: { kind: 'needs_input', question: '新的问题？', wait_id: 'q-2', detail: '' } })
    const conv = makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }] })
    const calls: Record<string, unknown>[] = []
    let replyAttempts = 0
    vi.stubGlobal('fetch', vi.fn(async (_path: string, init?: RequestInit) => {
      const body = postBody(init)
      replyAttempts += 1
      if (replyAttempts === 1) return jsonResponse({ error: '讨论服务中断', phase: 'discuss' }, 503)
      calls.push(body)
      return jsonResponse({ ok: true })
    }))
    const user = userEvent.setup()
    const view = render(
      <ConversationTodos
        conv={conv}
        itemFor={() => (moved ? movedItem() : replyConvItem())}
      />,
    )
    await user.type(screen.getByLabelText('答复内容'), '用 localStorage')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('答复结果未知')
    expect(screen.getByLabelText('答复内容')).toHaveValue('用 localStorage')

    // Polling moves the question on (a new wait identity). The unknown
    // identity stays and a retry of the same text reconciles the ORIGINAL
    // authorization — the draft can never silently become an answer to the
    // new question.
    moved = true
    view.rerender(
      <ConversationTodos conv={conv} itemFor={() => (moved ? movedItem() : replyConvItem())} />,
    )
    expect(screen.getByLabelText('答复内容')).toHaveValue('用 localStorage')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '用 localStorage',
      expected_wait_id: 'q-1',
      expected_status: 'needs_input',
    })
    expect(calls[0]).not.toHaveProperty('question_id')
    // Success settles; the next send is a fresh intent against the live question.
    await waitFor(() => expect((screen.getByLabelText('答复内容') as HTMLTextAreaElement).value).toBe(''))
    await user.type(screen.getByLabelText('答复内容'), '新的答复')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await vi.waitFor(() => expect(calls).toHaveLength(2))
    expect(calls[1]).toMatchObject({ expected_wait_id: 'q-2' })
    expect((calls[1].request_id as string)).not.toBe(calls[0].request_id)
  })

  it('a retry of an unknown hand-off note keeps the pinned target, wait and exactly the original materials', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }] })
    const calls: { body: Record<string, unknown>; files: File[] }[] = []
    let noteAttempts = 0
    vi.stubGlobal('fetch', vi.fn(async (_path: string, init?: RequestInit) => {
      const form = init?.body
      if (!(form instanceof FormData)) throw new Error('expected multipart')
      noteAttempts += 1
      if (noteAttempts === 1) return jsonResponse({ error: '讨论服务中断', phase: 'discuss' }, 503)
      calls.push({
        body: JSON.parse(String(form.get('payload'))),
        files: form.getAll('files') as File[],
      })
      return jsonResponse({ conversation_id: 'note', reply: '' })
    }))
    const user = userEvent.setup()
    let waitId = 'q-1'
    const view = render(
      <ConversationTodos
        conv={conv}
        itemFor={() => replyConvItem({ result: { kind: 'needs_input', question: 'q?', wait_id: waitId, detail: '' } })}
      />,
    )
    const first = new File(['v1'], 'design-v1.txt')
    const drop = screen.getByLabelText('选择要上传的文件') as HTMLInputElement
    await user.upload(drop, first)
    await user.type(screen.getByLabelText('留言内容'), '材料已移交')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('留言结果未知')
    expect(screen.getByLabelText('留言内容')).toHaveValue('材料已移交')

    // The user edits the live composer materials and the poll moves the wait:
    // a same-text retry must still send exactly the pinned original write —
    // target, wait and the materials named at send time.
    waitId = 'q-9'
    const second = new File(['v2'], 'design-v2.txt')
    await user.upload(screen.getByLabelText('选择要上传的文件') as HTMLInputElement, second)
    view.rerender(
      <ConversationTodos
        conv={conv}
        itemFor={() => replyConvItem({ result: { kind: 'needs_input', question: 'q?', wait_id: waitId, detail: '' } })}
      />,
    )
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await vi.waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0].body).toMatchObject({
      project: 'demo',
      issue: '42',
      text: '材料已移交',
      expected_wait_id: 'q-1',
    })
    expect(calls[0].body).not.toHaveProperty('conversation_id')
    expect(calls[0].files.map((file) => file.name)).toEqual(['design-v1.txt'])
    // #999: the confirmed send consumed exactly the delivered design-v1;
    // design-v2, chosen while the POST was in flight, stays selected.
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('design-v2.txt')
    expect(screen.getByTestId('ticket-note-materials')).not.toHaveTextContent('design-v1.txt')
  })

  it('a legacy direct-entry discussion without a server conversation id opens the detail source-less', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }] })
    const items: Item[] = [
      makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'running' }),
      makeItem({
        issue: { id: '99', title: '外部直达工单', body: '' },
        status: 'needs_input',
        question_id: 'q-x',
        result: { kind: 'needs_input', question: '外部问题？', wait_id: 'q-x', detail: '' },
      }),
    ]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url === '/api/items') return jsonResponse({ items })
      if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
      if (url === '/api/issues/discussion') {
        // No `id`: the server never assigned a conversation for #99 — the
        // legacy direct entry is a synthetic issue-keyed view.
        const issue = new URLSearchParams(path.split('?')[1]).get('issue')
        return jsonResponse({ project: 'demo', issue_id: issue, item: items.find((i) => i.issue.id === issue), messages: [] })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-99'))
    // The source-less direct entry opens the standalone detail directly —
    // it never lands in the synthetic composer that could only post a
    // legacy public comment.
    const dialog = await screen.findByTestId('ticket-detail')
    expect(dialog).toHaveTextContent('外部直达工单')
    expect(screen.getByTestId('ticket-detail-close')).toBeInTheDocument()
    expect(screen.queryByTestId('ticket-detail-back')).toBeNull()
    // Quoting can only carry the record into a NEW conversation — the
    // synthetic view is never presented as the origin.
    await user.click(screen.getByTestId('ticket-quote-question'))
    expect(screen.getByTestId('ticket-quote-ask-new')).toBeInTheDocument()
    expect(screen.queryByTestId('ticket-quote-ask-original')).toBeNull()
  })

  it('a direct entry whose discussion carries the bound conversation id returns to that real source conversation', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
    const items: Item[] = [
      makeItem({ issue: { id: '7', title: '导出日历', body: '' }, status: 'needs_input', question_id: 'q-7', result: { kind: 'needs_input', question: 'q7?', wait_id: 'q-7', detail: '' } }),
    ]
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = path.split('?')[0]
      if (url === '/api/projects') return jsonResponse(projectsResponse())
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url === '/api/items') return jsonResponse({ items })
      if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
      if (url === '/api/issues/discussion') {
        // #952 verified association: the discussion for the second linked
        // ticket names its bound conversation id — that real conversation
        // is the source.
        return jsonResponse({ id: conv.id, project: 'demo', issue_id: '7', item: items[0], messages: [] })
      }
      if (url === '/api/logs') return jsonResponse({ events: [] })
      if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '7', members: [], review: { rounds: [], ready: false } })
      throw new Error('unexpected fetch: ' + path)
    }))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-7'))
    // #1145 association addressing: the desk ticket entry for the second
    // linked ticket lands on that exact standalone ticket work page; the
    // quote-back conversation (the verified association's real id) is
    // reached through the page's detail entry.
    await screen.findByRole('heading', { name: '#7 导出日历' })
    await user.click(screen.getByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    expect(screen.getByTestId('ticket-detail-back')).toBeInTheDocument()
    await user.click(screen.getByTestId('ticket-quote-question'))
    expect(screen.getByTestId('ticket-quote-ask-original')).toBeInTheDocument()
    await user.click(screen.getByTestId('ticket-quote-ask-original'))
    await waitFor(() => expect(screen.queryByTestId('ticket-detail')).toBeNull())
    // #1145: 回原会话 lands on the original requirements conversation with
    // the quote waiting in its composer, not on the ticket work page.
    expect(await screen.findByRole('heading', { name: '需求讨论' })).toBeInTheDocument()
    expect(screen.getByTestId('composer-quote')).toBeInTheDocument()
  })
})
