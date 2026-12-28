import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import Workspace from './components/Workspace'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// Issue #834 workbench coverage: consistent project/repository/branch
// identity across picker, new requirement and read-only project config; same
// issue number across projects; partial/missing project facts with explicit
// read scope and reason; and the narrow-screen navigation path.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
})

type FetchRoute = (path: string, init?: RequestInit) => Response | Promise<Response> | undefined

function mockFetch(route: FetchRoute) {
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    const response = await route(path, init)
    if (response) return response
    if (path.startsWith('/api/conversations')) return jsonResponse({ conversations: [] })
    if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
    if (path.startsWith('/api/issues/discussion')) return jsonResponse({ messages: [] })
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

function projects(route: FetchRoute): FetchRoute {
  return (path, init) => {
    if (path === '/api/projects') {
      return jsonResponse({ projects: ['alpha', 'beta'], model_enabled: true, version: 'v4' })
    }
    return route(path, init)
  }
}

function fullStatus() {
  return {
    projects: [
      {
        name: 'alpha',
        kind: 'github',
        base: 'dev',
        manual: false,
        require_spec: true,
        repo: 'ai-daming/alpha',
        queue: [],
        approval: {
          mode: 'paths',
          protected_branches: ['dev', 'main'],
          protected_paths: ['docs/**', 'server/**'],
        },
      },
      {
        name: 'beta',
        kind: 'local',
        base: 'release/v4',
        manual: true,
        require_spec: false,
        queue: [],
        approval: {
          mode: 'manual',
          protected_branches: [],
          protected_paths: [],
        },
      },
    ],
  }
}

function mixedStatus() {
  return {
    projects: [
      {
        name: 'alpha',
        kind: 'github',
        base: 'dev',
        manual: false,
        require_spec: true,
        repo: 'ai-daming/alpha',
        queue: [],
        approval: {
          mode: 'auto',
          protected_branches: [],
          protected_paths: [],
        },
      },
      {
        name: 'beta',
        kind: 'local',
        base: 'release/v4',
        manual: true,
        require_spec: false,
        queue: [],
        approval: {
          mode: 'manual',
          protected_branches: [],
          protected_paths: [],
        },
      },
    ],
  }
}

// Both complete and degraded rule/spec copy must be absent once a failed or
// partial read leaves only historical identity; explicit uncertainty notices
// are expected and are not part of this list.
const STALE_RULE_COPY = [
  '全部人工',
  '全局人工审批',
  '整份业务改动',
  '所有交付',
  '按保护规则',
  '自动交付',
  '无需人工审批',
  '未设置',
  '受保护分支',
  '受保护路径',
  '实施说明',
  '需要提供',
  '无需提供',
  '规则资料不完整',
  '规则未完整确认',
  '不推断为自动合并',
] as const

function expectKnownIdentityOnly(config: HTMLElement, project: string, repo: string, branch: string) {
  expect(within(config).queryByTestId('project-rules')).toBeNull()
  const known = within(config).getByTestId('project-config-known')
  expect(known).toHaveTextContent(project)
  expect(known).toHaveTextContent(repo)
  expect(known).toHaveTextContent(branch)
  for (const copy of STALE_RULE_COPY) {
    expect(config).not.toHaveTextContent(copy)
  }
}

const ruleCases = [
  {
    project: 'alpha',
    repo: 'ai-daming/alpha',
    branch: 'dev',
    status: mixedStatus,
    title: '自动交付：当前无需人工审批',
    approval: '无需人工审批，但仍受独立评审、托管检查与合入条件约束',
    spec: '需要提供',
  },
  {
    project: 'beta',
    repo: '本地仓库',
    branch: 'release/v4',
    status: mixedStatus,
    title: '全部人工：所有交付需人工审批',
    approval: '所有交付都需要人工审批',
    spec: '无需提供',
  },
]

describe('project identity and read-only config (#834)', () => {
  it('shows the same verifiable project, repo and branch in picker, new requirement, top bar and config', async () => {
    const user = userEvent.setup()
    mockFetch(
      projects((path) => {
        if (path === '/api/status') return jsonResponse(fullStatus())
      }),
    )
    render(<Workspace />)

    const pick = await screen.findByLabelText('选择项目')
    const picker = pick.closest('label')!
    await waitFor(() =>
      expect(within(picker).getByTestId('picker-project-identity')).toHaveTextContent(
        'alpha仓库 · ai-daming/alpha分支 · dev',
      ),
    )
    expect(screen.getByTestId('workspace-project-name')).toHaveTextContent('alpha')
    expect(screen.getByText('dev')).toBeInTheDocument()

    const startIdentity = screen.getByTestId('start-project-identity')
    expect(startIdentity).toHaveTextContent('项目 alpha')
    expect(startIdentity).toHaveTextContent('仓库 ai-daming/alpha')
    expect(startIdentity).toHaveTextContent('目标分支 dev')
    expect(startIdentity).not.toHaveTextContent('alpha/alpha')

    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    expect(within(config).getByRole('heading', { name: '项目配置' })).toBeVisible()
    expect(within(config).queryByRole('switch')).toBeNull()
    expect(within(config).queryByRole('checkbox')).toBeNull()
    const rules = within(config).getByTestId('project-rules')
    expect(rules).toHaveTextContent('alpha')
    expect(rules).toHaveTextContent('ai-daming/alpha')
    expect(rules).toHaveTextContent('dev')
    expect(rules).toHaveTextContent('docs/**')
    expect(within(config).queryByTestId('project-config-notice')).toBeNull()

    // Switching project on the same config page must replace the whole
    // identity/rule card and must not fabricate a remote path for a local repo.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await waitFor(() =>
      expect(within(screen.getByTestId('project-config')).getByTestId('project-rules')).toHaveTextContent(
        'release/v4',
      ),
    )
    const next = screen.getByTestId('project-config')
    expect(within(next).getByTestId('project-rules')).toHaveTextContent('beta')
    expect(next).not.toHaveTextContent('ai-daming/alpha')
    const nextPicker = screen.getByLabelText('选择项目').closest('label')!
    expect(within(nextPicker).getByTestId('picker-project-identity')).toHaveTextContent('本地仓库')
    expect(within(nextPicker).getByTestId('picker-project-identity')).toHaveTextContent('release/v4')
    expect(within(nextPicker).getByTestId('picker-project-identity')).not.toHaveTextContent('alpha')
  })

  it('keeps the newly selected project for the same issue number and its own config rules', async () => {
    const user = userEvent.setup()
    const convA = makeConv({ id: 'a42', project: 'alpha', issue_id: '42' })
    const convB = makeConv({ id: 'b42', project: 'beta', issue_id: '42' })
    const itemA = makeItem({
      project: 'alpha',
      issue: { id: '42', title: 'alpha 的任务', body: '' },
    })
    const itemB = makeItem({
      project: 'beta',
      issue: { id: '42', title: 'beta 的任务', body: '' },
    })
    mockFetch(
      projects((path) => {
        if (path === '/api/status') return jsonResponse(fullStatus())
        if (path === '/api/conversations') return jsonResponse({ conversations: [convA, convB] })
        if (path.startsWith('/api/items?project=alpha')) return jsonResponse({ items: [itemA] })
        if (path.startsWith('/api/items?project=beta')) return jsonResponse({ items: [itemB] })
        if (path === '/api/conversations/a42') return jsonResponse(convA)
        if (path === '/api/conversations/b42') return jsonResponse(convB)
        if (path.startsWith('/api/issues/discussion'))
          return jsonResponse({ item: path.includes('project=beta') ? itemB : itemA, messages: [] })
      }),
    )
    render(<Workspace />)

    await screen.findByLabelText('选择项目')
    await user.click(screen.getByRole('button', { name: '工单列表' }))
    expect(await screen.findByTestId('ops-item-alpha-42')).toBeVisible()
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    expect(await screen.findByTestId('ops-item-beta-42')).toBeVisible()
    await user.click(screen.getByTestId('ops-item-beta-42'))

    expect(await screen.findByRole('heading', { name: '#42 beta 的任务' })).toBeVisible()
    expect(screen.queryByText(/alpha 的任务/)).toBeNull()
    expect(screen.getByTestId('workspace-project-name')).toHaveTextContent('beta')
    expect(screen.getByText('release/v4')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('release/v4')
    expect(config).not.toHaveTextContent('ai-daming/alpha')
    expect(config).not.toHaveTextContent('dev')
  })

  it('keeps the known project and read scope when status is unavailable', async () => {
    const user = userEvent.setup()
    mockFetch(
      projects((path) => {
        if (path === '/api/status') {
          return new Response(JSON.stringify({ error: 'CV_ADMIN_PASSWORD=secret raw detail' }), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          })
        }
      }),
    )
    render(<Workspace />)

    await screen.findByLabelText('选择项目')
    const picker = screen.getByLabelText('选择项目').closest('label')!
    await waitFor(() =>
      expect(within(picker).getByTestId('picker-project-identity')).toHaveTextContent('读取失败'),
    )
    expect(within(picker).getByTestId('picker-project-identity')).toHaveTextContent('alpha')
    const start = screen.getByTestId('start-project-identity')
    expect(start).toHaveTextContent('项目 alpha')
    expect(start).toHaveTextContent('仓库 读取失败')
    expect(start).toHaveTextContent('目标分支 读取失败')
    expect(start).not.toHaveTextContent('alpha/alpha')

    const notice = await screen.findByText(/读取项目资料失败（读取范围：\/api\/status · 项目 alpha）/)
    expect(notice).toHaveTextContent('服务暂时不可用')
    expect(notice).not.toHaveTextContent('secret')
    expect(notice).not.toHaveTextContent('CV_ADMIN_PASSWORD')

    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    expect(within(config).getByRole('alert')).toHaveTextContent('读取范围：/api/status')
    expect(within(config).getByRole('alert')).toHaveTextContent('项目 alpha')
    expect(within(config).queryByTestId('project-rules')).toBeNull()
    expect(within(config).queryByRole('switch')).toBeNull()
    expect(within(config).queryByRole('checkbox')).toBeNull()
    expect(config).not.toHaveTextContent('alpha/alpha')

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await waitFor(() =>
      expect(within(screen.getByTestId('project-config')).getByRole('alert')).toHaveTextContent(
        '项目 beta',
      ),
    )
    expect(screen.getByTestId('project-config')).not.toHaveTextContent('alpha')
  })

  it('shows missing repo and delivery rules with read scope and keeps known branch', async () => {
    mockFetch(
      projects((path) => {
        if (path === '/api/status') {
          return jsonResponse({
            projects: [
              {
                name: 'alpha',
                kind: 'github',
                base: 'main',
                manual: false,
                require_spec: false,
                queue: [],
              },
            ],
          })
        }
      }),
    )
    render(<Workspace />)
    await screen.findByLabelText('选择项目')
    const user = userEvent.setup()
    await waitFor(() =>
      expect(
        within(screen.getByLabelText('选择项目').closest('label')!).getByTestId(
          'picker-project-identity',
        ),
      ).toHaveTextContent('仓库 · 未上报'),
    )
    expect(
      within(screen.getByLabelText('选择项目').closest('label')!).getByTestId(
        'picker-project-identity',
      ),
    ).toHaveTextContent('分支 · main')

    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    const notice = within(config).getByTestId('project-config-notice')
    expect(notice).toHaveTextContent('仓库名未返回')
    expect(notice).toHaveTextContent('读取范围：/api/status · 项目 alpha 的仓库')
    expect(notice).toHaveTextContent('交付规则资料未返回')
    expect(notice).toHaveTextContent('读取范围：/api/status · 项目 alpha 的交付规则')
    expect(notice).toHaveTextContent('不推断自动合并')
    // Known branch is preserved and the rules body still uses ProjectRules.
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('main')
    expect(config).not.toHaveTextContent('alpha/alpha')
  })

  it('keeps rendering a successful legacy status response that omits approval', async () => {
    const user = userEvent.setup()
    mockFetch(
      projects((path) => {
        if (path === '/api/status') {
          return jsonResponse({
            projects: [
              {
                name: 'alpha',
                kind: 'github',
                base: 'main',
                manual: true,
                require_spec: false,
                repo: 'ai-daming/alpha',
                queue: [],
              },
            ],
          })
        }
      }),
    )
    render(<Workspace />)
    await screen.findByTestId('start-project-identity')
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    expect(within(config).queryByTestId('project-config-known')).toBeNull()
    const rules = within(config).getByTestId('project-rules')
    expect(rules).toHaveTextContent('全部人工（规则资料不完整）')
    expect(rules).toHaveTextContent('交付规则资料未返回')
    expect(rules).toHaveTextContent('无需提供')
  })

  it('reports incomplete delivery rules with their error and preserves returned lists', async () => {
    const user = userEvent.setup()
    mockFetch(
      projects((path) => {
        if (path === '/api/status') {
          return jsonResponse({
            projects: [
              {
                name: 'alpha',
                kind: 'github',
                base: 'dev',
                manual: false,
                require_spec: false,
                repo: 'ai-daming/alpha',
                queue: [],
                approval: {
                  mode: 'unknown',
                  protected_branches: ['dev'],
                  protected_paths: ['server/**'],
                  error: '保护规则配置读取失败',
                },
              },
            ],
          })
        }
      }),
    )
    render(<Workspace />)
    await screen.findByTestId('start-project-identity')
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    const notice = within(config).getByTestId('project-config-notice')
    expect(notice).toHaveTextContent('交付规则资料不完整')
    expect(notice).toHaveTextContent('保护规则配置读取失败')
    expect(notice).toHaveTextContent('读取范围：/api/status · 项目 alpha 的交付规则')
    const rules = within(config).getByTestId('project-rules')
    expect(rules).toHaveTextContent('dev')
    expect(rules).toHaveTextContent('server/**')
  })

  it('keeps last-known facts when a status refresh fails and never carries them to another project', async () => {
    const user = userEvent.setup()
    let statusCalls = 0
    mockFetch(
      projects((path) => {
        if (path !== '/api/status') return
        statusCalls++
        if (statusCalls === 1) return jsonResponse(fullStatus())
        return new Response(JSON.stringify({ error: 'internal' }), {
          status: 503,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )
    render(<Workspace />)
    await waitFor(() =>
      expect(screen.getByTestId('start-project-identity')).toHaveTextContent('ai-daming/alpha'),
    )
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    expect(within(screen.getByTestId('project-config')).getByTestId('project-rules')).toHaveTextContent(
      'ai-daming/alpha',
    )

    await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
    let config = screen.getByTestId('project-config')
    const alphaNotice = await within(config).findByRole('alert')
    expect(alphaNotice).toHaveTextContent('读取项目资料失败')
    expect(alphaNotice).toHaveTextContent('读取范围：/api/status · 项目 alpha')
    expect(alphaNotice).toHaveTextContent('已保留上次已知的项目、仓库与目标分支')
    expect(alphaNotice).toHaveTextContent('不再作为当前规则显示')
    expect(alphaNotice).not.toHaveTextContent('secret')
    // Identity and branch survive the failed read; the previous "paths" rule
    // must not be presented as the current effective rule.
    expectKnownIdentityOnly(config, 'alpha', 'ai-daming/alpha', 'dev')

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await waitFor(() =>
      expect(within(screen.getByTestId('project-config')).getByRole('alert')).toHaveTextContent(
        '读取范围：/api/status · 项目 beta',
      ),
    )
    config = screen.getByTestId('project-config')
    expectKnownIdentityOnly(config, 'beta', '本地仓库', 'release/v4')
    expect(config).not.toHaveTextContent('ai-daming/alpha')
  })

  it.each(ruleCases)(
    'shows only known identity after a failed status refresh for $project and restores rules after success',
    async (c) => {
      const user = userEvent.setup()
      let statusCalls = 0
      mockFetch(
        projects((path) => {
          if (path !== '/api/status') return
          statusCalls++
          if (statusCalls === 2) {
            return new Response(JSON.stringify({ error: 'internal' }), {
              status: 503,
              headers: { 'Content-Type': 'application/json' },
            })
          }
          return jsonResponse(c.status())
        }),
      )
      render(<Workspace />)
      await screen.findByLabelText('选择项目')
      if (c.project !== 'alpha') {
        await user.selectOptions(screen.getByLabelText('选择项目'), c.project)
      }
      await waitFor(() =>
        expect(screen.getByTestId('start-project-identity')).toHaveTextContent(c.repo),
      )
      await waitFor(() =>
        expect(screen.getByTestId('start-project-identity')).toHaveTextContent(c.branch),
      )
      await user.click(screen.getByRole('button', { name: '项目配置' }))
      let config = screen.getByTestId('project-config')
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.title)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.approval)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.spec)

      await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
      const notice = await within(config).findByRole('alert')
      expect(notice).toHaveTextContent('读取项目资料失败')
      expect(notice).toHaveTextContent(`读取范围：/api/status · 项目 ${c.project}`)
      expect(notice).toHaveTextContent('已保留上次已知的项目、仓库与目标分支')
      config = screen.getByTestId('project-config')
      expectKnownIdentityOnly(config, c.project, c.repo, c.branch)

      await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
      await waitFor(() =>
        expect(
          within(screen.getByTestId('project-config')).queryByTestId('project-config-notice'),
        ).toBeNull(),
      )
      config = screen.getByTestId('project-config')
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.title)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.approval)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.spec)
    },
  )

  it.each(ruleCases)(
    'shows only known identity when a partial status response omits $project and restores rules after success',
    async (c) => {
      const user = userEvent.setup()
      let statusCalls = 0
      mockFetch(
        projects((path) => {
          if (path !== '/api/status') return
          statusCalls++
          const status = c.status()
          if (statusCalls === 2) {
            return jsonResponse({
              projects: status.projects.filter((p) => p.name !== c.project),
            })
          }
          return jsonResponse(status)
        }),
      )
      render(<Workspace />)
      await screen.findByLabelText('选择项目')
      if (c.project !== 'alpha') {
        await user.selectOptions(screen.getByLabelText('选择项目'), c.project)
      }
      await waitFor(() =>
        expect(screen.getByTestId('start-project-identity')).toHaveTextContent(c.repo),
      )
      await waitFor(() =>
        expect(screen.getByTestId('start-project-identity')).toHaveTextContent(c.branch),
      )
      await user.click(screen.getByRole('button', { name: '项目配置' }))
      let config = screen.getByTestId('project-config')
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.title)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.approval)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.spec)

      await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
      const notice = await within(config).findByTestId('project-config-notice')
      expect(notice).toHaveTextContent(`本次项目资料未返回“${c.project}”`)
      expect(notice).toHaveTextContent('读取范围：/api/status 项目列表')
      expect(notice).toHaveTextContent('已保留上次已知的项目、仓库与目标分支')
      config = screen.getByTestId('project-config')
      expectKnownIdentityOnly(config, c.project, c.repo, c.branch)

      await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
      await waitFor(() =>
        expect(
          within(screen.getByTestId('project-config')).queryByTestId('project-config-notice'),
        ).toBeNull(),
      )
      config = screen.getByTestId('project-config')
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.title)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.approval)
      expect(within(config).getByTestId('project-rules')).toHaveTextContent(c.spec)
    },
  )

  it('does not keep a removed remote repository as current when the project is returned again', async () => {
    const user = userEvent.setup()
    let statusCalls = 0
    mockFetch(
      projects((path) => {
        if (path !== '/api/status') return
        statusCalls++
        if (statusCalls === 1) return jsonResponse(fullStatus())
        // The project moved to a local checkout: the remote repo is gone and
        // the branch is omitted. The repo must not fall back to the previous
        // remote; the known branch is kept.
        return jsonResponse({
          projects: [
            {
              name: 'alpha',
              kind: 'local',
              base: '',
              manual: false,
              require_spec: true,
              queue: [],
            },
          ],
        })
      }),
    )
    render(<Workspace />)
    await waitFor(() =>
      expect(screen.getByTestId('start-project-identity')).toHaveTextContent('ai-daming/alpha'),
    )
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    expect(within(screen.getByTestId('project-config')).getByTestId('project-rules')).toHaveTextContent(
      'ai-daming/alpha',
    )
    await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
    const picker = screen.getByLabelText('选择项目').closest('label')!
    await waitFor(() =>
      expect(within(picker).getByTestId('picker-project-identity')).toHaveTextContent('本地仓库'),
    )
    const identity = within(picker).getByTestId('picker-project-identity')
    expect(identity).not.toHaveTextContent('ai-daming/alpha')
    // The known branch is preserved even though this response omitted it.
    expect(identity).toHaveTextContent('分支 · dev')
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = screen.getByTestId('project-config')
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('本地仓库')
    expect(config).not.toHaveTextContent('ai-daming/alpha')
  })

  it('reaches project selection, config and identity from the narrow-screen navigation', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'matchMedia',
      vi.fn((query: string) => ({
        matches: /max-width:\s*(780|1139)px/.test(query),
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
      })),
    )
    let statusCalls = 0
    mockFetch(
      projects((path) => {
        if (path !== '/api/status') return
        statusCalls++
        if (statusCalls === 2) {
          return new Response(JSON.stringify({ error: 'internal' }), {
            status: 503,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return jsonResponse(fullStatus())
      }),
    )
    render(<App />)

    await waitFor(() =>
      expect(screen.getByTestId('start-project-identity')).toHaveTextContent('ai-daming/alpha'),
    )
    expect(screen.getByTestId('start-project-identity')).toHaveTextContent('目标分支 dev')

    await user.click(screen.getByRole('button', { name: '打开导航' }))
    expect(document.querySelector('.cv-app')).toHaveClass('show-menu')
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await waitFor(() =>
      expect(screen.getByTestId('start-project-identity')).toHaveTextContent('release/v4'),
    )
    expect(document.querySelector('.cv-app')).not.toHaveClass('show-menu')
    await user.click(screen.getByRole('button', { name: '打开导航' }))
    expect(document.querySelector('.cv-app')).toHaveClass('show-menu')
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    expect(document.querySelector('.cv-app')).not.toHaveClass('show-menu')
    let config = screen.getByTestId('project-config')
    expect(within(config).getByRole('heading', { name: '项目配置' })).toBeVisible()
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('release/v4')
    expect(config).not.toHaveTextContent('ai-daming/alpha')
    expect(config).not.toHaveTextContent('dev')

    // Narrow screen uses the same failed-read path: keep only known identity,
    // then show the manual rule again after a successful refresh.
    await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
    const notice = await within(config).findByRole('alert')
    expect(notice).toHaveTextContent('读取项目资料失败')
    expect(notice).toHaveTextContent('读取范围：/api/status · 项目 beta')
    config = screen.getByTestId('project-config')
    expectKnownIdentityOnly(config, 'beta', '本地仓库', 'release/v4')
    await user.click(screen.getByRole('button', { name: '刷新项目资料' }))
    await waitFor(() =>
      expect(
        within(screen.getByTestId('project-config')).queryByTestId('project-config-notice'),
      ).toBeNull(),
    )
    config = screen.getByTestId('project-config')
    expect(within(config).getByTestId('project-rules')).toHaveTextContent(
      '全部人工：所有交付需人工审批',
    )
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('无需提供')
  })
})
