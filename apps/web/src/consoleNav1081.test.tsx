import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// Issue #1081: the five-entry top bar. The previous two halves collapse
// into 工作台 · Runner 与 Team · 留言板 | 团队与规范 · 系统与管理, each ops
// entry surfacing only its own subviews, 团队与规范 as a reserved shell.
// Deep links, cross-view locates, the entry return and failure paths keep
// their behaviour under the new skeleton.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

function stubConsoleFetch(items: ReturnType<typeof makeItem>[] = []) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/snippets')) return jsonResponse({ snippets: [] })
      if (url.startsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (url.startsWith('/api/status')) return jsonResponse({ projects: [{ name: 'demo', base: 'dev' }] })
      if (url.startsWith('/api/conversations')) return jsonResponse({ conversations: [makeConv()] })
      if (url.startsWith('/api/items/runtime')) return jsonResponse({ projects: [], teams: [], runners: [], channels: {}, audit_preservation: {} })
      if (url.startsWith('/api/items')) return jsonResponse({ items })
      if (url.startsWith('/api/logs')) return jsonResponse({ events: [], complete: true })
      throw new Error('unexpected fetch: ' + url)
    }),
  )
}

const topNav = () => within(screen.getByRole('tablist', { name: '主导航' }))

// The identity pane is owned by the identity worker; the navigation test
// only asserts the shell's sub-tab structure, so it is mocked out here.
vi.mock('./components/teamConfig/IdentitySettings', () => ({
  default: () => <div data-testid="identity-child" />,
}))

const ALL_ENTRIES = ['工作台', 'Runner 与 Team', '留言板', '团队与规范', '系统与管理']

describe('five-entry top bar (#1081)', () => {
  it('shows the five entries with the daily/config divider', () => {
    stubConsoleFetch()
    render(<App />)
    const tablist = screen.getByRole('tablist', { name: '主导航' })
    for (const entry of ALL_ENTRIES) {
      expect(within(tablist).getByRole('tab', { name: entry })).toBeInTheDocument()
    }
    expect(tablist.querySelector('.cv-nav-divider')).not.toBeNull()
    // 工作台 is the landing entry.
    expect(topNav().getByRole('tab', { name: '工作台' , selected: true })).toBeTruthy()
  })

  it('Runner 与 Team surfaces only the runtime views', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    for (const label of ['系统总览', 'Runner 与 Team', '项目运行状态']) {
      expect(within(sidebar).getByRole('tab', { name: label })).toBeInTheDocument()
    }
    for (const label of ['工单总览', '渠道健康', '审计留证', '原始日志', '存储与回收', '模型用量', 'Agent 留言板']) {
      expect(within(sidebar).queryByRole('tab', { name: label })).toBeNull()
    }
    // The entry's default view lands first and the breadcrumb names the entry.
    expect(screen.getByRole('tab', { name: '系统总览', selected: true })).toBeTruthy()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getByText('Runner 与 Team')).toBeInTheDocument()
  })

  it('the read-only Runner view offers a working shortcut to Runner 探针与路径配置 (#1084/#1088)', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    // The view states its read-only scope and exposes no editing controls;
    // the shortcut is pure navigation.
    expect(screen.getByText('纯只读实时状态：每台 Runner 正在跑哪张单、成员实时活动与探针健康。')).toBeInTheDocument()
    // Truthful label: pure navigation to the system management entry, now
    // landing directly on the write-capable Runner management subview.
    expect(screen.getByTestId('runner-config-shortcut')).toHaveTextContent('前往系统与管理 →')
    await user.click(screen.getByTestId('runner-config-shortcut'))
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    // Returning keeps the runners entry's own last view (系统总览).
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    expect(screen.getByRole('tab', { name: '系统总览', selected: true })).toBeTruthy()
  })

  it('系统与管理 surfaces the management views and lands on 工单总览', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    for (const label of ['工单总览', 'Runner 探针与路径配置', '项目管理与规则', '渠道健康', '审计留证', '原始日志', '存储与回收', '模型用量']) {
      expect(within(sidebar).getByRole('tab', { name: label })).toBeInTheDocument()
    }
    for (const label of ['系统总览', 'Runner 与 Team', '项目运行状态', 'Agent 留言板']) {
      expect(within(sidebar).queryByRole('tab', { name: label })).toBeNull()
    }
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
  })

  it('留言板 is an independent entry hosting the posts view only', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument()
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(sidebar).getByRole('tab', { name: 'Agent 留言板', selected: true })).toBeTruthy()
    expect(within(sidebar).queryByRole('tab', { name: '工单总览' })).toBeNull()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getByText('留言板')).toBeInTheDocument()
  })

  it('团队与规范 hosts the two sub-tabs with the snippet library reachable', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '团队与规范' }))
    expect(screen.getByRole('main', { name: '团队与规范' })).toBeInTheDocument()
    // C2a shipped: the reserved shell became the two 团队与规范 sub-tabs.
    const sidebar = screen.getByRole('tablist', { name: '团队与规范子视图' })
    expect(within(sidebar).getByRole('tab', { name: '成员身份与提示词', selected: true })).toBeTruthy()
    expect(within(sidebar).getByRole('tab', { name: '全局规范片段库', selected: false })).toBeTruthy()
    expect(screen.getByTestId('identity-child')).toBeInTheDocument()
    await user.click(within(sidebar).getByRole('tab', { name: '全局规范片段库' }))
    expect(within(sidebar).getByRole('tab', { name: '全局规范片段库', selected: true })).toBeTruthy()
    expect(screen.getByRole('button', { name: '新增规范片段' })).toBeInTheDocument()
  })

  it('switching to an entry whose group does not own the persisted subview lands on that entry default', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    await user.click(screen.getByRole('tab', { name: '项目运行状态' }))
    expect(screen.getByRole('tab', { name: '项目运行状态', selected: true })).toBeTruthy()
    // The system entry does not own 项目运行状态: it falls back to 工单总览.
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    // Returning keeps the runners entry's own last view.
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(sidebar).getByRole('tab', { name: '项目运行状态', selected: true })).toBeTruthy()
  })

  it('keeps the project+issue deep link on the workbench under the new skeleton', async () => {
    stubConsoleFetch([makeItem({ issue: { id: '42', title: '深链工单', body: '' } })])
    window.history.replaceState({}, '', '/?project=demo&issue=42')
    render(<App />)
    // The workspace boots straight onto the linked project.
    expect(await screen.findByLabelText('选择项目')).toHaveValue('demo')
    expect(window.location.search).toContain('project=demo')
    expect(window.location.search).toContain('issue=42')
    expect(topNav().getByRole('tab', { name: '工作台' , selected: true })).toBeTruthy()
  })

  it('keeps browser history and popstate working while visiting another top entry', async () => {
    const first = makeConv({ id: 'c42', issue_id: '42' })
    const second = makeConv({ id: 'c43', issue_id: '43' })
    const items = [
      makeItem({ issue: { id: '42', title: '工单 42', body: '' } }),
      makeItem({ issue: { id: '43', title: '工单 43', body: '' } }),
    ]
    vi.stubGlobal(
      'fetch',
      vi.fn(async (raw: string) => {
        const url = String(raw)
        if (url === '/api/projects') return jsonResponse(projectsResponse())
        if (url === '/api/status') return jsonResponse({ projects: [{ name: 'demo', base: 'dev' }] })
        if (url === '/api/conversations') return jsonResponse({ conversations: [first, second] })
        if (url === '/api/conversations/c42' || url === '/api/conversations/c43') {
          return jsonResponse(url.endsWith('c42') ? first : second)
        }
        if (url.startsWith('/api/items')) return jsonResponse({ items })
        if (url.startsWith('/api/posts')) return jsonResponse({ posts: [] })
        if (url.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
        throw new Error('unexpected fetch: ' + url)
      }),
    )
    window.history.replaceState(null, '', '/')
    const user = userEvent.setup()
    render(<App />)
    const side = within(await screen.findByRole('complementary', { name: '会话列表' }))
    await user.click(await side.findByRole('button', { name: /#42/ }))
    await waitFor(() => expect(window.location.search).toBe('?project=demo&issue=42'))

    // Visiting another top entry leaves the workbench address/history intact.
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(window.location.search).toBe('?project=demo&issue=42')
    expect(topNav().getByRole('tab', { name: '留言板', selected: true })).toBeTruthy()

    // Browser back returns to the workbench address and view.
    window.history.back()
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    await waitFor(() => expect(topNav().getByRole('tab', { name: '工作台', selected: true })).toBeTruthy())

    // A popstate onto another issue deep link returns from the ops entry to
    // the workbench and focuses the exact target.
    window.history.pushState({}, '', '/?project=demo&issue=43')
    fireEvent(window, new PopStateEvent('popstate'))
    await waitFor(() => expect(window.location.search).toBe('?project=demo&issue=43'))
    await waitFor(() => expect(topNav().getByRole('tab', { name: '工作台', selected: true })).toBeTruthy())
    const currentSide = within(screen.getByRole('complementary', { name: '会话列表' }))
    await waitFor(() =>
      expect(currentSide.getByRole('button', { name: /#43/ })).toHaveAttribute('aria-current', 'true'))
  })

  it('the system entry keeps its breadcrumb and the logs subview selectable', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    // The cross-view locate path (logs/usage/collab) is covered end to end
    // by App.opsEntry.test; here the entry-level contract: the system
    // entry hosts 原始日志 and carries the new breadcrumb name.
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '原始日志' }))
    expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getAllByText('系统与管理').length).toBeGreaterThan(0)
  })

  it('discards a late read from the previous entry after switching entries', async () => {
    let releaseItems!: (response: Response) => void
    const lateItems = new Promise<Response>((resolve) => {
      releaseItems = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (raw: string) => {
        const url = String(raw)
        if (url === '/api/projects') return jsonResponse(projectsResponse())
        if (url === '/api/status') return jsonResponse({ projects: [] })
        if (url === '/api/conversations') return jsonResponse({ conversations: [] })
        if (url === '/api/items') return lateItems
        if (url.startsWith('/api/items?')) return jsonResponse({ items: [] })
        throw new Error('unexpected fetch: ' + url)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    // The late response belongs to the unmounted system entry: it must not
    // overwrite the runners entry or pull the user back into that context.
    releaseItems(jsonResponse({ items: [makeItem({ issue: { id: '42', title: '迟到工单', body: '' } })] }))
    await waitFor(() =>
      expect(within(screen.getByRole('main', { name: '运维与观察' })).getByText('Runner 与 Team')).toBeInTheDocument())
    expect(screen.getByRole('tab', { name: '系统总览', selected: true })).toBeTruthy()
    expect(screen.queryByText('迟到工单')).toBeNull()
    expect(topNav().getByRole('tab', { name: 'Runner 与 Team', selected: true })).toBeTruthy()
  })

  it('keeps a clear error and working subviews when the shared project read fails', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = String(path)
        if (url.startsWith('/api/projects')) return jsonResponse({}, 503)
        if (url.startsWith('/api/posts')) return jsonResponse({ posts: [] })
        throw new Error('unexpected fetch: ' + url)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    // The posts view still renders and navigation is not blocked.
    expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument()
    await user.click(topNav().getByRole('tab', { name: '工作台' }))
    expect(topNav().getByRole('tab', { name: '工作台' , selected: true })).toBeTruthy()
  })

  it('keeps the workspace wrapper display contract across entries', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    const workspace = () => screen.getByTestId('workspace')
    const wrapper = () => workspace().parentElement as HTMLElement
    const workspaceNode = await screen.findByTestId('workspace')
    // Default landing entry: the wrapper is visible and display: contents so
    // the workspace .cv-side/.cv-main place themselves in the .cv-app grid.
    expect(wrapper()).not.toHaveAttribute('hidden')
    expect(wrapper().className).toBe('contents')
    // Switching away hides the wrapper with no display class that would
    // override [hidden] (Tailwind .contents); Workspace stays mounted so its
    // state survives, and the ops main is the only visible main landmark.
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(wrapper()).toHaveAttribute('hidden')
    expect(wrapper().className).toBe('')
    expect(workspace()).toBe(workspaceNode)
    expect(screen.getAllByRole('main')).toHaveLength(1)
    // Returning restores the visible display: contents wrapper.
    await user.click(topNav().getByRole('tab', { name: '工作台' }))
    expect(wrapper()).not.toHaveAttribute('hidden')
    expect(wrapper().className).toBe('contents')
    expect(workspace()).toBe(workspaceNode)
  })
})
