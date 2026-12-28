import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { TodoReply } from './components/team/TodoReply'
import { TicketNote } from './components/team/TicketNote'
import { jsonResponse } from './test/helpers'

// Issue #953 · shareable explicit todo reply and standalone ticket note.
// The reply reuses POST /api/actions (question/expected_wait identity,
// request_id reconciliation); the note reuses the explicit issue-comment
// write on POST /api/conversations/talk without conversation_id (the
// connector rejects that combination), sends only the named materials, and
// both keep the failed draft, distinguish definite refusals from unknown
// outcomes, and never auto-publish on an unknown result.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

let fetchCalls: { path: string; init?: RequestInit }[] = []

function stubFetch(handler: (path: string, init?: RequestInit) => Response | Promise<Response>) {
  fetchCalls = []
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = typeof input === 'string' ? input : input instanceof URL ? input.pathname + input.search : input.url
    fetchCalls.push({ path, init })
    return handler(path, init)
  }))
}

function postBody(init?: RequestInit): Record<string, unknown> {
  const raw = init?.body
  if (typeof raw === 'string') return JSON.parse(raw)
  throw new Error('expected a JSON body, got ' + typeof raw)
}

describe('TodoReply（待答问题显式答复）', () => {
  const base = {
    project: 'demo',
    issue: '42',
    questionId: 'q-1',
    waitId: 'w-1',
    expectedStatus: 'needs_input',
  }

  it('按 question/expected_wait 身份复用 /api/actions reply，成功后清空草稿并回调', async () => {
    const onSent = vi.fn()
    stubFetch(() => jsonResponse({ ok: true }))
    const user = userEvent.setup()
    render(<TodoReply {...base} onSent={onSent} />)
    await user.type(screen.getByLabelText('答复内容'), '是的，可以继续')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(onSent).toHaveBeenCalledTimes(1))
    const call = fetchCalls.find((c) => c.path === '/api/actions')
    expect(call).toBeDefined()
    const body = postBody(call?.init)
    expect(body).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'reply',
      text: '是的，可以继续',
      expected_status: 'needs_input',
      expected_wait_id: 'w-1',
    })
    expect(typeof body.request_id).toBe('string')
    expect((body.request_id as string).length).toBeGreaterThan(0)
    expect(screen.getByLabelText('答复内容')).toHaveValue('')
    expect(screen.queryByTestId('todo-reply-error')).toBeNull()
  })

  it('同文本重试复用同一 request_id（对账原请求），修改文本后换新身份', async () => {
    const ids: string[] = []
    stubFetch((_path, init) => {
      ids.push(String(postBody(init).request_id))
      return ids.length === 1 ? new Response(JSON.stringify({ error: '网络中断' }), { status: 503 }) : jsonResponse({ ok: true })
    })
    const user = userEvent.setup()
    render(<TodoReply {...base} />)
    await user.type(screen.getByLabelText('答复内容'), '继续')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(screen.getByTestId('todo-reply-error')).toHaveTextContent('结果未知'))
    // Unknown outcome keeps the draft and never auto-republishes.
    expect(screen.getByLabelText('答复内容')).toHaveValue('继续')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(ids.length).toBe(2))
    expect(ids[1]).toBe(ids[0])
    // Edited text is a new intent.
    await user.clear(screen.getByLabelText('答复内容'))
    await user.type(screen.getByLabelText('答复内容'), '改为继续交付')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(ids.length).toBe(3))
    expect(ids[2]).not.toBe(ids[0])
  })

  it('409 过期授权：明确提示并保留草稿，身份作废后重试换新 request_id，回调宿主刷新', async () => {
    const onConflict = vi.fn()
    const ids: string[] = []
    let calls = 0
    stubFetch((_path, init) => {
      calls++
      ids.push(String(postBody(init).request_id))
      if (calls === 1) return jsonResponse({ error: '状态冲突，请核对最新工单' }, 409)
      return jsonResponse({ ok: true })
    })
    const user = userEvent.setup()
    render(<TodoReply {...base} onConflict={onConflict} />)
    await user.type(screen.getByLabelText('答复内容'), '答复一')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(onConflict).toHaveBeenCalledWith('状态冲突，请核对最新工单'))
    expect(screen.getByTestId('todo-reply-error')).toHaveTextContent('状态冲突')
    expect(screen.getByLabelText('答复内容')).toHaveValue('答复一')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(calls).toBe(2))
    expect(ids[1]).not.toBe(ids[0])
  })

  it('明确拒绝（4xx）：丢弃 request_id 但保留草稿，不触发冲突回调', async () => {
    const onConflict = vi.fn()
    const onSent = vi.fn()
    stubFetch(() => jsonResponse({ error: '权限不足' }, 403))
    const user = userEvent.setup()
    render(<TodoReply {...base} onConflict={onConflict} onSent={onSent} />)
    await user.type(screen.getByLabelText('答复内容'), '答复')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(screen.getByTestId('todo-reply-error')).toHaveTextContent('没有执行此操作的权限'))
    expect(onConflict).not.toHaveBeenCalled()
    expect(onSent).not.toHaveBeenCalled()
    expect(screen.getByLabelText('答复内容')).toHaveValue('答复')
  })

  it('确认的等待身份足以启用自由文本答复，不发送 question_id', async () => {
    const bodies: Record<string, unknown>[] = []
    stubFetch((_path, init) => {
      bodies.push(postBody(init))
      return jsonResponse({ ok: true })
    })
    const user = userEvent.setup()
    render(<TodoReply {...base} questionId="" waitId="ask-real-1" />)
    expect(screen.getByRole('button', { name: '发送答复' })).toBeDisabled()
    await user.type(screen.getByLabelText('答复内容'), '返回登录页')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(bodies).toHaveLength(1))
    expect(bodies[0]).toMatchObject({ action: 'reply', expected_wait_id: 'ask-real-1', text: '返回登录页' })
    expect(bodies[0]).not.toHaveProperty('question_id')
  })

  it('缺少可核对的回复身份时发送禁用并提示追问走原对话', () => {
    stubFetch(() => { throw new Error('unexpected fetch') })
    render(<TodoReply {...base} questionId="" waitId="" />)
    expect(screen.getByRole('button', { name: '发送答复' })).toBeDisabled()
    expect(screen.getByText('追问会发给需求助手，不会清除该待办；此处只处理对应问题。')).toBeTruthy()
  })

  it('问题或等待身份变化后重试仍核对原意图，草稿保留', async () => {
    const bodies: Record<string, unknown>[] = []
    stubFetch((_path, init) => {
      bodies.push(postBody(init))
      return new Response(JSON.stringify({ error: 'x' }), { status: 503 })
    })
    const user = userEvent.setup()
    const { rerender } = render(<TodoReply {...base} />)
    await user.type(screen.getByLabelText('答复内容'), '内容')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(bodies.length).toBe(1))
    rerender(<TodoReply {...base} questionId="q-2" waitId="w-2" />)
    expect(screen.getByLabelText('答复内容')).toHaveValue('内容')
    await user.click(screen.getByRole('button', { name: '发送答复' }))
    await waitFor(() => expect(bodies.length).toBe(2))
    // The retry reconciles the pinned original authorization: same request
    // id, same expected wait — the moved question is never answered by this
    // retry, the Server refuses the stale wait as a definite conflict.
    expect(bodies[1].request_id).toBe(bodies[0].request_id)
    expect(bodies[1].expected_wait_id).toBe('w-1')
  })
})

describe('TicketNote（工单单独留言/转交）', () => {
  const base = {
    target: { project: 'demo', issue: '42', conversationId: 'c1' },
    waitId: 'w-9',
    scopeLabel: '仅工单团队可见',
  }

  it('走显式 issue 评论写入：payload 不带 conversation_id，只带指定材料', async () => {
    const onSent = vi.fn()
    const file = new File(['hello'], '说明.txt', { type: 'text/plain' })
    stubFetch((path, init) => {
      if (path !== '/api/conversations/talk') throw new Error('unexpected fetch: ' + path)
      expect(init?.method).toBe('POST')
      return jsonResponse({ conversation_id: 'c1', reply: '已记录' })
    })
    const user = userEvent.setup()
    render(<TicketNote {...base} files={[file]} refs={[{ name: '截图.png', ref: 'att:1' }]} onSent={onSent} />)
    expect(screen.getByTestId('ticket-note-target')).toHaveTextContent('目标：demo #42')
    expect(screen.getByTestId('ticket-note-target')).toHaveTextContent('可见范围：仅工单团队可见')
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('说明.txt')
    expect(screen.getByTestId('ticket-note-materials')).toHaveTextContent('截图.png')
    await user.type(screen.getByLabelText('留言内容'), '请补一份验收截图')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await waitFor(() => expect(onSent).toHaveBeenCalledTimes(1))
    const call = fetchCalls[0]
    expect(call.path).toBe('/api/conversations/talk')
    // Files travel as multipart; the named payload carries the identity.
    expect(call.init?.body).toBeInstanceOf(FormData)
    const form = call.init?.body as FormData
    const payload = JSON.parse(String(form.get('payload')))
    expect(payload).toMatchObject({
      project: 'demo',
      issue: '42',
      text: '请补一份验收截图',
      attachments: [{ name: '截图.png', ref: 'att:1' }],
    })
    expect(payload.request_id).toBeTruthy()
    expect(payload.expected_wait_id).toBe('w-9')
    // conversation_id never enters the write identity (connector rejects it
    // on the issue branch).
    expect(payload.conversation_id).toBeUndefined()
    expect(form.getAll('files').map((f) => (f as File).name)).toEqual(['说明.txt'])
  })

  it('waitId 缺省时 payload 不带 expected_wait_id（legacy nil 行为）', async () => {
    stubFetch(() => jsonResponse({ conversation_id: 'c1', reply: '已记录' }))
    const user = userEvent.setup()
    render(<TicketNote target={{ project: 'demo', issue: '42' }} scopeLabel='仅工单团队可见' />)
    await user.type(screen.getByLabelText('留言内容'), '留言')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await waitFor(() => expect(fetchCalls.length).toBe(1))
    const payload = JSON.parse(String(fetchCalls[0].init?.body))
    expect('expected_wait_id' in payload).toBe(false)
    expect(payload.conversation_id).toBeUndefined()
  })

  it('409 过期授权：保留草稿、身份作废、宿主回调', async () => {
    const onConflict = vi.fn()
    let calls = 0
    stubFetch((_path) => {
      calls++
      return calls === 1 ? jsonResponse({ error: '状态冲突，请核对最新工单' }, 409) : jsonResponse({ reply: '已记录' })
    })
    const user = userEvent.setup()
    render(<TicketNote {...base} onConflict={onConflict} />)
    await user.type(screen.getByLabelText('留言内容'), '留言内容')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await waitFor(() => expect(onConflict).toHaveBeenCalledWith('状态冲突，请核对最新工单'))
    expect(screen.getByLabelText('留言内容')).toHaveValue('留言内容')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await waitFor(() => expect(calls).toBe(2))
  })

  it('未知结果：保留草稿与身份，提示只读核对，不自动重发', async () => {
    let calls = 0
    stubFetch(() => {
      calls++
      return new Response(JSON.stringify({ error: '网络中断' }), { status: 503 })
    })
    const user = userEvent.setup()
    render(<TicketNote {...base} />)
    await user.type(screen.getByLabelText('留言内容'), '草稿')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    await waitFor(() => expect(screen.getByTestId('ticket-note-error')).toHaveTextContent('结果未知'))
    expect(screen.getByLabelText('留言内容')).toHaveValue('草稿')
    expect(calls).toBe(1)
    // The recheck button is a host refresh only, never another write.
    await user.click(screen.getByTestId('ticket-note-recheck'))
    expect(calls).toBe(1)
  })

  it('材料超限：不发送任何字节，本地明确提示', async () => {
    let calls = 0
    stubFetch(() => {
      calls++
      return jsonResponse({})
    })
    const user = userEvent.setup()
    const files = Array.from({ length: 11 }, (_, i) => new File(['x'], `f${i}.txt`, { type: 'text/plain' }))
    render(<TicketNote {...base} files={files} />)
    await user.type(screen.getByLabelText('留言内容'), '留言')
    await user.click(screen.getByRole('button', { name: '发送留言' }))
    expect(screen.getByTestId('ticket-note-error')).toHaveTextContent('附件上限')
    expect(calls).toBe(0)
  })
})
