import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { openFixtureButton, jsonResponse, makeConv, makeItem } from './test/helpers'
import type { Item } from './api/types'

// Issue #1081 follow-up: the existing project rules view used to be owned
// only by the workbench (工作台 → 项目配置). It is now also surfaced, as
// the SAME view and data (the runtime-owned ProjectRules component over
// GET /api/status), under 系统与管理 → 项目管理与规则. These regressions cover
// both navigation contexts:
// - top-level system navigation: entry ownership, real rule data, empty
//   selection and read failure (no stale rule conclusion survives);
// - issue-context navigation: the approval-card entry still opens the
//   workbench rules page and returns to the exact issue — the new system
//   subview must not fork or replace that contextual flow.

const HEAD = 'abcd1234abcd1234'
const BASE = 'base9988base9988'

const demoStatus = {
  runners: [],
  teams: [],
  projects: [
    {
      name: 'demo',
      kind: 'github',
      base: 'main',
      manual: false,
      require_spec: false,
      repo: 'ai-daming/demo',
      queue: [],
      approval: {
        mode: 'paths',
        protected_branches: ['main'],
        protected_paths: ['AGENTS.md', 'docs/**'],
      },
    },
  ],
  channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
}

function approvalItem(): Item {
  return makeItem({
    project: 'demo',
    issue: { id: '42', title: '登录页记住我', body: '' },
    status: 'approval',
    pr: { id: '656', branch: 'candidate', head: HEAD, base: BASE },
    approval: { reason: '候选命中受保护路径，需要人工审批', head: HEAD, base: BASE },
  })
}

function stubConsoleFetch(options: {
  items?: Item[]
  status?: unknown | (() => unknown)
  projects?: string[]
  models?: unknown | (() => unknown)
  approvalPreview?: unknown
} = {}) {
  let calls = 0
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/projects')) return jsonResponse({ projects: options.projects ?? ['demo'], model_enabled: true })
      if (url.startsWith('/api/status')) {
        calls += 1
        if (typeof options.status === 'function') return jsonResponse(await options.status())
        if (options.status === undefined) return jsonResponse({ projects: [] })
        return jsonResponse(options.status)
      }
      if (url === '/api/conversations' || url.startsWith('/api/conversations?')) return jsonResponse({ conversations: [makeConv({ id: 'c1', issue_id: '42' })] })
      if (url.startsWith('/api/items/runtime')) return jsonResponse({ projects: [], teams: [], runners: [], channels: {}, audit_preservation: {} })
      if (url.startsWith('/api/items')) return jsonResponse({ items: options.items ?? [] })
      if (url.startsWith('/api/models/config')) {
        const models = typeof options.models === 'function'
          ? await options.models()
          : options.models ?? {
              global: { cli: 'codex', model: 'gpt-x' },
              projects: { demo: { cli: 'claude', model: 'claude-x' } },
              runners: {},
            }
        return jsonResponse(models)
      }
      if (url.startsWith('/api/approval/preview')) {
        return jsonResponse(options.approvalPreview ?? {
          project: 'demo',
          mode: 'auto',
          reason: '未命中保护规则',
          protected_paths_hit: [],
        })
      }
      if (url.includes('/api/conversations/c1')) return jsonResponse(makeConv({ id: 'c1', issue_id: '42' }))
      if (url.startsWith('/api/issues/discussion')) {
        return jsonResponse({ ...makeConv({ id: 'c1', issue_id: '42' }), issue_id: '42', messages: [], item: options.items?.[0] })
      }
      if (url.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      throw new Error('unexpected fetch: ' + url)
    }),
  )
  return () => calls
}

const topNav = () => within(screen.getByRole('tablist', { name: '主导航' }))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('系统与管理 → 项目管理与规则 (top-level system navigation)', () => {
  it('lists 项目规则 only under the system entry and renders the real effective rules', async () => {
    stubConsoleFetch({ status: demoStatus })
    const user = userEvent.setup()
    render(<App />)

    // The runners entry does not own the rules view.
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    const runnersSidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(runnersSidebar).queryByRole('tab', { name: '项目管理与规则' })).toBeNull()
    expect(within(runnersSidebar).queryByRole('tab', { name: 'Runner 探针与路径配置' })).toBeNull()

    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    const sidebar = screen.getByRole('tablist', { name: '运维子视图' })
    expect(within(sidebar).getByRole('tab', { name: '项目管理与规则' })).toBeInTheDocument()
    await user.click(within(sidebar).getByRole('tab', { name: '项目管理与规则' }))

    // The same runtime-owned view and data, not a forked implementation.
    const area = screen.getByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    await user.selectOptions(select, 'demo')
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getAllByText('系统与管理').length).toBeGreaterThan(0)
    await waitFor(() => expect(within(area).getByTestId('project-rules')).toBeInTheDocument())
    expect(within(area).getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')
    expect(within(area).getByTestId('project-rules-branches')).toHaveTextContent('main')
    expect(within(area).getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md、docs/**')
  })

  it('shows hosted/checks honesty, existing delivery preview and the fallback model entry', async () => {
    const candidate = approvalItem()
    stubConsoleFetch({
      status: demoStatus,
      items: [candidate],
      approvalPreview: {
        project: 'demo',
        target_branch: 'main',
        head: HEAD,
        base: BASE,
        mode: 'paths',
        reason: '候选命中受保护路径',
        protected_paths_hit: ['AGENTS.md'],
      },
    })
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    const area = await screen.findByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    await user.selectOptions(select, 'demo')
    await waitFor(() => expect(within(area).getByTestId('project-rules')).toBeInTheDocument())

    // Hosting/enrollment stay read-only with honest Checks availability.
    expect(within(area).getByTestId('ops-project-hosting')).toHaveTextContent('已配置托管')
    expect(within(area).getByTestId('ops-project-checks')).toHaveTextContent('/api/status 不返回')
    expect(within(area).getByTestId('ops-project-checks')).toHaveTextContent('server.json')
    expect(within(area).getByTestId('ops-project-enrollment')).toHaveTextContent('pre_enrollment')
    const guidance = within(area).getByTestId('ops-project-guidance')
    expect(guidance).toHaveTextContent('server.json')
    expect(guidance).toHaveTextContent('checks')
    expect(guidance).toHaveTextContent('manual')
    expect(guidance).toHaveTextContent('protected_branches')

    // The existing delivery-preview workflow runs over the real candidate.
    expect(within(area).getByTestId('project-preview')).toBeInTheDocument()
    await waitFor(() => expect(within(area).getByTestId('project-preview-mode')).toHaveTextContent('按规则：命中受保护路径'))

    // Project fallback comes from the #1082 read model, linked to its entry.
    expect(await within(area).findByTestId('ops-project-model-value')).toHaveTextContent('claude → claude-x')
    expect(within(area).getByTestId('ops-project-global-model')).toHaveTextContent('codex → gpt-x')
    expect(within(area).getByTestId('ops-project-fallback-link')).toHaveTextContent('Runner 探针与路径配置')
    // The link requests the dedicated Runner management subview.
    expect(within(area).getByTestId('ops-project-model')).toHaveTextContent('先选 CLI → 再选模型')
    // The project fallback editor itself lives in 团队与规范: the readout
    // points there with the selected project instead of a project-scoped
    // navigation contract.
    expect(within(area).getByTestId('ops-project-model-edit-hint')).toHaveTextContent('团队与规范')
    expect(within(area).getByTestId('ops-project-model-edit-hint')).toHaveTextContent('demo')
  })

  it('keeps effective rules and explains local failures when model/items reads fail', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = String(path)
        if (url.startsWith('/api/projects')) return jsonResponse({ projects: ['demo'], model_enabled: true })
        if (url.startsWith('/api/status')) return jsonResponse(demoStatus)
        if (url.startsWith('/api/models/config')) throw new Error('模型配置不可用')
        if (url.startsWith('/api/items')) throw new Error('工单列表不可用')
        if (url === '/api/conversations' || url.startsWith('/api/conversations?')) return jsonResponse({ conversations: [makeConv({ id: 'c1', issue_id: '42' })] })
        throw new Error('unexpected fetch: ' + url)
      }),
    )
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    const area = await screen.findByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    await user.selectOptions(select, 'demo')
    await waitFor(() => expect(within(area).getByTestId('project-rules')).toBeInTheDocument())
    expect(within(area).getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')
    expect(await within(area).findByTestId('ops-project-model-note')).toHaveTextContent('GET /api/models/config')
    expect(await within(area).findByTestId('ops-project-items-note')).toHaveTextContent('GET /api/items')
    // A failed auxiliary read never clears the effective rules or invents a candidate.
    expect(within(area).getByTestId('project-preview-empty')).toBeInTheDocument()
  })

  it('asks for a project selection before showing any rule', async () => {
    stubConsoleFetch({ status: demoStatus })
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    expect(await screen.findByTestId('ops-rules')).toHaveTextContent('请先在上方选择一个项目')
    expect(screen.queryByTestId('project-rules')).toBeNull()
  })

  it('keeps a failing rules read diagnosable and never shows a stale rule conclusion', async () => {
    let fail = false
    stubConsoleFetch({ status: () => (fail ? Promise.reject(new Error('服务暂时不可用')) : demoStatus) })
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    let area = await screen.findByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    await user.selectOptions(select, 'demo')
    await waitFor(() => expect(within(area).getByTestId('project-rules')).toBeInTheDocument())
    expect(within(area).getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')

    // The refresh fails: the previous rule conclusion is dropped and the
    // notice names the read range, never presenting the old rule as current.
    fail = true
    await user.click(screen.getByRole('button', { name: '刷新项目规则' }))
    const notice = await screen.findByTestId('ops-rules-notice')
    expect(notice).toHaveTextContent('读取项目资料失败')
    expect(notice).toHaveTextContent('/api/status')
    expect(screen.queryByTestId('project-rules')).toBeNull()

    // Recovery through the same entry: the rules come back from a fresh read.
    fail = false
    await user.click(screen.getByRole('button', { name: '刷新项目规则' }))
    area = screen.getByTestId('ops-rules')
    await waitFor(() => expect(within(screen.getByTestId('ops-rules')).getByTestId('project-rules')).toBeInTheDocument())
    expect(within(screen.getByTestId('ops-rules')).getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')
  })

  it('scopes rules and fallback identity to the selected project while another read is pending or fails', async () => {
    // Whole /api/status response carries both projects; each project has a
    // distinct target branch so a cross-project leak is directly observable.
    const beta = {
      ...demoStatus.projects[0],
      name: 'beta',
      repo: 'ai-daming/beta',
      base: 'release',
      approval: { mode: 'branch', protected_branches: ['release'], protected_paths: [] },
    }
    const whole = { ...demoStatus, projects: [demoStatus.projects[0], beta] }
    const pending: Array<(ok: boolean, value?: unknown, error?: Error) => void> = []
    stubConsoleFetch({
      projects: ['demo', 'beta'],
      status: () =>
        new Promise((resolve, reject) =>
          pending.push((ok, value, error) => (ok ? resolve(value) : reject(error))),
        ),
    })
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    const area = await screen.findByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    const settleAll = (value: unknown) => {
      while (pending.length) pending.shift()!(true, value)
    }

    // Mount reads settle with the whole response (demo + beta); the nav also
    // reads /api/status once on mount, so drain every queued read.
    await waitFor(() => expect(pending.length).toBeGreaterThan(0))
    settleAll(whole)

    // demo's read settles successfully.
    await user.selectOptions(select, 'demo')
    settleAll(whole)
    await waitFor(() => expect(within(area).getByTestId('project-rules-branches')).toHaveTextContent('main'))

    // beta is selected while beta's read is still pending: the view must show
    // beta's own returned entry — never demo's rules under beta.
    await user.selectOptions(select, 'beta')
    expect(within(area).getByTestId('project-rules')).toHaveTextContent('beta')
    expect(within(area).getByTestId('project-rules-branches')).toHaveTextContent('release')
    expect(within(area).getByTestId('project-rules-branches')).not.toHaveTextContent('main')

    // beta's read fails: the fallback identity stays beta's, with the failure
    // named, and no rule conclusion survives the failed read.
    await waitFor(() => expect(pending.length).toBeGreaterThan(0))
    while (pending.length) pending.shift()!(false, undefined, new Error('beta 读取失败'))
    const notice = await screen.findByTestId('ops-rules-notice')
    expect(notice).toHaveTextContent('读取项目资料失败')
    expect(notice).toHaveTextContent('项目 beta')
    const identity = screen.getByTestId('ops-rules-identity')
    expect(identity).toHaveTextContent('beta')
    expect(identity).toHaveTextContent('ai-daming/beta')
    expect(identity).toHaveTextContent('release')
    expect(identity).not.toHaveTextContent('demo')
    expect(screen.queryByTestId('project-rules')).toBeNull()
  })

  it('shows the known-project fallback when the read succeeds but omits the selected project', async () => {
    stubConsoleFetch({ status: { ...demoStatus, projects: [] } })
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    const area = await screen.findByTestId('ops-rules')
    const select = within(area).getByLabelText('系统项目筛选') as HTMLSelectElement
    await user.selectOptions(select, 'demo')
    const notice = await screen.findByTestId('ops-rules-notice')
    expect(notice).toHaveTextContent('项目资料未返回“demo”')
    expect(screen.getByTestId('ops-rules-known')).toBeInTheDocument()
    expect(screen.queryByTestId('project-rules')).toBeNull()
  })
})

describe('issue-context rules navigation keeps its workbench flow', () => {
  it('the approval-card entry still opens the workbench rules page and returns to the exact issue', async () => {
    stubConsoleFetch({ items: [approvalItem()], status: demoStatus })
    const user = userEvent.setup()
    // #1145: the desk item entry is an issue navigation; the exact
    // (project, issue) standalone ticket work page hosts the approval card.
    render(<App />)
    await user.click(await openFixtureButton('在独立工单页打开 42'))
    const entry = await screen.findByTestId('open-project-rules', {}, { timeout: 4000 })
    await user.click(entry)

    // The workbench config page owns the contextual view — not the new ops subview.
    const config = await screen.findByTestId('project-config')
    expect(within(config).getByTestId('project-rules')).toBeVisible()
    expect(within(config).getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')
    expect(screen.queryByTestId('ops-rules')).toBeNull()

    await user.click(within(config).getByTestId('config-return-issue'))
    await waitFor(() => expect(screen.queryByTestId('project-config')).toBeNull())
    expect(await screen.findByTestId('open-project-rules')).toBeInTheDocument()
    // #1135: the return is a navigation to the entry issue's own path —
    // the issue address is kept, never rewritten into the chat address.
    expect(window.location.pathname).toBe('/projects/demo/issues/42')
  })
})
