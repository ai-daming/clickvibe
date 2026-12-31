import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import OpsArea from './components/ops/OpsArea'
import Workspace from './components/Workspace'
import type { FocusIssue } from './components/ops/contracts'
import { jsonResponse, makeConv, makeItem, projectsResponse, routeByPath } from './test/helpers'

// Wave-1 navigation tests for the operations shell (issue #628 split):
// the sub-tab shell, its shared project-list fetch failure path, and the
// workspace entry point that opens a conversation or development dialog
// by project+issue — including when no related session exists.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('OpsArea sub-navigation', () => {
  it('keeps the existing system entries and switches between them', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/projects')) return jsonResponse(projectsResponse())
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsArea onOpenIssue={() => {}} />)

    const tablist = screen.getByRole('tablist', { name: '运维子视图' })
    expect(tablist).toBeInTheDocument()
    for (const label of ['工单总览', '系统总览', 'Agent 留言板', '原始日志', '存储与回收', '模型用量']) {
      expect(screen.getByRole('tab', { name: label })).toBeInTheDocument()
    }
    // 工单总览 is the default subview.
    expect(screen.getByLabelText('工单总览')).toBeInTheDocument()

    await user.click(screen.getByRole('tab', { name: '存储与回收' }))
    expect(screen.getByLabelText('存储与回收')).toBeInTheDocument()
    expect(screen.queryByLabelText('工单总览')).not.toBeInTheDocument()

    await user.click(screen.getByRole('tab', { name: '原始日志' }))
    expect(screen.getByLabelText('原始日志')).toBeInTheDocument()
  })

  it('shows a redacted error when the project list fails, and subviews still switch', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/projects') return jsonResponse({}, 503)
        if (path === '/api/items') return jsonResponse({ items: [] })
        if (path === '/api/posts') return jsonResponse({ error: 'disk on fire' }, 500)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<OpsArea onOpenIssue={() => {}} />)

    // The shell's shared project-list read fails once and stays visible.
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')

    await user.click(screen.getByRole('tab', { name: 'Agent 留言板' }))
    const postsView = screen.getByLabelText('Agent 留言板')
    // OpsPosts mounts its own redacted /api/posts error (500) without
    // leaking the server body, while the shell alert persists alongside it.
    const postsAlert = await within(postsView).findByRole('alert')
    expect(postsAlert).toHaveTextContent('服务出现内部错误，请稍后重试')
    expect(postsAlert.textContent).not.toContain('disk on fire')

    const alerts = screen.getAllByRole('alert')
    expect(alerts).toHaveLength(2)
    const texts = alerts.map((a) => a.textContent)
    expect(texts).toContain('服务暂时不可用，请稍后重试')
    expect(texts).toContain('留言加载失败：服务出现内部错误，请稍后重试')

    // Leaving the posts tab drops its own alert but keeps the shell error,
    // and switching subviews is not blocked by either error.
    await user.click(screen.getByRole('tab', { name: '工单总览' }))
    expect(screen.getByLabelText('工单总览')).toBeInTheDocument()
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    expect(screen.getByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
  })
})

describe('Workspace focus entry point', () => {
  const focus = (issue: string, nonce = 1): FocusIssue => ({ project: 'demo', issue, nonce })

  function stubWorkspaceFetch() {
    const conv = makeConv({
      id: 'c42',
      issue_id: '42',
      messages: [{ at: '', role: 'user', text: '工单42的会话内容' }],
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(
        routeByPath({
          '/api/projects': projectsResponse(),
          '/api/conversations': { conversations: [conv] },
          '/api/items': { items: [] },
          '/api/conversations/c42': conv,
          // #1145: the entry lands on the exact (project, issue) standalone
          // page, which reads the discussion.
          '/api/issues/discussion': { ...conv, messages: conv.messages },
        }) as unknown as typeof fetch,
      ),
    )
    return vi.mocked(globalThis.fetch)
  }

  it('opens the conversation of the focused project+issue', async () => {
    const fetchMock = stubWorkspaceFetch()
    const onConsumed = vi.fn()
    render(<Workspace focusIssue={focus('42')} onFocusConsumed={onConsumed} />)

    // The standalone snapshot re-keys once its discussion read settles;
    // assert against the tree that is actually attached.
    await waitFor(() => expect(screen.getByText('工单42的会话内容')).toBeInTheDocument())
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining('/api/issues/discussion?project=demo&issue=42'),
      expect.anything(),
    )
    expect(onConsumed).toHaveBeenCalled()
  })

  it('opens the development dialog when no related session exists', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === '/api/projects') return jsonResponse(projectsResponse())
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path === '/api/items') return jsonResponse({ items: [] })
      if (path.startsWith('/api/issues/discussion?project=demo&issue=99')) {
        return jsonResponse({
          id: '',
          project: 'demo',
          issue_id: '99',
          messages: [
            { at: '2025-01-01T01:00:00Z', role: 'user', text: '补充开发说明' },
            { at: '2025-01-01T02:00:00Z', role: 'lead', text: 'Lead 提问：是否兼容旧接口？' },
          ],
          item: makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' }),
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const onConsumed = vi.fn()
    render(<Workspace focusIssue={focus('99')} onFocusConsumed={onConsumed} />)

    await waitFor(() => expect(screen.getByText('Lead 提问：是否兼容旧接口？')).toBeInTheDocument())
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    expect(screen.getByTestId('canvas-issue')).toBeInTheDocument()
    expect(screen.queryByLabelText('需求描述')).not.toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining('/api/issues/discussion?project=demo&issue=99'),
      expect.anything(),
    )
    expect(onConsumed).toHaveBeenCalled()
  })

  it('opens the standalone detail for a conversation-less issue and sends the explicit note by project+issue', async () => {
    const user = userEvent.setup()
    const messages = [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: 'Lead 提问' }]
    const posts: Array<Record<string, unknown>> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/projects') return jsonResponse(projectsResponse())
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items') return jsonResponse({ items: [makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' })] })
        if (path.startsWith('/api/issues/discussion?project=demo&issue=99')) {
          // Source-less snapshot: the direct entry is the standalone detail.
          return jsonResponse({
            project: 'demo',
            issue_id: '99',
            messages,
            item: makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' }),
          })
        }
        if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
        if (path.startsWith('/api/logs/collaboration')) {
          return jsonResponse({ project: 'demo', issue: '99', members: [], review: { rounds: [], ready: false } })
        }
        if (path === '/api/conversations/talk') {
          posts.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
          messages.push({ at: '2025-01-01T02:00:00Z', role: 'user', text: '请补充验收标准' })
          return jsonResponse({ conversation_id: 'dev-1', reply: '' })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<Workspace focusIssue={focus('99')} />)
    expect(await screen.findByTestId('ticket-detail')).toBeInTheDocument()
    await user.type(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), '请补充验收标准')
    await user.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))

    expect(await screen.findByTestId('ticket-detail-comments')).toHaveTextContent('请补充验收标准')
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({ project: 'demo', issue: '99', text: '请补充验收标准' })
    expect(posts[0]).not.toHaveProperty('conversation_id')
  })

  it('shows a redacted error when the focused issue discussion fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/projects') return jsonResponse(projectsResponse())
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items') return jsonResponse({ items: [] })
        if (path.startsWith('/api/issues/discussion')) return jsonResponse({}, 503)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const onConsumed = vi.fn()
    render(<Workspace focusIssue={focus('99')} onFocusConsumed={onConsumed} />)

    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(screen.queryByLabelText('需求描述')).not.toBeInTheDocument()
    expect(onConsumed).toHaveBeenCalled()
  })

  it('keeps the focus pending while the conversation list has not loaded', async () => {
    let release!: (v: Response) => void
    const slow = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/issues/discussion')) {
          // #1145: the entry lands on the exact (project, issue) standalone
          // page, which reads the discussion.
          return jsonResponse({
            project: 'demo',
            issue_id: '42',
            messages: [{ at: '', role: 'user', text: '工单42的会话内容' }],
          })
        }
        if (path.startsWith('/api/conversations')) return slow
        if (path.startsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const onConsumed = vi.fn()
    render(<Workspace focusIssue={focus('42')} onFocusConsumed={onConsumed} />)
    // The list is still in flight: neither the ticket page nor the
    // starter-page conclusion (onFocusConsumed) may happen yet.
    expect(screen.queryByText('工单42的会话内容')).not.toBeInTheDocument()
    expect(onConsumed).not.toHaveBeenCalled()
    release(
      jsonResponse({
        conversations: [makeConv({ id: 'c42', issue_id: '42', messages: [] })],
      }),
    )
    await waitFor(() => expect(screen.getByText('工单42的会话内容')).toBeInTheDocument())
    expect(onConsumed).toHaveBeenCalled()
  })
})

describe('App shell wiring', () => {
  function stubFetch() {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/projects') return jsonResponse({ ...projectsResponse(), projects: ['demo', 'other'] })
        if (path === '/api/status') {
          return jsonResponse({
            runners: [],
            teams: [],
            projects: [],
            channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
          })
        }
        if (path.startsWith('/api/conversations')) return jsonResponse({ conversations: [] })
        if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
        throw new Error('unexpected fetch: ' + path)
      }),
    )
  }

  it('restores the system runtime page and filter independently of the workspace project', async () => {
    stubFetch()
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('demo')
    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
    expect(await screen.findByRole('tab', { name: '工单总览' })).toHaveAttribute('aria-selected', 'true')
    await user.click(screen.getByRole('tab', { name: 'Runner 与 Team' }))
    await user.click(screen.getByRole('tab', { name: '项目运行状态' }))
    const projectFilter = screen.getByLabelText('系统项目筛选')
    const other = await within(projectFilter).findByRole('option', { name: 'other' })
    await user.selectOptions(projectFilter, other)
    await user.click(screen.getByRole('tab', { name: '工作台' }))
    expect(screen.getByLabelText('会话列表')).toBeInTheDocument()
    expect(screen.getByLabelText('选择项目')).toHaveValue('demo')
    expect(screen.queryByLabelText('运维与观察')).not.toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: 'Runner 与 Team' }))
    expect(screen.getByRole('tab', { name: '项目运行状态', selected: true })).toBeInTheDocument()
    const restoredFilter = screen.getByLabelText('系统项目筛选')
    await within(restoredFilter).findByRole('option', { name: 'other' })
    expect(restoredFilter).toHaveValue('other')
  })
})
