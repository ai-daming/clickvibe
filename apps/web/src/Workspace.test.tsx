import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import ConversationList from './components/ConversationList'
import Workspace from './components/Workspace'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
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
      if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
      if (path.includes('/api/conversations/a')) return slow
      if (path.includes('/api/conversations/b')) return jsonResponse(convB)
      throw new Error('unexpected: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    // Both conversations visible
    await screen.findByRole('button', { name: /会话A内容/ })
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
        if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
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
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    await screen.findByLabelText('开发对话输入框')
    await user.click(screen.getByRole('button', { name: '更多操作' }))
    await user.click(screen.getByRole('menuitem', { name: '取消工单' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('内部错误')
    expect(screen.getByLabelText('开发对话输入框')).toBeInTheDocument()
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
        if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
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
    if (path === '/api/items?project=demo') return jsonResponse({ items: [] })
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
    if (path === '/api/items?project=demo') return jsonResponse({ items: [item] })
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
  expect(screen.queryByLabelText('开发对话输入框')).not.toBeInTheDocument()
  expect(screen.getByText('正在打开会话…')).toBeVisible()

  await act(async () => finishFirstRead(jsonResponse({}, 503)))
  expect(await screen.findByRole('alert')).toHaveTextContent('读取 demo 的会话失败：服务暂时不可用')
  expect(screen.queryByLabelText('需求讨论输入框')).not.toBeInTheDocument()
  expect(screen.queryByLabelText('开发对话输入框')).not.toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: '重试读取' }))

  const input = await screen.findByLabelText('开发对话输入框')
  expect(screen.queryByLabelText('需求讨论输入框')).not.toBeInTheDocument()
  fireEvent.change(input, { target: { value: '后续草稿' } })
  const file = new File(['png'], 'follow-up.png', { type: 'image/png' })
  fireEvent.paste(input, { clipboardData: { files: [file], items: [] } })
  const recent = within(screen.getByRole('complementary', { name: '会话列表' }))
  fireEvent.click(recent.getByRole('button', { name: /#42 登录页记住我/ }))
  expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用')
  expect(screen.getByLabelText('开发对话输入框')).toBe(input)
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
    if (path === '/api/items?project=demo') return readItems()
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

  expect(await screen.findByLabelText('开发对话输入框')).toBeVisible()
  expect(side().getByRole('button', { name: /#88/ })).toHaveAttribute('aria-current', 'true')
  expect(read).toHaveBeenCalledTimes(3)
  await user.click(side().getByRole('button', { name: '全部会话' }))
  await user.type(screen.getByRole('searchbox', { name: '搜索会话' }), '#88')
  expect(main().getByRole('button', { name: /#88/ })).toBeVisible()

  await act(async () => finishOldList(jsonResponse({ conversations: [current] })))
  expect(main().getByRole('button', { name: /#88/ })).toBeVisible()
  await user.click(main().getByRole('button', { name: /#88/ }))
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
    if (path === '/api/items?project=demo') return jsonResponse({ items: [] })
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
      .mockImplementationOnce((original: ConvView) => jsonResponse({ ...original, messages: [...original.messages, {
        at: '', role: 'user', text: message, attachments: [{ id: 'saved', name: file.name, size: file.size, ref }],
      }] }))
      .mockImplementation(() => failure === '503' ? jsonResponse({}, 503) : new Promise<Response>(() => {}))
    const post = vi.fn(() => jsonResponse({}, 499))
    const { user, input, chat, send } = await open(id, read, post)
    fill(input, message, file)
    await send()
    expect(await chat().findByRole('alert')).toHaveTextContent('结果未确认')
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    const edit = await chat().findByRole('button', { name: '已核对，继续编辑' })
    expect(chat().getByText(message, { selector: 'p' })).toBeVisible()
    expect(chat().getByRole('link', { name: '下载 spec.txt' })).toHaveAttribute('href', ref + '?download=1')
    await user.click(edit)
    expect(input).toBeEnabled()
    expect(input).toHaveValue(message)
    expect(chat().getByRole('button', { name: '移除 spec.txt' })).toBeEnabled()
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
    await chat().findByRole('alert')
    await select()
    expect(read).toHaveBeenCalledTimes(2)
    await user.click(chat().getByRole('button', { name: '核对原操作' }))
    const edit = await chat().findByRole('button', { name: '已核对，继续编辑' })
    await act(async () => finishRefresh(jsonResponse(read.mock.calls[0][0])))
    expect(chat().getByText('核对读取的已保存文字', { selector: 'p' })).toBeVisible()
    await user.click(edit)
    expect(input).toBeEnabled()
    expect(read).toHaveBeenCalledTimes(3)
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
    const post = vi.fn(() => jsonResponse({}, 499))
    const { user, select, input, chat, send } = await open(`recheck-after-${scope}`, read, post)
    fill(input, '返回后重新核对的文字', new File(['original'], 'kept.txt'))
    await send()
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
        if (unknown) return jsonResponse({}, 499)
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
    const issueInput = await screen.findByRole('textbox', { name: '开发对话输入框' })
    expect(issueInput).toHaveValue('')
    const issueFile = new File(['issue'], 'issue.txt')
    fill(issueInput, '开发对话独立草稿', issueFile)
    if (state === 'late receipt') await act(async () => receipt(jsonResponse({ conversation_id: id })))
    if (state === 'late failure') await act(async () => receipt(jsonResponse({}, 499)))
    expect(issueInput).toHaveValue('开发对话独立草稿')
    expect(chat().getByRole('button', { name: '移除 issue.txt' })).toBeEnabled()
    expect(chat().queryByRole('button', { name: '移除 private.txt' })).not.toBeInTheDocument()
    expect(chat().queryByRole('alert')).not.toBeInTheDocument()
    expect(post).toHaveBeenCalledTimes(1)
    await send()
    expect(post).toHaveBeenCalledTimes(2)
    const [privateBody, issueBody] = post.mock.calls.map(([body]) => body as FormData)
    expect(privateBody.getAll('files')).toEqual([privateFile])
    expect(issueBody.getAll('files')).toEqual([issueFile])
    expect(JSON.parse(String(privateBody.get('payload')))).toMatchObject({ conversation_id: id, text: '私有讨论材料正文' })
    expect(JSON.parse(String(issueBody.get('payload')))).toMatchObject({ issue: '42', text: '开发对话独立草稿' })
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
      if (path === '/api/items?project=demo') return jsonResponse({ items: [item] })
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
    const fetch = setup()
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    function Desk() {
      const [focus, setFocus] = useState<typeof focusIssue | null>(focusIssue)
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<Desk />)
    await screen.findByLabelText('开发对话输入框')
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
    expect(fetch.mock.calls.filter(([path]) => path === discussion)).toHaveLength(2)
  })

  it('keeps the conversation mounted and returns focus after closing narrow details', async () => {
    setup()
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    render(<Workspace focusIssue={focusIssue} />)
    const input = await screen.findByLabelText('开发对话输入框')
    fireEvent.change(input, { target: { value: '待续写的内容' } })
    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')
    const dialog = screen.getByRole('dialog', { name: '进展与详情' })
    expect(within(dialog).getByRole('button', { name: '关闭详情' })).toHaveFocus()
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(toggle).toHaveFocus()
    expect(screen.getByLabelText('开发对话输入框')).toBe(input)
    expect(input).toHaveValue('待续写的内容')
  })

  it.each([200, 503])('isolates a late discussion response (%s) from a same-number issue in another project', async (status) => {
    let finish!: (response: Response) => void
    const read = vi.fn(() => new Promise<Response>((resolve) => { finish = resolve }))
    setup(read)
    const { rerender } = render(<Workspace focusIssue={focusIssue} />)
    await waitFor(() => expect(read).toHaveBeenCalled())
    rerender(<Workspace focusIssue={{ project: 'beta', issue: '42', nonce: 2 }} />)
    expect(await screen.findByText('Beta 独立历史')).toBeInTheDocument()
    await act(async () => finish(jsonResponse({
      item, messages: [{ at: '', role: 'lead', text: 'Demo 迟到历史' }],
    }, status)))
    expect(screen.queryByText('Demo 迟到历史')).not.toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getByText('Beta 独立历史')).toBeInTheDocument()
  })
})
