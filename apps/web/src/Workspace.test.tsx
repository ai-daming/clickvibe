import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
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
        projects={['demo']}
        projectFilter=""
        onFilterChange={() => {}}
        selectedId={null}
        onSelect={() => {}}
        onNew={() => {}}
        modelEnabled={true}
        open={true}
        onClose={() => {}}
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
    render(
      <ConversationList
        conversations={[makeConv({ id: 'a', project: 'demo' }), makeConv({ id: 'b', project: 'beta' })]}
        itemOf={() => undefined}
        projects={['demo', 'beta']}
        projectFilter="beta"
        onFilterChange={() => {}}
        selectedId={null}
        onSelect={() => {}}
        onNew={() => {}}
        modelEnabled={true}
        open={true}
        onClose={() => {}}
      />,
    )
    expect(screen.getByText('全部项目').closest('select')).toHaveValue('beta')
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
      if (path.endsWith('/api/items')) return jsonResponse({ items: [] })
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
        if (path.endsWith('/api/items')) return jsonResponse({ items: [item] })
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
        if (path.endsWith('/api/items')) return jsonResponse({ items: [] })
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
