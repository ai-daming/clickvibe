import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// Issue #1081: the five-entry top bar. The previous two halves collapse
// into 工作台 · Runner 与 Team · 留言板 | 团队与规范 · 系统与管理, each ops
// entry surfacing only its own subviews, 团队与规范 as a reserved shell.
// Issue #1135 moves the shell onto semantic path routing: every entry and
// subview switch is a URL route, / and /system are the only replace-based
// default landings, unknown addresses stay put with an in-page diagnostic.
// The workspace is stubbed; its own contract is wave A's scope.

vi.mock('./components/Workspace', async () => ({ default: (await import('./test/workspaceStub')).default }))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  window.history.replaceState({}, '', '/')
})

function stubConsoleFetch(items: ReturnType<typeof makeItem>[] = [], projects = projectsResponse().projects) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/snippets')) return jsonResponse({ snippets: [] })
      if (url.startsWith('/api/projects')) return jsonResponse({ projects, model_enabled: true })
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

  it('Runner 与 Team surfaces only the runtime views and lands on its URL route', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    // The entry switch is a URL route now.
    expect(window.location.pathname).toBe('/system/runtime')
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
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    // The view states its read-only scope and exposes no editing controls;
    // the shortcut is pure navigation.
    expect(screen.getByText('纯只读实时状态：每台 Runner 正在跑哪张单、成员实时活动与探针健康。')).toBeInTheDocument()
    // Truthful label: pure navigation to the system management entry, now
    // landing directly on the write-capable Runner management subview.
    expect(screen.getByTestId('runner-config-shortcut')).toHaveTextContent('前往系统与管理 →')
    await user.click(screen.getByTestId('runner-config-shortcut'))
    expect(window.location.pathname).toBe('/system/runner-config')
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    // Returning keeps the runners entry's own last view (系统总览).
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    expect(window.location.pathname).toBe('/system/runtime')
    expect(screen.getByRole('tab', { name: '系统总览', selected: true })).toBeTruthy()
  })

  it('系统与管理 surfaces the management views and lands on 工单总览', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    expect(window.location.pathname).toBe('/system/overview')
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
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(window.location.pathname).toBe('/system/posts')
    expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument()
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(sidebar).getByRole('tab', { name: 'Agent 留言板', selected: true })).toBeTruthy()
    expect(within(sidebar).queryByRole('tab', { name: '工单总览' })).toBeNull()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getByText('留言板')).toBeInTheDocument()
  })

  it('团队与规范 hosts the two sub-tabs without adding its own address', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    const before = window.location.pathname
    await user.click(topNav().getByRole('tab', { name: '团队与规范' }))
    // The reserved shell keeps the URL it was entered from.
    expect(window.location.pathname).toBe(before)
    expect(screen.getByRole('main', { name: '团队与规范' })).toBeInTheDocument()
    // C2a shipped: the reserved shell became the two 团队与规范 sub-tabs.
    const sidebar = screen.getByRole('tablist', { name: '团队与规范子视图' })
    expect(within(sidebar).getByRole('tab', { name: '成员身份与提示词', selected: true })).toBeTruthy()
    expect(within(sidebar).getByRole('tab', { name: '全局规范片段库', selected: false })).toBeTruthy()
    expect(screen.getByTestId('identity-child')).toBeInTheDocument()
    await user.click(within(sidebar).getByRole('tab', { name: '全局规范片段库' }))
    expect(within(sidebar).getByRole('tab', { name: '全局规范片段库', selected: true })).toBeTruthy()
    expect(screen.getByRole('button', { name: '新增规范片段' })).toBeInTheDocument()
    // Returning to the workbench restores the address from the URL.
    await user.click(topNav().getByRole('tab', { name: '工作台' }))
    expect(window.location.pathname).toBe(before)
  })

  it('switching to an entry whose group does not own the persisted subview lands on that entry default', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    await user.click(screen.getByRole('tab', { name: '项目运行状态' }))
    expect(window.location.pathname).toBe('/system/project-runtime')
    expect(screen.getByRole('tab', { name: '项目运行状态', selected: true })).toBeTruthy()
    // The system entry does not own 项目运行状态: it falls back to 工单总览.
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    expect(window.location.pathname).toBe('/system/overview')
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    // Returning keeps the runners entry's own last view.
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    expect(window.location.pathname).toBe('/system/project-runtime')
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(sidebar).getByRole('tab', { name: '项目运行状态', selected: true })).toBeTruthy()
  })

  it('keeps a project issue deep link direct, unchanged and on the workbench', async () => {
    stubConsoleFetch([makeItem({ issue: { id: '42', title: '深链工单', body: '' } })])
    window.history.replaceState({}, '', '/projects/demo/issues/42')
    render(<App />)
    // The shell boots on the loaded address; the workspace receives the
    // project issue route and the URL is never rewritten.
    await waitFor(() => expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"issue"'))
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"issueId":"42"')
    expect(window.location.pathname).toBe('/projects/demo/issues/42')
    expect(topNav().getByRole('tab', { name: '工作台' , selected: true })).toBeTruthy()
  })

  it('the old root query address is ignored and normalized to the project path', async () => {
    stubConsoleFetch()
    // The legacy /?project=demo&issue=42 link has no compatibility route:
    // it is a root landing and resolves to the project desk address.
    window.history.replaceState({}, '', '/?project=demo&issue=42')
    render(<App />)
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))
    expect(window.location.search).toBe('')
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"home"')
  })

  it('replaces the / landing without polluting the back stack', async () => {
    stubConsoleFetch()
    render(<App />)
    // Root landing: replaced in place with the resolved project address.
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))
  })

  it('normalizes a cold /system?project=demo mount to the overview address without popstate', async () => {
    stubConsoleFetch()
    // Real cold entry: the address is loaded before the app mounts and no
    // event is dispatched — the shell normalizes its own landing.
    window.history.replaceState({}, '', '/system?project=demo')
    render(<App />)
    await waitFor(() => expect(window.location.pathname + window.location.search).toBe('/system/overview?project=demo'))
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getAllByText('系统与管理').length).toBeGreaterThan(0)
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
  })

  it('leaves 团队与规范 when re-entering the entry whose address is already current, keeping history deduped', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(topNav().getByRole('tab', { name: '团队与规范' }))
    expect(screen.getByRole('main', { name: '团队与规范' })).toBeInTheDocument()
    expect(window.location.pathname).toBe('/system/overview')
    // Same address: the navigation is dropped, but the team panel leaves.
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    expect(window.location.pathname).toBe('/system/overview')
    expect(screen.queryByRole('main', { name: '团队与规范' })).toBeNull()
    expect(screen.getByRole('main', { name: '运维与观察' })).toBeInTheDocument()
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
    // The dropped navigation added no history entry: back returns to the desk.
    window.history.back()
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))
    expect(topNav().getByRole('tab', { name: '工作台', selected: true })).toBeTruthy()
  })

  it('leaves 团队与规范 when switching to another entry from the reserved shell', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await user.click(topNav().getByRole('tab', { name: '团队与规范' }))
    expect(screen.getByRole('main', { name: '团队与规范' })).toBeInTheDocument()
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(screen.queryByRole('main', { name: '团队与规范' })).toBeNull()
    expect(window.location.pathname).toBe('/system/posts')
    expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument()
  })

  it('carries a cold-opened system project filter across top-bar entry switches', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    window.history.replaceState({}, '', '/system/logs?project=demo')
    render(<App />)
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    // The filter came from the URL, not from a manual report; switching
    // entries must keep following the actual filter.
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    expect(window.location.pathname + window.location.search).toBe('/system/runtime?project=demo')
    expect(screen.getByRole('tab', { name: '系统总览', selected: true })).toBeTruthy()
  })

  it('replays popstate scope in both directions without one mount reporting a stale scope over the forward entry', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    window.history.replaceState({}, '', '/system/logs?project=demo')
    render(<App />)
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(window.location.pathname + window.location.search).toBe('/system/posts?project=demo')
    // Back: the ops entry remounts on the popped address and adopts it.
    window.history.back()
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    expect(window.location.pathname + window.location.search).toBe('/system/logs?project=demo')
    // Forward: the board entry restores exactly what the forward entry names.
    window.history.forward()
    await waitFor(() => expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument())
    expect(window.location.pathname + window.location.search).toBe('/system/posts?project=demo')
    expect(screen.getByRole('tab', { name: 'Agent 留言板', selected: true })).toBeTruthy()
    // No late echo rewrote the forward address.
    await waitFor(() => expect(window.location.pathname + window.location.search).toBe('/system/posts?project=demo'))
  })

  it('restores a percent-encoded system project from history without rewriting the address (#1135)', async () => {
    stubConsoleFetch([], ['a b', 'demo'])
    const user = userEvent.setup()
    window.history.replaceState({}, '', '/system/logs?project=a%20b')
    render(<App />)
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    // Cold open: the mount's report echo must not rewrite the address
    // (`a%20b` stays `a%20b`, no duplicate history entry) and the filter
    // must come from the URL.
    expect(window.location.pathname + window.location.search).toBe('/system/logs?project=a%20b')
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('a b')
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(window.location.pathname + window.location.search).toBe('/system/posts?project=a+b')
    // Back: the popped entry names the same route with a differently
    // encoded project — the mount must adopt the page and filter in place.
    window.history.back()
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    expect(window.location.pathname + window.location.search).toBe('/system/logs?project=a%20b')
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('a b')
    // Forward: the forward entry is intact and restores the board.
    window.history.forward()
    await waitFor(() => expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument())
    expect(window.location.pathname + window.location.search).toBe('/system/posts?project=a+b')
  })

  it('adopts a system scope when the live query carries extra unrelated parameters, without rewriting them (#1135)', async () => {
    stubConsoleFetch([], ['a b', 'demo'])
    window.history.replaceState({}, '', '/system/logs?project=a%20b&team=x')
    render(<App />)
    await waitFor(() => expect(screen.getByRole('tab', { name: '原始日志', selected: true })).toBeTruthy())
    expect(screen.getByLabelText('日志项目筛选')).toHaveValue('a b')
    // The mount's echo is the same route: the unrelated parameter stays.
    await waitFor(() => expect(window.location.pathname + window.location.search).toBe('/system/logs?project=a%20b&team=x'))
  })

  it('keeps browser history and popstate working across entries and project pages', async () => {
    stubConsoleFetch([makeItem({ issue: { id: '42', title: '工单 42', body: '' } })])
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))

    // The workbench navigates: a real movement pushes a new entry.
    await user.click(screen.getByRole('button', { name: '导航全部会话' }))
    expect(window.location.pathname).toBe('/projects/demo/chats')

    // Visiting another top entry leaves the workbench history intact.
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    expect(window.location.pathname).toBe('/system/posts')
    expect(topNav().getByRole('tab', { name: '留言板', selected: true })).toBeTruthy()

    // Browser back returns to the workbench address and view.
    window.history.back()
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo/chats'))
    await waitFor(() => expect(topNav().getByRole('tab', { name: '工作台', selected: true })).toBeTruthy())
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"chats"')

    // Back once more restores the desk address the landing replaced.
    window.history.back()
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo'))
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"home"')

    // A popstate onto an issue deep link returns from the ops entry to the
    // workbench with the exact target route.
    window.history.pushState({}, '', '/projects/demo/issues/42')
    fireEvent(window, new PopStateEvent('popstate'))
    await waitFor(() => expect(window.location.pathname).toBe('/projects/demo/issues/42'))
    await waitFor(() => expect(topNav().getByRole('tab', { name: '工作台', selected: true })).toBeTruthy())
    expect(screen.getByTestId('ws-route')).toHaveTextContent('"page":"issue"')
  })

  it('keeps an unrecognizable address in place and diagnoses it in the page', () => {
    stubConsoleFetch()
    window.history.replaceState({}, '', '/nowhere/deep')
    render(<App />)
    // The URL is never silently rewritten to another resource.
    expect(window.location.pathname).toBe('/nowhere/deep')
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('地址无法识别')
    expect(alert).toHaveTextContent('/nowhere/deep')
    expect(topNav().getByRole('tab', { name: '工作台' })).toBeInTheDocument()
    // A navigation entry still works from the diagnostic page.
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: false })).toBeTruthy()
  })

  it('the system entry keeps its breadcrumb and the logs subview selectable', async () => {
    stubConsoleFetch()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByTestId('workspace')
    // The cross-view locate path (logs/usage/collab) is covered end to end
    // by App.opsEntry.test; here the entry-level contract: the system
    // entry hosts 原始日志 and carries the new breadcrumb name.
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '原始日志' }))
    expect(window.location.pathname).toBe('/system/logs')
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
    await screen.findByTestId('workspace')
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
