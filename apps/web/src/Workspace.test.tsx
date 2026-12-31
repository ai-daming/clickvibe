import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import ConversationList from './components/ConversationList'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

describe('ConversationList', () => {
  const items: Item[] = [
    makeItem({ issue: { id: '1', title: '等待答复的工单', body: '' }, status: 'needs_input' }),
    makeItem({ issue: { id: '2', title: '进行中的工单', body: '' }, status: 'running' }),
  ]
  const itemOf = (c: ConvView) => items.find((i) => i.issue.id === c.issue_id)

  it('renders readable entries with status dots and pins waiting conversations first', () => {
    const convs = [
      makeConv({ id: 'old', issue_id: '2' }),
      makeConv({ id: 'new', issue_id: '1' }),
      makeConv({ id: 'draft', messages: [{ at: '', role: 'user', text: '想要一个日历视图。' }] }),
    ]
    render(
      <ConversationList
        conversations={convs}
        itemOf={itemOf}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled={true}
      />,
    )
    const entries = screen.getAllByRole('listitem')
    expect(entries[0]).toHaveTextContent('#1 等待答复的工单')
    expect(entries[0]).toHaveTextContent('置顶')
    expect(entries[1]).toHaveTextContent('#2 进行中的工单')
    expect(entries[2]).toHaveTextContent('想要一个日历视图。')
    expect(entries[2]).toHaveTextContent('讨论中')
  })

  it('filters by project', async () => {
    const user = userEvent.setup()
    localStorage.setItem('cv-workbench-project','beta')
    vi.stubGlobal('fetch', vi.fn(async (path:string) => {
      if(path === '/api/projects') return jsonResponse({projects:['demo','beta']})
      if(path === '/api/conversations') return jsonResponse({conversations:[makeConv({id:'a',project:'demo'}),makeConv({id:'b',project:'beta'})]})
      return jsonResponse({items:[]})
    }))
    render(<Workspace/>)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('beta')
    await screen.findByRole('listitem')
    expect(screen.getAllByRole('listitem').length).toBe(1)
    expect(screen.getByRole('button', { name: /新建需求/ })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /新建需求/ }))
  })
})

describe('Workspace: stale response guard', () => {
  it('never lets a late detail response overwrite the newly selected conversation', async () => {
    let release!: (v: Response) => void
    const slow = new Promise<Response>((resolve) => {
      release = resolve
    })
    const convA = makeConv({ id: 'a', messages: [{ at: '', role: 'user', text: '会话A内容' }] })
    const convB = makeConv({ id: 'b', messages: [{ at: '', role: 'user', text: '会话B内容' }] })
    const fetchMock = vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [convA, convB] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
      if (path.includes('/api/conversations/a')) return slow
      if (path.includes('/api/conversations/b')) return jsonResponse(convB)
      throw new Error('unexpected: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    // Both conversations visible
    await flushInitialLoad()
    expect(screen.getByRole('button', { name: /会话A内容/ })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /会话A内容/ }))
    // Immediately switch to B before A's slow response arrives.
    await user.click(screen.getByRole('button', { name: /会话B内容/ }))
    expect((await screen.findAllByText('会话B内容')).length).toBeGreaterThan(0)
    release(jsonResponse(convA))
    await new Promise((r) => setTimeout(r, 20))
    const chat = screen.getByLabelText('对话')
    expect(chat).toHaveTextContent('会话B内容')
    expect(chat).not.toHaveTextContent('会话A内容')
  })

  it('shows an action failure inside the selected conversation', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const item = makeItem({ status: 'running' })
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true)
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
        if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
        if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ item, messages: [] })
        if (path.startsWith('/api/logs/collaboration')) {
          return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
        }
        if (path === '/api/actions') {
          return new Response('{"error":"internal"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        }
        throw new Error('unexpected: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: ticket execution actions live on the exact (project, issue)
    // standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const chatPane = await screen.findByRole('region', { name: '对话' })
    await user.click(within(screen.getByRole('region', { name: '对话' })).getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '取消工单' }))
    expect(await within(chatPane).findByRole('alert')).toHaveTextContent('内部错误')
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    confirmSpy.mockRestore()
  })

  it('shows a list read failure without losing the rest of the page', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) {
          return new Response('{"error":"x"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        }
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
        throw new Error('unexpected: ' + path)
      }),
    )
    render(<Workspace />)
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
    // The starter page remains usable.
    expect(screen.getByLabelText('需求描述')).toBeInTheDocument()
  })
})

describe('Workspace discussion deadline', () => {
  it.each([true, false])('waits for the configured round after sending (screenshot=%s)', async (screenshot) => {
    const deadlines: number[] = []
    const native = vi.spyOn(AbortSignal, 'timeout').mockImplementation((ms) => {
      deadlines.push(ms)
      return new AbortController().signal
    })
    let talkTimeout = 0
    let submitted: BodyInit | null | undefined
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects') return jsonResponse({ ...projectsResponse(), round_timeout_ms: 990_000 })
      if (path === '/api/conversations/talk') {
        talkTimeout = deadlines[deadlines.length - 1]
        submitted = init?.body
        return jsonResponse({}, 503)
      }
      return jsonResponse({ conversations: [], items: [] })
    }))
    try {
      render(<Workspace />)
      await screen.findAllByRole('option', { name: 'demo' })
      fireEvent.change(screen.getByLabelText('选择项目'), { target: { value: 'demo' } })
      const input = screen.getByLabelText('需求描述')
      fireEvent.change(input, { target: { value: '控制台问题' } })
      if (screenshot) {
        const file = new File(['png'], 'image.png', { type: 'image/png' })
        fireEvent.paste(input, { clipboardData: { files: [file], items: [] } })
      }
      fireEvent.click(screen.getByRole('button', { name: /发送/ }))
      await screen.findByText(/服务暂时不可用/)
      expect(submitted instanceof FormData).toBe(screenshot)
      expect(talkTimeout).toBeGreaterThan(990_000)
      expect(deadlines[0]).toBe(30_000)
      expect(input).toHaveValue('控制台问题')
    } finally {
      native.mockRestore()
    }
  })
})

it('reopens a first discussion by its receipt after leaving the new requirement page', async () => {
  const existing = makeConv({ id: 'existing', messages: [{ at: '', role: 'user', text: '已有讨论' }] })
  const created = makeConv({ id: 'created', messages: [{ at: '', role: 'user', text: '迟到回执的需求' }] })
  let finishSend!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => { finishSend = resolve })
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
    if (path === '/api/conversations') return jsonResponse({ conversations: [existing] })
    if (path === '/api/conversations/talk') return pending
    if (path === '/api/conversations/existing') return jsonResponse(existing)
    if (path === '/api/conversations/created') return jsonResponse(created)
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  render(<Workspace />)

  await user.type(await screen.findByLabelText('需求描述'), '迟到回执的需求')
  await user.click(screen.getByRole('button', { name: /发送需求/ }))
  await user.click(await screen.findByRole('button', { name: /已有讨论/ }))
  expect(await screen.findByLabelText('对话')).toHaveTextContent('已有讨论')
  await act(async () => finishSend(jsonResponse({ conversation_id: created.id, reply: '已收到' })))
  expect(screen.getByLabelText('对话')).toHaveTextContent('已有讨论')
  await user.click(screen.getByRole('button', { name: '新建需求' }))
  expect(screen.getByRole('button', { name: /发送需求/ })).toBeDisabled()
  await user.click(screen.getByRole('button', { name: '核对原会话' }))
  await user.click(await screen.findByRole('button', { name: '打开原会话' }))
  expect(await screen.findByLabelText('对话')).toHaveTextContent('迟到回执的需求')
  expect(fetchMock.mock.calls.filter(([path]) => path === '/api/conversations/talk')).toHaveLength(1)
})

it('opens a new discussion only after reading its snapshot and retries the read without resending', async () => {
  const item = makeItem({ status: 'running' })
  const conv = makeConv({ id: 'created', issue_id: item.issue.id })
  const snapshotPath = '/api/conversations/created'
  let finishFirstRead!: (response: Response) => void
  const firstRead = new Promise<Response>((resolve) => { finishFirstRead = resolve })
  const read = vi.fn()
    .mockReturnValueOnce(firstRead)
    .mockResolvedValueOnce(jsonResponse(conv))
    .mockResolvedValueOnce(jsonResponse({}, 503))
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
    if (path === '/api/conversations') return jsonResponse({ conversations: [conv] })
    if (path === '/api/conversations/talk') return jsonResponse({ conversation_id: conv.id, reply: '已收到' })
    if (path === snapshotPath) return read()
    if (path === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item, messages: [] })
    return jsonResponse({})
  })
  vi.stubGlobal('fetch', fetchMock)
  render(<Workspace />)

  fireEvent.change(await screen.findByLabelText('需求描述'), { target: { value: '首条需求' } })
  fireEvent.click(screen.getByRole('button', { name: /开始讨论/ }))
  await waitFor(() => expect(read).toHaveBeenCalledTimes(1))
  expect(screen.queryByLabelText('需求讨论输入框')).not.toBeInTheDocument()
  expect(screen.getByText('正在打开会话…')).toBeVisible()

  await act(async () => finishFirstRead(jsonResponse({}, 503)))
  expect(await screen.findByRole('alert')).toHaveTextContent('读取 demo 的会话失败：服务暂时不可用')
  expect(screen.queryByLabelText('需求讨论输入框')).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: '重试读取' }))

  const input = await screen.findByLabelText('需求讨论输入框')
  fireEvent.change(input, { target: { value: '后续草稿' } })
  const file = new File(['png'], 'follow-up.png', { type: 'image/png' })
  fireEvent.paste(input, { clipboardData: { files: [file], items: [] } })
  const recent = within(screen.getByRole('complementary', { name: '会话列表' }))
  fireEvent.click(recent.getByRole('button', { name: /#42 登录页记住我/ }))
  expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用')
  expect(screen.getByLabelText('需求讨论输入框')).toBe(input)
  expect(input).toHaveValue('后续草稿')
  expect(screen.getByText(/follow-up\.png/)).toBeInTheDocument()
  expect(read).toHaveBeenCalledTimes(3)
  expect(fetchMock.mock.calls.filter(([path]) => path === '/api/conversations/talk')).toHaveLength(1)
})

it('shows a recovered issue binding in Workspace while an older conversation list is in flight', async () => {
  const at = '2026-12-24T00:00:00Z'
  const original = makeConv({
    id: 'recover-confirm-list',
    messages: [
      { at, role: 'user', text: '原始私有需求' },
      { at, role: 'assistant', text: '请核对草稿', draft_version: 1 },
    ],
    drafts: [{ at, version: 1, title: '需求草稿', body: '契约正文', duplicates: [{ id: '41', title: '相似需求' }] }],
    round: { state: 'done' },
  })
  const item = makeItem({ issue: { id: '88', title: '核对后创建的工单', body: '契约正文' }, status: 'available' })
  const bound = { ...original, issue_id: '88', confirms: { '1': { at, issue_id: '88' } } }
  const detailPath = `/api/conversations/${original.id}`
  let current = original
  let boundOnServer = false
  let finishOldList!: (response: Response) => void
  const oldList = new Promise<Response>((resolve) => { finishOldList = resolve })
  let finishNewList!: (response: Response) => void
  const newList = new Promise<Response>((resolve) => { finishNewList = resolve })
  const list = vi.fn()
    .mockImplementationOnce(() => jsonResponse({ conversations: [] }))
    .mockImplementationOnce(() => jsonResponse({ conversations: [current] })) // First-send ref lookup.
    .mockImplementationOnce(() => jsonResponse({ conversations: [current] }))
    .mockReturnValueOnce(oldList) // List refresh triggered by the detail retry.
    .mockReturnValue(newList)
  const read = vi.fn()
    .mockImplementationOnce(() => jsonResponse({}, 503))
    .mockImplementation(() => jsonResponse(boundOnServer ? bound : current))
  const readItems = vi.fn(() => jsonResponse({ items: boundOnServer ? [item] : [] }))
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path === '/api/conversations') return list()
    if (path.startsWith('/api/items?project=demo')) return readItems()
    if (path === detailPath) return read()
    if (path === '/api/conversations/talk') {
      const { client_ref } = JSON.parse(String(init?.body))
      current = { ...original, round: { state: 'done', ref: client_ref } }
      return jsonResponse({}, 503)
    }
    if (path === '/api/conversations/confirm') {
      boundOnServer = true
      return jsonResponse({}, 503)
    }
    if (path === '/api/issues/discussion?project=demo&issue=88') return jsonResponse({ item, messages: [] })
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  render(<Workspace />)
  const side = () => within(screen.getByRole('complementary', { name: '会话列表' }))
  const main = () => within(screen.getByTestId('workspace'))

  fireEvent.change(await screen.findByLabelText('需求描述'), { target: { value: '原始私有需求' } })
  await user.click(screen.getByRole('button', { name: /开始讨论/ }))
  await user.click(await screen.findByRole('button', { name: '打开原会话' }))
  await user.click(await screen.findByRole('button', { name: '重试读取' }))
  expect(await side().findByRole('button', { name: /原始私有需求.*讨论中/ })).toHaveAttribute('aria-current', 'true')
  expect(list).toHaveBeenCalledTimes(4)
  await user.click(screen.getByRole('checkbox', { name: '已核对相似 Issue，确认为不同需求' }))
  await user.click(screen.getByRole('button', { name: '确认新建' }))
  await user.click(await screen.findByRole('button', { name: '核对原操作' }))

  expect(await screen.findByLabelText('需求讨论输入框')).toBeVisible()
  expect(side().getByRole('button', { name: /#88/ })).toHaveAttribute('aria-current', 'true')
  expect(read).toHaveBeenCalledTimes(3)
  await user.click(side().getByRole('button', { name: '全部会话' }))
  await user.type(screen.getByRole('searchbox', { name: '搜索会话' }), '#88')
  // #1145: the selected conversation also shows the ticket as a read-only
  // header record, so match the search-result row by its full title.
  expect(main().getByRole('button', { name: /#88 核对后创建的工单/ })).toBeVisible()

  await act(async () => finishOldList(jsonResponse({ conversations: [current] })))
  expect(main().getByRole('button', { name: /#88 核对后创建的工单/ })).toBeVisible()
  await user.click(main().getByRole('button', { name: /#88 核对后创建的工单/ }))
  expect(await screen.findByLabelText('对话')).toHaveTextContent('原始私有需求')
  expect(side().getByRole('button', { name: /#88/ })).toHaveAttribute('aria-current', 'true')
  expect(read).toHaveBeenCalledTimes(4)

  await user.click(side().getByRole('button', { name: '工单列表' }))
  expect(await main().findByText('核对后创建的工单')).toBeVisible()
  expect(readItems).toHaveBeenCalledTimes(3)
  expect(fetchMock.mock.calls.filter(([, init]) => init?.method === 'POST').map(([path]) => path)).toEqual([
    '/api/conversations/talk', '/api/conversations/confirm',
  ])
  await act(async () => finishNewList(jsonResponse({ conversations: [bound] })))
})

it.each([false, true])('keeps the second unsent message after a failed refresh (file=%s)', async (withFile) => {
  const original = makeConv({ id: `stale-talk-${withFile}`, messages: [{ at: '', role: 'user', text: '原讨论' }] })
  const detailPath = `/api/conversations/${original.id}`
  const talkPath = '/api/conversations/talk'
  const message = '请补充这个场景'
  const firstFile = new File(['one'], 'report.txt')
  const nextFile = new File(['two'], 'report.txt')
  const recorded: ConvView = { ...original, messages: [...original.messages, {
    role: 'user', at: '2026-12-24T00:00:00Z', text: message, request_id: 'server-first',
    attachments: withFile ? [{ id: 'first', name: firstFile.name, size: firstFile.size, ref: `${detailPath}/materials/first` }] : [],
  }] }
  const read = vi.fn()
    .mockResolvedValueOnce(jsonResponse(original))
    .mockResolvedValueOnce(jsonResponse({}, 503))
    .mockImplementation(() => jsonResponse(recorded))
  const post = vi.fn()
    .mockResolvedValueOnce(jsonResponse({ conversation_id: original.id }))
    .mockRejectedValueOnce(new TypeError('offline'))
    .mockImplementation(() => jsonResponse({ conversation_id: original.id }))
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse(projectsResponse())
    if (path === '/api/conversations') return jsonResponse({ conversations: [original] })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
    if (path === detailPath) return read()
    if (path === talkPath) return post(init?.body)
    throw new Error('unexpected: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  render(<Workspace />)
  await user.click(await screen.findByRole('button', { name: /原讨论/ }))
  const composer = await screen.findByRole('textbox', { name: '需求讨论输入框' })
  const chat = within(screen.getByRole('region', { name: '对话' }))
  const fill = (file: File) => {
    fireEvent.change(composer, { target: { value: message } })
    if (withFile) fireEvent.paste(composer, { clipboardData: { files: [file], items: [] } })
  }
  const send = () => user.click(chat.getByRole('button', { name: '发送' }))
  fill(firstFile)
  await send()
  expect(await screen.findByRole('button', { name: '重试读取' })).toBeVisible()
  expect(chat.queryByText(message)).not.toBeInTheDocument()
  expect(composer).toHaveValue('')
  fill(nextFile)
  await send()
  expect(await chat.findByRole('alert')).toHaveTextContent('结果未确认')
  expect(chat.getByRole('button', { name: '发送' })).toBeDisabled()
  await user.click(chat.getByRole('button', { name: '核对原操作' }))
  expect(await chat.findByText(message, { selector: 'p' })).toBeVisible()
  expect(composer).toHaveValue(message)
  if (withFile) expect(chat.getByRole('button', { name: '移除 report.txt' })).toBeDisabled()
  expect(chat.queryByText(/已在原会话核实消息与材料送达/)).not.toBeInTheDocument()
  expect(chat.getByRole('button', { name: '发送' })).toBeDisabled()
  await user.click(chat.getByRole('button', { name: '已核对，继续编辑' }))
  expect(composer).toHaveValue(message)
  expect(post).toHaveBeenCalledTimes(2)
  if (withFile) expect(chat.getByRole('button', { name: '移除 report.txt' })).toBeEnabled()
  await send()
  await waitFor(() => expect(composer).toHaveValue(''))
  expect(fetchMock.mock.calls.filter(([path]) => path === detailPath || path === talkPath).map(([path, init]) => [
    init?.method ?? 'GET', path,
  ])).toEqual([
    ['GET', detailPath], ['POST', talkPath], ['GET', detailPath], ['POST', talkPath],
    ['GET', detailPath], ['POST', talkPath], ['GET', detailPath],
  ])
  if (withFile) {
    expect((post.mock.calls[0][0] as FormData).get('files')).toBe(firstFile)
    expect((post.mock.calls[1][0] as FormData).get('files')).toBe(nextFile)
    expect((post.mock.calls[2][0] as FormData).get('files')).toBe(nextFile)
  }
})

describe('Workspace private operation recovery', () => {
  async function open(id: string, read: (original: ConvView) => Response | Promise<Response>, post: (body: unknown) => Response | Promise<Response>) {
    const original = makeConv({ id, messages: [{ at: '', role: 'user', text: '原私有讨论' }] })
    const item = makeItem()
    vi.stubGlobal('fetch', vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/projects') return jsonResponse({ ...projectsResponse(), projects: ['demo', 'beta'] })
      if (path === '/api/conversations') return jsonResponse({ conversations: [original] })
      if (path.startsWith('/api/items?project=')) return jsonResponse({ items: [item] })
      if (path === `/api/conversations/${id}`) return read(original)
      if (path === '/api/conversations/talk') return post(init?.body)
      if (path.startsWith('/api/issues/discussion?')) return jsonResponse({ item, messages: [] })
      throw new Error('unexpected: ' + path)
    }))
    render(<Workspace />)
    const user = userEvent.setup()
    const select = async () => user.click(await screen.findByRole('button', { name: /原私有讨论/ }))
    await select()
    const input = await screen.findByRole('textbox', { name: '需求讨论输入框' })
    const chat = () => within(screen.getByRole('region', { name: '对话' }))
    const send = () => user.click(chat().getByRole('button', { name: '发送' }))
    return { user, select, input, chat, send }
  }

  function fill(input: HTMLElement, value: string, file: File) {
    fireEvent.change(input, { target: { value } })
    fireEvent.paste(input, { clipboardData: { files: [file], items: [] } })
  }

  it.each(['hang', '503'])('shows the saved 499 message and file even if a follow-up read would %s', async (failure) => {
    const id = `saved-499-${failure}`
    const ref = `/api/conversations/${id}/materials/saved`
    const file = new File(['spec'], 'spec.txt')
    const message = '服务端已保存这条消息'
    const read = vi.fn()
      .mockImplementationOnce((original: ConvView) => jsonResponse(original))
      .mockImplementation((original: ConvView) => jsonResponse({ ...original, messages: [...original.messages, {
        at: '', role: 'user', text: message, attachments: [{ id: 'saved', name: file.name, size: file.size, ref }],
      }] }))
    const post = vi.fn(() => jsonResponse({}, 499))
    const { user, input, chat, send } = await open(id, read, post)
    fill(input, message, file)
    await send()
    // A bare 499 stays unknown: the draft and its attachment are kept and
    // the outcome must be reconciled by hand.
    expect(await chat().findByRole('alert')).toHaveTextContent('结果未确认')
    expect(input).toBeDisabled()
    expect(input).toHaveValue(message)
    expect(chat().getByRole('button', { name: '移除 spec.txt' })).toBeDisabled()
    expect(post).toHaveBeenCalledTimes(1)
    // The check read shows the saved message and its file; the user keeps
    // the draft and decides — nothing is re-sent automatically.
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    expect(await chat().findByText(message, { selector: 'p' })).toBeVisible()
    expect(chat().getByRole('link', { name: '下载 spec.txt' })).toHaveAttribute('href', ref + '?download=1')
    expect(read).toHaveBeenCalledTimes(2)
    expect(post).toHaveBeenCalledTimes(1)
  })

  it('ignores an older refresh that finishes after the verified snapshot is displayed', async () => {
    let finishRefresh!: (response: Response) => void
    const refresh = new Promise<Response>((resolve) => { finishRefresh = resolve })
    const read = vi.fn()
      .mockImplementationOnce((original: ConvView) => jsonResponse(original))
      .mockReturnValueOnce(refresh)
      .mockImplementationOnce((original: ConvView) => jsonResponse({
        ...original, messages: [...original.messages, { at: '', role: 'user', text: '核对读取的已保存文字' }],
      }))
    const post = vi.fn(() => jsonResponse({}, 499))
    const { user, select, input, chat, send } = await open('verify-beats-refresh', read, post)
    fireEvent.change(input, { target: { value: '核对读取的已保存文字' } })
    await send()
    // Bare 499: unknown outcome, draft kept. Leaving and returning starts
    // the next read, which hangs.
    expect(await chat().findByRole('alert')).toHaveTextContent('结果未确认')
    await select()
    expect(read).toHaveBeenCalledTimes(2)
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    const edit = await chat().findByRole('button', { name: '已核对，继续编辑' })
    await act(async () => finishRefresh(jsonResponse(read.mock.calls[0][0])))
    // The stale older refresh lands after the verified snapshot: neither
    // the saved message nor the pending state may regress.
    expect(chat().getByText('核对读取的已保存文字', { selector: 'p' })).toBeVisible()
    expect(input).toBeDisabled()
    expect(post).toHaveBeenCalledTimes(1)
    await user.click(edit)
    expect(input).toBeEnabled()
    expect(input).toHaveValue('核对读取的已保存文字')
    expect(post).toHaveBeenCalledTimes(1)
  })

  it.each(['conversation', 'project'])('can recheck after leaving the %s while an older check is pending', async (scope) => {
    let finishOldCheck!: (response: Response) => void
    const slow = new Promise<Response>((resolve) => { finishOldCheck = resolve })
    const read = vi.fn<(original: ConvView) => Response | Promise<Response>>((original) => jsonResponse(original))
      .mockImplementationOnce((original) => jsonResponse(original))
      .mockReturnValueOnce(slow)
      .mockImplementationOnce((original) => jsonResponse(original))
      .mockImplementationOnce((original) => jsonResponse({
        ...original, messages: [...original.messages, { at: '', role: 'user', text: '返回后重新核对的文字' }],
      }))
    const post = vi.fn()
      .mockImplementationOnce(() => { throw new TypeError('Failed to fetch') })
      .mockImplementation(() => jsonResponse({ conversation_id: 'recheck' }))
    const { user, select, input, chat, send } = await open(`recheck-after-${scope}`, read, post)
    fill(input, '返回后重新核对的文字', new File(['original'], 'kept.txt'))
    await send()
    // Unknown outcome: the pending write survives leaving and returning.
    await chat().findByRole('alert')
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    expect(read).toHaveBeenCalledTimes(2)
    if (scope === 'project') {
      await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
      await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    } else {
      await user.click(screen.getByRole('button', { name: /新建需求/ }))
      expect(screen.getByRole('textbox', { name: '需求描述' })).toBeVisible()
    }
    await select()
    const restored = await screen.findByRole('textbox', { name: '需求讨论输入框' })
    expect(restored).toHaveValue('返回后重新核对的文字')
    expect(restored).toBeDisabled()
    expect(chat().getByRole('button', { name: '移除 kept.txt' })).toBeDisabled()
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    const edit = await chat().findByRole('button', { name: '已核对，继续编辑' })
    await act(async () => finishOldCheck(jsonResponse({ ...read.mock.calls[0][0], issue_id: '42' })))
    expect(chat().getByText('返回后重新核对的文字', { selector: 'p' })).toBeVisible()
    await user.click(edit)
    expect(restored).toBeEnabled()
    expect(chat().getByRole('button', { name: '移除 kept.txt' })).toBeEnabled()
    expect(read).toHaveBeenCalledTimes(4)
    expect(post).toHaveBeenCalledTimes(1)
    // Only an explicit gesture writes again after the reconciliation.
    await send()
    await waitFor(() => expect(post).toHaveBeenCalledTimes(2))
  })

  it.each(['unknown', 'check binding', 'late receipt', 'late failure', 'rejected'])('isolates the issue composer from a private talk at binding (%s)', async (state) => {
    const id = `private-before-binding-${state.replace(/ /g, '-')}`
    const read = vi.fn((original: ConvView) => jsonResponse({ ...original, issue_id: '42' }))
      .mockImplementationOnce((original) => jsonResponse(original))
    let receipt!: (response: Response) => void
    const pending = new Promise<Response>((resolve) => { receipt = resolve })
    const unknown = state === 'unknown' || state === 'check binding'
    const post = vi.fn()
      .mockImplementationOnce(() => {
        if (unknown) throw new TypeError('Failed to fetch')
        if (state === 'rejected') return jsonResponse({}, 400)
        return pending
      })
      .mockImplementation(() => jsonResponse({ conversation_id: id }))
    const { user, input, select, chat, send } = await open(id, read, post)
    const privateFile = new File(['private'], 'private.txt')
    fill(input, '私有讨论材料正文', privateFile)
    await send()
    if (unknown) expect(await chat().findByRole('alert')).toHaveTextContent('结果未确认')
    if (state === 'rejected') expect(await chat().findByRole('status')).toHaveTextContent('失败')
    if (state === 'check binding') await user.click(chat().getByRole('button', { name: '核对原操作' }))
    else await select()
    const issueInput = await screen.findByRole('textbox', { name: '需求讨论输入框' })
    // #953: one composer per conversation. The pending private write keeps
    // its unsent draft across the binding (recovery, not loss) and never
    // reports a false failure in the bound view.
    expect(issueInput).toHaveValue('私有讨论材料正文')
    // A definite rejection released the pending write at once: only the
    // composer draft remains. An unresolved write stays scoped to this
    // conversation — its own recovery controls, locked attachment — and
    // never reports an issue-directed failure in the bound view.
    if (state === 'rejected') {
      expect(chat().getByRole('button', { name: '移除 private.txt' })).toBeEnabled()
      expect(screen.getByRole('button', { name: '发送' })).toBeEnabled()
    } else if (state === 'late receipt' || state === 'late failure') {
      // The first POST is still in flight until the receipt resolves.
      expect(chat().getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
      expect(screen.getByRole('button', { name: '发送中…' })).toBeDisabled()
    } else if (state === 'check binding') {
      expect(await chat().findByText(/无法确认本次消息和材料是否送达/)).toBeVisible()
      expect(chat().getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
      expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    } else if (state === 'unknown') {
      expect(chat().getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
      expect(chat().getByRole('alert')).toHaveTextContent('结果未确认')
      expect(screen.getByRole('button', { name: '发送' })).toBeDisabled()
    } else {
      // Late receipt/failure: the first POST is still in flight, so the
      // composer only shows the busy state until the turn resolves.
      expect(chat().getByRole('button', { name: '移除 private.txt' })).toBeDisabled()
      expect(screen.getByRole('button', { name: '发送中…' })).toBeDisabled()
    }
    expect(post).toHaveBeenCalledTimes(1)
    if (state === 'late receipt') await act(async () => receipt(jsonResponse({ conversation_id: id })))
    if (state === 'late failure') await act(async () => receipt(jsonResponse({}, 499)))
    // A late confirmed receipt settles the talk: the draft clears because
    // the message is in the conversation history. A late 499 keeps the
    // unresolved pending and its draft recoverable.
    if (state === 'late receipt') {
      // A confirmed matching receipt settles the write: the draft clears
      // because the message is in the conversation history.
      expect(await screen.findByLabelText('需求讨论输入框')).toHaveValue('')
    } else {
      // A bare 499 stays unknown: the draft is kept for the user decision.
      expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('私有讨论材料正文')
    }
    const privateBody = post.mock.calls[0][0] as FormData
    expect(privateBody.getAll('files')).toEqual([privateFile])
    // #953: the main composer always talks on its conversation; the private
    // pending write never turns into an issue write.
    expect(JSON.parse(String(privateBody.get('payload')))).toMatchObject({ conversation_id: id, text: '私有讨论材料正文' })
  })
})

describe('Workspace issue details', () => {
  const item = makeItem({
    blocked_by: ['demo#41', 'beta#42'],
    waiting_for: ['beta#42'],
    progress: {
      stage: '独立评审', pulse: '正在检查变更', needs_action: false,
      members: [{ id: 'reviewer-1', role: 'reviewer', state: 'running', activity: '检查变更' }],
    },
  })
  const discussion = '/api/issues/discussion?project=demo&issue=42'
  const focusIssue = { project: 'demo', issue: '42', nonce: 1 }

  function setup(read = async () => jsonResponse({ item, messages: [] })) {
    const fetch = vi.fn(async (path: string) => {
      if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'beta'] })
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
      if (path.startsWith('/api/logs/collaboration?')) {
        const project = new URLSearchParams(path.split('?')[1]).get('project')
        return jsonResponse({ project, issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      if (path === discussion) return read()
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [], complete: true })
      if (path === '/api/issues/discussion?project=beta&issue=42') {
        return jsonResponse({
          item: makeItem({ project: 'beta', issue: { id: '42', title: 'Beta 工单', body: '' } }),
          messages: [{ at: '', role: 'lead', text: 'Beta 独立历史' }],
        })
      }
      return jsonResponse({})
    })
    vi.stubGlobal('fetch', fetch)
    return fetch
  }

  it('opens the external issue and keeps its records inside project observation', async () => {
    const fetch = setup()
    const onLocate = vi.fn()
    function Desk() {
      const [focus, setFocus] = useState<typeof focusIssue | null>(focusIssue)
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} onLocate={onLocate} />
    }
    render(<Desk />)
    const rail = within(await screen.findByRole('complementary', { name: '进展与详情' }))
    expect(rail.getByText('独立评审')).toBeInTheDocument()
    expect(rail.getByText(/reviewer-1/)).toBeInTheDocument()
    fireEvent.click(rail.getByText('依赖'))
    expect(rail.getByText('beta#42')).toBeVisible()
    fireEvent.click(rail.getByRole('button', { name: '执行日志' }))
    await waitFor(() =>
      expect(fetch.mock.calls.map(([path]) => path)).toContain('/api/logs?project=demo&issue=42&page=1'),
    )
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('demo')
    expect(screen.getByLabelText('日志项目筛选')).toBeDisabled()
    expect(onLocate).not.toHaveBeenCalled()
    expect(fetch.mock.calls.map(([path]) => path)).not.toContain('/api/conversations/talk')
  })

  it('navigates a project locate without an outer callback and closes narrow details', async () => {
    // A real bound session: the server-assigned conversation id keeps the
    // conversation view instead of the source-less ticket detail dialog.
    const fetch = setup(async () => jsonResponse({ id: 'c-bound-42', continued_discussion: true, item, messages: [] }))
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    function Desk() {
      const [focus, setFocus] = useState<typeof focusIssue | null>(focusIssue)
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<Desk />)
    await screen.findByLabelText('需求讨论输入框')
    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    fireEvent.click(toggle)
    const dialog = screen.getByRole('dialog', { name: '进展与详情' })
    fireEvent.click(within(dialog).getByRole('button', { name: '执行日志' }))
    await waitFor(() =>
      expect(fetch.mock.calls.map(([path]) => path)).toContain('/api/logs?project=demo&issue=42&page=1'),
    )
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('demo')
  })

  it('keeps a failed external entry retryable at the original project and issue', async () => {
    const read = vi.fn().mockResolvedValueOnce(jsonResponse({}, 503)).mockResolvedValueOnce(jsonResponse({
      item, messages: [{ at: '', role: 'lead', text: '原工单已恢复读取' }],
    }))
    const fetch = setup(read)
    const user = userEvent.setup()
    function Desk() {
      const [focus, setFocus] = useState<typeof focusIssue | null>(focusIssue)
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<Desk />)
    expect(await screen.findByRole('alert')).toHaveTextContent('demo #42')
    await user.click(screen.getByRole('button', { name: '重试读取' }))
    expect(await screen.findByText('原工单已恢复读取')).toBeInTheDocument()
    // The source-less snapshot (no server conversation id) opens the
    // standalone ticket detail directly (#953): the third discussion read
    // is the detail's own read of the same ticket.
    expect(screen.getByTestId('ticket-detail')).toBeInTheDocument()
    expect(fetch.mock.calls.filter(([path]) => path === discussion)).toHaveLength(3)
  })

  it('keeps the conversation mounted and returns focus after closing narrow details', async () => {
    setup()
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    render(<Workspace focusIssue={focusIssue} />)
    const input = await screen.findByLabelText('需求讨论输入框')
    fireEvent.change(input, { target: { value: '待续写的内容' } })
    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    const dialog = screen.getByRole('dialog', { name: '进展与详情' })
    expect(within(dialog).getByRole('button', { name: '关闭详情' })).toHaveFocus()
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(toggle).toHaveFocus()
    expect(screen.getByLabelText('需求讨论输入框')).toBe(input)
    expect(input).toHaveValue('待续写的内容')
  })

  it.each([200, 503])('isolates a late discussion response (%s) from a same-number issue in another project', async (status) => {
    let finish!: (response: Response) => void
    const read = vi.fn(() => new Promise<Response>((resolve) => { finish = resolve }))
    setup(read)
    const { rerender } = render(<Workspace focusIssue={focusIssue} />)
    await waitFor(() => expect(read).toHaveBeenCalled())
    rerender(<Workspace focusIssue={{ project: 'beta', issue: '42', nonce: 2 }} />)
    // #953: the plain Lead reply now reads back in the detail comments as
    // well as the rail, so the same confirmed text may legitimately render
    // in both places. Assert inside the detail's own visible comment region.
    const detail = await screen.findByTestId('ticket-detail')
    const detailComments = within(detail).getByTestId('ticket-detail-comments')
    expect(await within(detailComments).findByText('Beta 独立历史')).toBeVisible()
    await act(async () => finish(jsonResponse({
      item, messages: [{ at: '', role: 'lead', text: 'Demo 迟到历史' }],
    }, status)))
    expect(within(detail).queryByText('Demo 迟到历史')).not.toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(within(detailComments).getByText('Beta 独立历史')).toBeVisible()
  })
})

// #838 Workspace integration regression: the issue body tab is the confirmed
// entry for adopting or rejecting a pending body proposal. These tests drive
// the real Workspace against a mocked API and assert the decision payload,
// the refresh of body/proposal/todo data after a decision, and the stale
// proposal (409) path where the old decision must not be auto-resent.
describe('Workspace issue body proposal decisions', () => {
  const proposalOf = (id: string, body: string) => ({
    title: '修正登录提示', body, reason: '修正措辞', digest: 'd-' + id, id,
  })
  const itemWithProposal = (patch: Partial<Item> = {}) => makeItem({
    issue: { id: '42', title: '登录页记住我', body: '现行正文内容' },
    status: 'needs_input',
    proposal: proposalOf('p9', '提案正文内容'),
    ...patch,
  })

  // Mocks the API surface Workspace touches while deciding a body proposal.
  // Detail reads after the first one park on a gate so a test can install the
  // refreshed data before the decision-triggered refresh observes it.
  function bodyScenario(opts: {
    projects?: string[]
    convs: ConvView[]
    items: Item[]
    postScript?: Array<'ok' | 'disconnect' | { status: number; error: string }>
  }) {
    const projects = opts.projects ?? ['demo']
    let itemsNow = opts.items
    let posts: Record<string, unknown>[] = []
    let itemReads = 0
    let detailReads = 0
    let discussionReads = 0
    let gated = false
    const pending = new Map<string, (v: Response) => void>()

    const convOf = (id: string) => opts.convs.find((c) => c.id === id)
    const itemFor = (project: string | null, issue: string | null) =>
      itemsNow.find((i) => (!project || i.project === project) && i.issue.id === issue) ?? itemsNow[0]

    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      const base = path.split('?')[0]
      const query = new URLSearchParams(path.split('?')[1] ?? '')
      if (base === '/api/projects') return jsonResponse({ projects, model_enabled: true })
      if (base === '/api/conversations') return jsonResponse({ conversations: opts.convs })
      if (base === '/api/items') {
        itemReads++
        const project = query.get('project')
        return jsonResponse({ items: itemsNow.filter((i) => i.project === project) })
      }
      const convDetail = base.startsWith('/api/conversations/') && convOf(base.split('/')[3])
      if (convDetail || base === '/api/issues/discussion') {
        const n = detailReads++
        if (base === '/api/issues/discussion') discussionReads++
        const payload = () => {
          if (base === '/api/issues/discussion') {
            return { item: itemFor(query.get('project'), query.get('issue')), messages: [] }
          }
          const conv = convOf(base.split('/')[3]) ?? opts.convs[0]
          return { ...conv, item: itemFor(conv.project, conv.issue_id ?? '') }
        }
        if (n > 0 && gated) {
          return new Promise<Response>((resolve) => pending.set(base, resolve))
        }
        return jsonResponse(payload())
      }
      if (base === '/api/issues/body') {
        posts.push(JSON.parse(String(init?.body)))
        const step = opts.postScript?.[posts.length - 1] ?? 'ok'
        if (step === 'disconnect') throw new TypeError('Failed to fetch')
        return step === 'ok' ? jsonResponse({ ok: true }) : jsonResponse({ error: step.error }, step.status)
      }
      if (base === '/api/logs/collaboration') {
        return jsonResponse({ project: query.get('project'), issue: query.get('issue'), members: [], review: { rounds: [], ready: false } })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)

    return {
      posts: () => posts,
      itemReads: () => itemReads,
      detailReads: () => detailReads,
      discussionReads: () => discussionReads,
      // Park every detail read after the first until releaseRefresh/failRefresh.
      holdRefresh: () => { gated = true },
      // Let the parked detail reads fail, as a failed write-follow-up read.
      failRefresh: () => {
        gated = false
        const parked = [...pending.values()]
        pending.clear()
        for (const resolve of parked) resolve(jsonResponse({ error: 'detail unavailable' }, 503))
      },
      // Install refreshed data, then let the parked detail reads finish.
      releaseRefresh: (next: Item[]) => {
        itemsNow = next
        gated = false
        const parked = [...pending.entries()]
        pending.clear()
        for (const [base, resolve] of parked) {
          const query = new URLSearchParams(base.split('?')[1] ?? '')
          const conv = base.startsWith('/api/conversations/') ? convOf(base.split('/')[3]) : undefined
          resolve(jsonResponse(
            base === '/api/issues/discussion'
              ? { item: itemFor(query.get('project'), query.get('issue')), messages: [] }
              : { ...conv, item: itemFor(conv?.project ?? null, conv?.issue_id ?? '') },
          ))
        }
      },
    }
  }

  // #1145: the body tab belongs to the exact (project, issue) standalone
  // ticket work page; enter it through the direct issue entry.
  const openBodyTab = async (user: ReturnType<typeof userEvent.setup>, project = 'demo', issue = '42', nonce = 1) => {
    render(<Workspace focusIssue={{ project, issue, nonce }} />)
    await user.click(await screen.findByRole('tab', { name: '工单正文' }))
    // A decision-triggered refresh may reset the tab strip; keep the body
    // panel selected before asserting its content.
    return async () => {
      const tab = screen.getByRole('tab', { name: '工单正文' })
      if (tab.getAttribute('aria-selected') !== 'true') await user.click(tab)
      return within(screen.getByRole('tabpanel', { name: '工单正文' }))
    }
  }

  it('adopts the proposal from the body tab with the proposal id, then refreshes body, proposal and todo data', async () => {
    const decided = makeItem({ issue: { id: '42', title: '登录页记住我', body: '已采纳后的正文内容' }, status: 'running' })
    const s = bodyScenario({ convs: [makeConv({ id: 'c1', issue_id: '42' })], items: [itemWithProposal()] })
    const user = userEvent.setup()
    const bodyPanel = await openBodyTab(user)

    expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('现行正文内容')
    expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('提案正文内容')

    s.holdRefresh()
    await user.click(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    const payload = s.posts()[0]
    expect(payload).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    expect(payload).not.toHaveProperty('action')
    expect(typeof payload.request_id).toBe('string')
    // Bound to the exact proposal shown; buttons stay disabled until the
    // refresh returns the new state, so no repeat submission can start.
    expect(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '采纳修改' })).toBeDisabled()

    s.releaseRefresh([decided])
    const panel = await bodyPanel()
    await vi.waitFor(() => expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('已采纳后的正文内容'))
    expect(screen.getByRole('tabpanel', { name: '工单正文' })).not.toHaveTextContent('提案正文内容')
    expect(panel.queryByRole('button', { name: '采纳修改' })).toBeNull()
    expect(panel.queryByRole('button', { name: '拒绝修改' })).toBeNull()
    // The desk todo list was refreshed after the decision.
    expect(s.itemReads()).toBeGreaterThanOrEqual(2)
  })

  it('rejects the proposal from the body tab and keeps the current body after refresh', async () => {
    const kept = makeItem({ status: 'running', issue: { id: '42', title: '登录页记住我', body: '现行正文内容' } })
    const s = bodyScenario({ convs: [makeConv({ id: 'c1', issue_id: '42' })], items: [itemWithProposal()] })
    const user = userEvent.setup()
    const bodyPanel = await openBodyTab(user)

    s.holdRefresh()
    await user.click(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '拒绝修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    expect(s.posts()[0]).toMatchObject({ project: 'demo', issue: '42', accept: false, digest: 'p9' })

    s.releaseRefresh([kept])
    await bodyPanel()
    await vi.waitFor(() => expect(screen.getByRole('tabpanel', { name: '工单正文' })).not.toHaveTextContent('提案正文内容'))
    await vi.waitFor(() => expect(s.itemReads()).toBeGreaterThanOrEqual(2))
    const panel = within(screen.getByRole('tabpanel', { name: '工单正文' }))
    expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('现行正文内容')
    expect(panel.queryByRole('button', { name: '采纳修改' })).toBeNull()
    expect(panel.queryByRole('button', { name: '拒绝修改' })).toBeNull()
  })

  it('never auto-resends a stale proposal decision after 409 and binds the retry to the replaced proposal', async () => {
    const replaced = itemWithProposal({ proposal: proposalOf('p10', '替换后的提案正文') })
    const s = bodyScenario({
      convs: [makeConv({ id: 'c1', issue_id: '42' })],
      items: [itemWithProposal()],
      postScript: [{ status: 409, error: '提案已更新、已处理或已失效' }],
    })
    const user = userEvent.setup()
    const bodyPanel = await openBodyTab(user)

    s.holdRefresh()
    await user.click(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    expect(s.posts()[0]).toMatchObject({ digest: 'p9' })

    // The stale decision surfaces for review instead of a silent retry.
    // (#1145: the auto-opened ticket detail may hold its own alerts, so
    // match across the page's alerts.)
    const alerts = await screen.findAllByRole('alert')
    expect(alerts.map((a) => a.textContent).join(' ')).toMatch(/提案已更新|已失效|重新读取|核对/)
    s.releaseRefresh([replaced])
    await bodyPanel()
    await vi.waitFor(() => expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('替换后的提案正文'))
    await new Promise((r) => setTimeout(r, 20))
    expect(s.posts()).toHaveLength(1)

    // The user decides again, this time bound to the replaced proposal id.
    await user.click(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(2))
    expect(s.posts()[1]).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p10' })
  })

  it('sends the decision of a same-number issue with its own project, not its twin in another project', async () => {
    localStorage.setItem('cv-workbench-project', 'beta')
    const s = bodyScenario({
      projects: ['demo', 'beta'],
      convs: [
        makeConv({ id: 'd1', project: 'demo', issue_id: '42' }),
        makeConv({ id: 'b1', project: 'beta', issue_id: '42' }),
      ],
      items: [itemWithProposal(), itemWithProposal({ project: 'beta', issue: { id: '42', title: 'beta同号工单', body: 'beta现行正文' }, proposal: proposalOf('pB', 'beta提案正文') })],
    })
    const user = userEvent.setup()
    const bodyPanel = await openBodyTab(user, 'beta', '42')
    void bodyPanel

    await user.click(within(screen.getByRole('tabpanel', { name: '工单正文' })).getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    expect(s.posts()[0]).toMatchObject({ project: 'beta', issue: '42', accept: true, digest: 'pB' })
  })

  it('shows the current body without decision entries when no proposal is pending', async () => {
    const s = bodyScenario({ convs: [makeConv({ id: 'c1', issue_id: '42' })], items: [makeItem({ status: 'running', issue: { id: '42', title: '登录页记住我', body: '现行正文内容' } })] })
    const user = userEvent.setup()
    await openBodyTab(user)
    const panel = within(screen.getByRole('tabpanel', { name: '工单正文' }))
    expect(screen.getByRole('tabpanel', { name: '工单正文' })).toHaveTextContent('现行正文内容')
    expect(panel.queryByRole('button', { name: '采纳修改' })).toBeNull()
    expect(panel.queryByRole('button', { name: '拒绝修改' })).toBeNull()
    expect(s.posts()).toHaveLength(0)
  })

  it('keeps a 409 proposal locked while the follow-up detail read hangs, fails, or reloads the same p9', async () => {
    const s = bodyScenario({
      convs: [makeConv({ id: 'c1', issue_id: '42' })],
      items: [itemWithProposal()],
      postScript: [{ status: 409, error: '提案已更新、已处理或已失效' }],
    })
    const user = userEvent.setup()
    await openBodyTab(user)
    const card = () => within(screen.getByRole('tabpanel', { name: '工单正文' }))
    const status = () => card().getByTestId('body-decision-status')
    const decisionsLocked = () => {
      const accept = card().getByRole('button', { name: '采纳修改' })
      const reject = card().getByRole('button', { name: '拒绝修改' })
      expect(accept).toBeDisabled()
      expect(reject).toBeDisabled()
      fireEvent.click(accept)
      fireEvent.click(reject)
      expect(screen.queryByRole('button', { name: '已核对，允许重新决定' })).toBeNull()
      expect(s.posts()).toHaveLength(1)
    }

    const readsBefore = s.detailReads()
    s.holdRefresh()
    await user.click(card().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    expect(s.posts()[0]).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    await vi.waitFor(() => expect(s.detailReads()).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(status()).toHaveTextContent('未提交到新提案'))
    // A 409 never offers an unlock action; the old token stays locked while
    // the follow-up detail read hangs.
    decisionsLocked()

    s.failRefresh()
    await vi.waitFor(() =>
      expect(screen.getAllByRole('alert').some((el) => /服务暂时不可用/.test(el.textContent ?? ''))).toBe(true),
    )
    // A failed detail read does not clear the protection either.
    decisionsLocked()

    // Re-reading the same p9 keeps the old version locked; the read itself
    // is the recovery path and never authorizes a decision on p9.
    expect(status()).toHaveTextContent('提案已更新')
    const discussionBefore = s.discussionReads()
    await user.click(within(status()).getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.discussionReads()).toBeGreaterThan(discussionBefore))
    await vi.waitFor(() => expect(screen.queryByText(/服务暂时不可用/)).not.toBeInTheDocument())
    expect(card().getByTestId('decision-proposal')).toHaveTextContent('提案正文内容')
    decisionsLocked()
  })

  it('keeps the original request id and locks a disconnected decision across a hanging or failed reread, then unlocks only after a successful reread and explicit acknowledgement', async () => {
    const s = bodyScenario({
      convs: [makeConv({ id: 'c1', issue_id: '42' })],
      items: [itemWithProposal()],
      postScript: ['disconnect'],
    })
    const user = userEvent.setup()
    await openBodyTab(user)
    const card = () => within(screen.getByRole('tabpanel', { name: '工单正文' }))
    const status = () => card().getByTestId('body-decision-status')
    const acknowledge = () => within(status()).getByRole('button', { name: '已核对，允许重新决定' })
    const decisionsLocked = () => {
      expect(card().getByRole('button', { name: '采纳修改' })).toBeDisabled()
      expect(card().getByRole('button', { name: '拒绝修改' })).toBeDisabled()
      fireEvent.click(card().getByRole('button', { name: '采纳修改' }))
      fireEvent.click(card().getByRole('button', { name: '拒绝修改' }))
      expect(s.posts()).toHaveLength(1)
    }

    const readsBefore = s.detailReads()
    s.holdRefresh()
    await user.click(card().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(1))
    const first = s.posts()[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    expect(requestId).not.toBe('')
    await vi.waitFor(() => expect(s.detailReads()).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(status()).toHaveTextContent('结果未确认'))
    expect(status()).toHaveTextContent('原操作：采纳修改')
    expect(status()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(status()).toHaveTextContent('不会自动重复写入')

    // While the write-follow-up read hangs, acknowledgement and deciding stay
    // blocked and the unknown request identity remains visible.
    expect(acknowledge()).toBeDisabled()
    decisionsLocked()
    fireEvent.click(acknowledge())
    expect(acknowledge()).toBeDisabled()
    expect(status()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(s.posts()).toHaveLength(1)

    s.failRefresh()
    await vi.waitFor(() =>
      expect(screen.getAllByRole('alert').some((el) => /服务暂时不可用/.test(el.textContent ?? ''))).toBe(true),
    )
    // A failed detail read keeps the same protection and request identity.
    expect(acknowledge()).toBeDisabled()
    decisionsLocked()
    fireEvent.click(acknowledge())
    expect(acknowledge()).toBeDisabled()
    expect(status()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(s.posts()).toHaveLength(1)

    // Only a detail read started after the failed write and completed
    // successfully makes acknowledgement available — it still does not
    // release the decision buttons until the user explicitly confirms.
    expect(within(status()).getByRole('button', { name: '重新读取工单' })).toBeEnabled()
    const discussionBefore = s.discussionReads()
    await user.click(within(status()).getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.discussionReads()).toBeGreaterThan(discussionBefore))
    await vi.waitFor(() => expect(acknowledge()).toBeEnabled())
    expect(card().getByRole('button', { name: '采纳修改' })).toBeDisabled()
    expect(card().getByRole('button', { name: '拒绝修改' })).toBeDisabled()
    expect(status()).toHaveTextContent(`请求 ID ${requestId}`)
    decisionsLocked()

    await user.click(acknowledge())
    expect(card().getByRole('button', { name: '采纳修改' })).toBeEnabled()
    expect(card().getByRole('button', { name: '拒绝修改' })).toBeEnabled()
    await user.click(card().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.posts()).toHaveLength(2))
    const second = s.posts()[1]
    expect(second).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    expect(typeof second.request_id).toBe('string')
    expect(second.request_id).not.toBe(requestId)
  })
})

// #838 F2/F3 Workspace integration regressions: an unresolved body decision
// (unknown write outcome or refused stale token) belongs to the Workspace's
// project+issue state, not to the mounted ChatPane. Switching issues or
// projects in the workbench must neither drop the original request identity
// nor let the lock leak to another ticket or be reset on return.
describe('Workspace issue body decision recovery across workbench switches', () => {
  const proposalOf = (id: string, body: string) => ({
    title: `提案标题 ${id}`, body, reason: `原因 ${id}`, digest: `d-${id}`, id,
  })
  const ticket = (project: string, id: string, patch: Partial<Item> = {}) => makeItem({
    project,
    issue: { id, title: `${project} 工单 ${id}`, body: `${project} 工单 ${id} 现行正文` },
    status: 'needs_input',
    proposal: proposalOf(`p${id}`, `${project} 工单 ${id} 提案正文`),
    ...patch,
  })

  type Discussion = (project: string, issue: string) => { item?: Item; messages?: Message[] }

  function workbench(opts: {
    projects?: string[]
    convs: ConvView[]
    items: Item[]
    onBody?: (body: Record<string, unknown>) => Promise<Response> | Response
    discussion?: Discussion
  }) {
    const projects = opts.projects ?? ['demo']
    let itemsNow = opts.items
    let discussion: Discussion = opts.discussion ?? ((project, issue) => ({
      item: itemsNow.find((i) => i.project === project && i.issue.id === issue),
      messages: [],
    }))
    const posts: Record<string, unknown>[] = []
    const reads: string[] = []
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      const base = path.split('?')[0]
      const query = new URLSearchParams(path.split('?')[1] ?? '')
      if (base === '/api/projects') return jsonResponse({ projects, model_enabled: true })
      if (base === '/api/status') return jsonResponse({ projects: [] })
      if (base === '/api/conversations') return jsonResponse({ conversations: opts.convs })
      if (base === '/api/items') {
        const project = query.get('project')
        return jsonResponse({ items: itemsNow.filter((i) => i.project === project) })
      }
      if (base.startsWith('/api/conversations/')) {
        const id = decodeURIComponent(base.slice('/api/conversations/'.length))
        const conv = opts.convs.find((c) => c.id === id)
        if (!conv) return jsonResponse({ error: 'not found' }, 404)
        return jsonResponse(conv)
      }
      if (base === '/api/issues/discussion') {
        const project = query.get('project') ?? ''
        const issue = query.get('issue') ?? ''
        reads.push(`${project}#${issue}`)
        return jsonResponse(discussion(project, issue))
      }
      if (base === '/api/issues/body') {
        const body = JSON.parse(String(init?.body)) as Record<string, unknown>
        posts.push(body)
        return opts.onBody ? opts.onBody(body) : jsonResponse({ ok: true })
      }
      if (base === '/api/logs/collaboration') {
        return jsonResponse({ project: query.get('project'), issue: query.get('issue'), members: [], review: { rounds: [], ready: false } })
      }
      if (base === '/api/logs') return jsonResponse({ events: [], complete: true })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    return {
      fetchMock,
      posts,
      reads,
      items: () => itemsNow,
      postsOf: (project: string, issue: string) =>
        posts.filter((p) => p.project === project && p.issue === issue),
      readsOf: (project: string, issue: string) =>
        reads.filter((r) => r === `${project}#${issue}`).length,
      setItems: (next: Item[]) => { itemsNow = next },
      setDiscussion: (next: Discussion) => { discussion = next },
    }
  }

  const panelElement = () => screen.getByRole('tabpanel', { name: '工单正文' })
  const panel = () => within(panelElement())
  const statusBox = () => panel().getByTestId('body-decision-status')
  const status = () => within(statusBox())

  // #1145: open one exact (project, issue) standalone ticket work page.
  let bodyFocus: { project: string; issue: string; nonce: number } | null = null
  let bodyNonce = 0
  let rerenderImpl: ((ui: Parameters<ReturnType<typeof render>['rerender']>[0]) => void) | null = null
  const rerender = (ui: Parameters<ReturnType<typeof render>['rerender']>[0]) => rerenderImpl?.(ui)
  const openBody = async (user: ReturnType<typeof userEvent.setup>, _entry: RegExp, heading: string) => {
    const match = heading.match(/^#(\d+) (\S+) 工单/)
    const [, issue, project] = match ?? ['', '42', 'demo']
    bodyFocus = { project, issue, nonce: ++bodyNonce }
    rerender(<Workspace focusIssue={bodyFocus} onFocusConsumed={() => {}} />)
    await waitFor(() => expect(screen.getByRole('heading', { level: 1, name: heading })).toBeInTheDocument())
    const tab = screen.getByRole('tab', { name: '工单正文' })
    if (tab.getAttribute('aria-selected') !== 'true') await user.click(tab)
    await waitFor(() => expect(panelElement()).toBeInTheDocument())
    return panel()
  }

  const expectDecisionsLocked = (s: ReturnType<typeof workbench>, project: string, issue: string) => {
    const accept = panel().getByRole('button', { name: '采纳修改' })
    const reject = panel().getByRole('button', { name: '拒绝修改' })
    expect(accept).toBeDisabled()
    expect(reject).toBeDisabled()
    const before = s.postsOf(project, issue).length
    fireEvent.click(accept)
    fireEvent.click(reject)
    expect(s.postsOf(project, issue)).toHaveLength(before)
  }

  const fullDiscussion = (s: ReturnType<typeof workbench>): Discussion => (project, issue) => ({
    item: s.items().find((i) => i.project === project && i.issue.id === issue),
    messages: [],
  })

  it('keeps #42 p9 unconfirmed across a switch to #43 and only unlocks after a full reread and confirmation', async () => {
    const d42 = ticket('demo', '42', { proposal: proposalOf('p9', '提案正文内容') })
    const d43 = ticket('demo', '43', { proposal: proposalOf('p43', '43 提案正文') })
    let first42 = true
    const s = workbench({
      convs: [
        makeConv({ id: 'c42', issue_id: '42' }),
        makeConv({ id: 'c43', issue_id: '43' }),
      ],
      items: [d42, d43],
      onBody: (body) => {
        if (body.project === 'demo' && body.issue === '42' && first42) {
          first42 = false
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    // The read after the disconnected write only returns comments; the open
    // item (still p9) is supplied by the desk list.
    s.setDiscussion((project, issue) => project === 'demo' && issue === '42'
      ? { messages: [{ at: '', role: 'lead', text: '后续详情只返回评论' }] }
      : fullDiscussion(s)(project, issue))

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    expect(statusBox()).toHaveTextContent('结果未确认')
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    expectDecisionsLocked(s, 'demo', '42')

    // #43 has its own decision state and remains independently operable.
    await openBody(user, /#43 demo 工单 43/, '#43 demo 工单 43')
    expect(panel().queryByTestId('body-decision-status')).toBeNull()
    expect(screen.queryByText(new RegExp(requestId))).not.toBeInTheDocument()
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '43')).toHaveLength(1))
    expect(s.postsOf('demo', '43')[0]).toMatchObject({ project: 'demo', issue: '43', accept: true, digest: 'p43' })

    // Returning to #42 must restore the original request identity and lock.
    const readsBeforeReturn = s.readsOf('demo', '42')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeReturn))
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    expectDecisionsLocked(s, 'demo', '42')

    // A detail reread that actually returns the ticket unlocks acknowledgement
    // only; deciding again still waits for the explicit confirmation.
    s.setDiscussion(fullDiscussion(s))
    const readsBeforeRetry = s.readsOf('demo', '42')
    await user.click(status().getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeRetry))
    await vi.waitFor(() => expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled())
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expectDecisionsLocked(s, 'demo', '42')

    await user.click(status().getByRole('button', { name: '已核对，允许重新决定' }))
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(2))
    const second = s.postsOf('demo', '42')[1]
    expect(second).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    expect(typeof second.request_id).toBe('string')
    expect(second.request_id).not.toBe(requestId)
  })

  it('keeps an in-flight #42 write that fails after switching away under its original request without affecting #43', async () => {
    let failHeld!: () => void
    const heldFailure = new Promise<Response>((_, reject) => {
      failHeld = () => reject(new TypeError('Failed to fetch'))
    })
    const d42 = ticket('demo', '42', { proposal: proposalOf('p9', '提案正文内容') })
    const d43 = ticket('demo', '43', { proposal: proposalOf('p43', '43 提案正文') })
    let heldFirst = true
    const s = workbench({
      convs: [
        makeConv({ id: 'c42', issue_id: '42' }),
        makeConv({ id: 'c43', issue_id: '43' }),
      ],
      items: [d42, d43],
      onBody: (body) => {
        if (body.project === 'demo' && body.issue === '42' && heldFirst) {
          heldFirst = false
          return heldFailure
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    s.setDiscussion((project, issue) => project === 'demo' && issue === '42'
      ? { messages: [{ at: '', role: 'lead', text: '后续详情只返回评论' }] }
      : fullDiscussion(s)(project, issue))

    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    expect(panel().getByRole('button', { name: '采纳修改' })).toBeDisabled()

    // Switch away while the write is still in flight, then let it fail late.
    await openBody(user, /#43 demo 工单 43/, '#43 demo 工单 43')
    expect(panel().queryByTestId('body-decision-status')).toBeNull()
    expect(screen.queryByText(new RegExp(requestId))).not.toBeInTheDocument()
    await act(async () => {
      failHeld()
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    expect(panel().queryByTestId('body-decision-status')).toBeNull()
    expect(screen.queryByText(new RegExp(requestId))).not.toBeInTheDocument()
    expect(panel().getByRole('button', { name: '采纳修改' })).toBeEnabled()
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '43')).toHaveLength(1))
    expect(s.postsOf('demo', '43')[0]).toMatchObject({ project: 'demo', issue: '43', accept: true, digest: 'p43' })

    // Returning to #42 still shows the original request and keeps it locked.
    const readsBeforeReturn = s.readsOf('demo', '42')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeReturn))
    expect(statusBox()).toHaveTextContent('结果未确认')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeDisabled()
    expectDecisionsLocked(s, 'demo', '42')

    s.setDiscussion(fullDiscussion(s))
    const readsBeforeRetry = s.readsOf('demo', '42')
    await user.click(status().getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeRetry))
    await vi.waitFor(() => expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled())
    expectDecisionsLocked(s, 'demo', '42')
    await user.click(status().getByRole('button', { name: '已核对，允许重新决定' }))
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(2))
    const second = s.postsOf('demo', '42')[1]
    expect(second).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    expect(second.request_id).not.toBe(requestId)
  })

  it('keeps a 409 stale proposal refused across an issue switch round-trip and decides only on the replacement token', async () => {
    const p9 = ticket('demo', '42', { proposal: proposalOf('p9', '旧提案正文') })
    const p10 = ticket('demo', '42', { proposal: proposalOf('p10', '替换后的提案正文') })
    const d43 = ticket('demo', '43', { proposal: proposalOf('p43', '43 提案正文') })
    const s = workbench({
      convs: [
        makeConv({ id: 'c42', issue_id: '42' }),
        makeConv({ id: 'c43', issue_id: '43' }),
      ],
      items: [p9, d43],
      onBody: (body) => body.project === 'demo' && body.issue === '42' && body.digest === 'p9'
        ? jsonResponse({ error: 'proposal updated' }, 409)
        : jsonResponse({ ok: true }),
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    expect(s.postsOf('demo', '42')[0]).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(statusBox()).toHaveTextContent(/提案已更新|已失效|未提交到新提案/))
    expect(status().queryByRole('button', { name: '已核对，允许重新决定' })).toBeNull()
    expectDecisionsLocked(s, 'demo', '42')

    // Switching away and back must not reset the refused p9 token.
    await openBody(user, /#43 demo 工单 43/, '#43 demo 工单 43')
    expect(panel().getByRole('button', { name: '采纳修改' })).toBeEnabled()
    const readsBeforeReturn = s.readsOf('demo', '42')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeReturn))
    await vi.waitFor(() => expect(statusBox()).toHaveTextContent(/提案已更新|已失效|未提交到新提案/))
    expect(status().queryByRole('button', { name: '已核对，允许重新决定' })).toBeNull()
    expectDecisionsLocked(s, 'demo', '42')

    // Even a full reread that still returns p9 never unlocks that old token.
    const readsBeforeP9 = s.readsOf('demo', '42')
    await user.click(status().getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeP9))
    expect(status().queryByRole('button', { name: '已核对，允许重新决定' })).toBeNull()
    expectDecisionsLocked(s, 'demo', '42')

    // The replacement proposal is decidable on its own token, never by auto-resend.
    s.setItems([p10, d43])
    s.setDiscussion(fullDiscussion(s))
    const readsBeforeP10 = s.readsOf('demo', '42')
    await user.click(status().getByRole('button', { name: '重新读取工单' }))
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeP10))
    await vi.waitFor(() => expect(panelElement()).toHaveTextContent('替换后的提案正文'))
    await vi.waitFor(() => expect(panel().getByRole('button', { name: '采纳修改' })).toBeEnabled())
    expect(s.postsOf('demo', '42')).toHaveLength(1)
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(2))
    const second = s.postsOf('demo', '42')[1]
    expect(second).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p10' })
    expect(second.request_id).not.toBe(s.postsOf('demo', '42')[0].request_id)
  })

  it('isolates #42 decisions between projects and restores the unresolved demo decision after switching back', async () => {
    localStorage.setItem('cv-workbench-project', 'demo')
    const demo42 = ticket('demo', '42', { proposal: proposalOf('pD', 'demo 提案正文') })
    const beta42 = ticket('beta', '42', { proposal: proposalOf('pB', 'beta 提案正文') })
    let firstDemo = true
    const s = workbench({
      projects: ['demo', 'beta'],
      convs: [
        makeConv({ id: 'cd42', project: 'demo', issue_id: '42' }),
        makeConv({ id: 'cb42', project: 'beta', issue_id: '42' }),
      ],
      items: [demo42, beta42],
      onBody: (body) => {
        if (body.project === 'demo' && body.issue === '42' && firstDemo) {
          firstDemo = false
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    expect(await screen.findByLabelText('选择项目')).toHaveValue('demo')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    // Several successful detail reads in demo before the write advance
    // ProjectDesk's local read sequence. Returning to the project later must
    // still treat its first complete detail read as the post-write reread.
    const prewarmBefore = s.readsOf('demo', '42')
    for (let i = 0; i < 2; i++) {
      await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
      await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(prewarmBefore + i))
    }
    s.setDiscussion((project, issue) => project === 'demo' && issue === '42'
      ? { messages: [{ at: '', role: 'lead', text: 'demo 后续详情只返回评论' }] }
      : fullDiscussion(s)(project, issue))

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'pD' })
    const requestId = String(first.request_id)
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)

    // Same issue number in beta must not inherit demo's lock or request id.
    await user.selectOptions(await screen.findByLabelText('选择项目'), 'beta')
    await openBody(user, /#42 beta 工单 42/, '#42 beta 工单 42')
    expect(panel().queryByTestId('body-decision-status')).toBeNull()
    expect(screen.queryByText(new RegExp(requestId))).not.toBeInTheDocument()
    const betaAccept = panel().getByRole('button', { name: '采纳修改' })
    expect(betaAccept).toBeEnabled()
    await user.click(betaAccept)
    await vi.waitFor(() => expect(s.postsOf('beta', '42')).toHaveLength(1))
    expect(s.postsOf('beta', '42')[0]).toMatchObject({ project: 'beta', issue: '42', accept: true, digest: 'pB' })

    // Returning to demo restores its own unresolved request under project+issue.
    // The very first complete detail read after the project remount must be
    // enough for explicit confirmation; no extra polling or reread click.
    s.setDiscussion(fullDiscussion(s))
    const readsBeforeReturn = s.readsOf('demo', '42')
    await user.selectOptions(await screen.findByLabelText('选择项目'), 'demo')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeReturn))
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    await vi.waitFor(() => expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled())
    // #1145: the entry's own discussion read plus the auto-opened ticket
    // detail's single read; no polling beyond those two.
    expect(s.readsOf('demo', '42')).toBe(readsBeforeReturn + 2)
    expect(status().queryByRole('button', { name: '重新读取工单' })).toBeNull()
    expectDecisionsLocked(s, 'demo', '42')
    await user.click(status().getByRole('button', { name: '已核对，允许重新决定' }))
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(2))
    const second = s.postsOf('demo', '42')[1]
    expect(second).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'pD' })
    expect(second.request_id).not.toBe(requestId)
  })

  // #838 F4: when /api/items keeps returning the old p9 list snapshot while
  // this ticket's detail returns the replacement p10, the page must show the
  // detail the user is confirming against and only ever submit p10 afterwards.
  it('shows detail p10 before confirmation, keeps the original p9 request, then submits only p10', async () => {
    const old = ticket('demo', '42', { proposal: proposalOf('p9', '旧提案正文') })
    const fresh = ticket('demo', '42', {
      issue: { id: '42', title: '详情新标题', body: '详情新正文' },
      proposal: proposalOf('p10', '新提案正文'),
    })
    let afterWrite = false
    let calls = 0
    const s = workbench({
      convs: [makeConv({ id: 'c42', issue_id: '42' })],
      items: [old],
      discussion: (project, issue) => project === 'demo' && issue === '42'
        ? { item: afterWrite ? fresh : old, messages: [] }
        : { messages: [] },
      onBody: () => {
        calls += 1
        if (calls === 1) {
          afterWrite = true
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    expect(panelElement()).toHaveTextContent('旧提案正文')

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(statusBox()).toHaveTextContent('结果未确认'))
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)

    // The visible title, body and proposal match the fresh detail rather than
    // the stale /api/items snapshot.
    await vi.waitFor(() => expect(panelElement()).toHaveTextContent('详情新标题'))
    expect(panelElement()).toHaveTextContent('详情新正文')
    expect(panelElement()).toHaveTextContent('新提案正文')
    expect(panelElement()).toHaveTextContent('原因 p10')
    expect(panelElement()).not.toHaveTextContent('旧提案正文')
    expect(panelElement()).not.toHaveTextContent('demo 工单 42 现行正文')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled()
    expectDecisionsLocked(s, 'demo', '42')

    await user.click(status().getByRole('button', { name: '已核对，允许重新决定' }))
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(2))
    const posts = s.postsOf('demo', '42')
    expect(posts.map((p) => p.digest)).toEqual(['p9', 'p10'])
    expect(posts[1]).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p10' })
    expect(posts[1].request_id).not.toBe(requestId)
  })

  // #838 F4: a detail that already processed the write and has no proposal
  // must be shown with no decision entry, never the stale list p9.
  it('shows a processed body without a proposal from detail and never resends stale p9', async () => {
    const old = ticket('demo', '42', { proposal: proposalOf('p9', '旧提案正文') })
    const processed = ticket('demo', '42', {
      status: 'running',
      issue: { id: '42', title: '已处理新标题', body: '已处理新版正文' },
      proposal: undefined,
    })
    let afterWrite = false
    let calls = 0
    const s = workbench({
      convs: [makeConv({ id: 'c42', issue_id: '42' })],
      items: [old],
      discussion: (project, issue) => project === 'demo' && issue === '42'
        ? { item: afterWrite ? processed : old, messages: [] }
        : { messages: [] },
      onBody: () => {
        calls += 1
        if (calls === 1) {
          afterWrite = true
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(statusBox()).toHaveTextContent('结果未确认'))

    await vi.waitFor(() => expect(panelElement()).toHaveTextContent('已处理新标题'))
    expect(panelElement()).toHaveTextContent('已处理新版正文')
    expect(within(panelElement()).queryByTestId('decision-proposal')).toBeNull()
    expect(within(panelElement()).queryByRole('button', { name: '采纳修改' })).toBeNull()
    expect(within(panelElement()).queryByRole('button', { name: '拒绝修改' })).toBeNull()
    expect(panelElement()).not.toHaveTextContent('旧提案正文')
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)
    expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled()

    await user.click(status().getByRole('button', { name: '已核对，允许重新决定' }))
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)) })
    expect(s.postsOf('demo', '42')).toHaveLength(1)
    expect(within(panelElement()).queryByTestId('decision-proposal')).toBeNull()
    expect(within(panelElement()).queryByRole('button', { name: '采纳修改' })).toBeNull()
    expect(within(panelElement()).queryByRole('button', { name: '拒绝修改' })).toBeNull()
  })

  // #838 F3: after fresh detail p10 was read, leaving before confirmation
  // and returning to a comments-only detail must not let the stale /api/items
  // p9 be resent as a new request.
  it('does not resend stale list p9 when returning to a comments-only detail before confirmation', async () => {
    const old = ticket('demo', '42', { proposal: proposalOf('p9', '旧提案正文') })
    const fresh = ticket('demo', '42', {
      issue: { id: '42', title: '已读到的新标题', body: '已读到的新正文' },
      proposal: proposalOf('p10', '新提案正文'),
    })
    const d43 = ticket('demo', '43', { proposal: proposalOf('p43', '43 提案正文') })
    let phase: 'old' | 'fresh' | 'commentsOnly' = 'old'
    let calls = 0
    const s = workbench({
      convs: [
        makeConv({ id: 'c42', issue_id: '42' }),
        makeConv({ id: 'c43', issue_id: '43' }),
      ],
      items: [old, d43],
      discussion: (project, issue) => {
        if (project === 'demo' && issue === '42') {
          if (phase === 'commentsOnly') {
            return { messages: [{ at: '', role: 'lead', text: '返回后仅返回评论' }] }
          }
          return { item: phase === 'fresh' ? fresh : old, messages: [] }
        }
        if (project === 'demo' && issue === '43') return { item: d43, messages: [] }
        return { messages: [] }
      },
      onBody: () => {
        calls += 1
        if (calls === 1) {
          phase = 'fresh'
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    bodyNonce = 0
    ;rerenderImpl = render(<Workspace focusIssue={null} />).rerender
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')

    const readsBefore = s.readsOf('demo', '42')
    await user.click(panel().getByRole('button', { name: '采纳修改' }))
    await vi.waitFor(() => expect(s.postsOf('demo', '42')).toHaveLength(1))
    const first = s.postsOf('demo', '42')[0]
    expect(first).toMatchObject({ project: 'demo', issue: '42', accept: true, digest: 'p9' })
    const requestId = String(first.request_id)
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBefore))
    await vi.waitFor(() => expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`))
    // The post-write detail read returned fresh p10 and enables confirmation;
    // the user leaves before confirming.
    await vi.waitFor(() => expect(status().getByRole('button', { name: '已核对，允许重新决定' })).toBeEnabled())

    await openBody(user, /#43 demo 工单 43/, '#43 demo 工单 43')
    phase = 'commentsOnly'
    const readsBeforeReturn = s.readsOf('demo', '42')
    await openBody(user, /#42 demo 工单 42/, '#42 demo 工单 42')
    await vi.waitFor(() => expect(s.readsOf('demo', '42')).toBeGreaterThan(readsBeforeReturn))
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)) })

    expect(statusBox()).toHaveTextContent('结果未确认')
    expect(statusBox()).toHaveTextContent('原操作：采纳修改')
    expect(statusBox()).toHaveTextContent(`请求 ID ${requestId}`)

    // Take every enabled confirmation/decision path still offered; only p10
    // (or no decision entry) is allowed, never another POST of p9.
    const confirm = status().queryByRole('button', { name: '已核对，允许重新决定' })
    if (confirm && !(confirm as HTMLButtonElement).disabled) await user.click(confirm)
    const accept = panel().queryByRole('button', { name: '采纳修改' })
    if (accept && !(accept as HTMLButtonElement).disabled) await user.click(accept)
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 20)) })

    const posts = s.postsOf('demo', '42')
    expect(posts.filter((p) => p.digest === 'p9')).toHaveLength(1)
    for (const post of posts.slice(1)) expect(post.digest).toBe('p10')
    expect(posts.length).toBeLessThanOrEqual(2)
  })
})
