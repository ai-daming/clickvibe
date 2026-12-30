import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import ProjectRules, { describeProjectRules } from './components/ProjectRules'
import OpsRuntime from './components/ops/OpsRuntime'
import { normalizeStatus } from './components/ops/runtimeModel'
import type { OpsViewProps } from './components/ops/contracts'
import type { ProjectStatusView, StatusResponse } from './api/types'
import { jsonResponse } from './test/helpers'

const props: OpsViewProps = {
  projects: ['foo', 'bar'],
  project: '',
  onProjectChange: () => {},
  onOpenIssue: () => {},
}

function project(overrides: Partial<ProjectStatusView> = {}): ProjectStatusView {
  return {
    name: 'demo',
    kind: 'github',
    repo: 'acme/demo',
    base: 'main',
    manual: false,
    require_spec: true,
    approval: {
      mode: 'auto',
      protected_branches: [],
      protected_paths: [],
    },
    queue: [],
    ...overrides,
  }
}

function makeStatus(projects: ProjectStatusView[]): StatusResponse {
  return {
    runners: [],
    teams: [],
    projects,
    channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
  }
}

function stubStatus(status: unknown) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/status')
      expect(init?.cache).toBe('no-store')
      return jsonResponse(status)
    }),
  )
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('ProjectRules read-only component', () => {
  it('shows project, repository, target branch and complete manual rules', () => {
    render(
      <ProjectRules
        project={project({
          name: 'demo',
          repo: 'acme/demo',
          base: 'main',
          manual: true,
          require_spec: true,
          approval: {
            mode: 'manual',
            protected_branches: ['main', 'release/*'],
            protected_paths: ['AGENTS.md', 'docs/**'],
          },
        })}
      />,
    )
    const box = screen.getByTestId('project-rules')
    expect(box).toHaveTextContent('demo')
    expect(box).toHaveTextContent('acme/demo')
    expect(box).toHaveTextContent('main')
    expect(box).toHaveTextContent('全部人工：所有交付需人工审批')
    expect(box).toHaveTextContent('所有交付都需要人工审批')
    expect(box).toHaveTextContent('整份业务改动')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('main、release/*')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md、docs/**')
    expect(box).toHaveTextContent('需要提供')
    expect(screen.getByTestId('project-rules-note')).toHaveTextContent('单个候选的审批原因')
    expect(screen.queryByTestId('project-rules-warning')).toBeNull()
  })

  it('explains protected branch scope and keeps the full configured branch list', () => {
    render(
      <ProjectRules
        project={project({
          base: 'main',
          approval: {
            mode: 'branch',
            protected_branches: ['main', 'release/*'],
            protected_paths: ['AGENTS.md'],
          },
        })}
      />,
    )
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：目标分支受保护')
    expect(screen.getByTestId('project-rules-approval')).toHaveTextContent(
      '目标分支 main 受保护，所有交付都需要人工审批',
    )
    expect(screen.getByTestId('project-rules-scope')).toHaveTextContent('整份业务改动')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('main、release/*')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md')
    expect(screen.queryByTestId('project-rules-warning')).toBeNull()
  })

  it('explains protected paths as a per-candidate rule rather than whole-change approval', () => {
    render(
      <ProjectRules
        project={project({
          approval: {
            mode: 'paths',
            protected_branches: ['main'],
            protected_paths: ['AGENTS.md', 'docs/**'],
          },
        })}
      />,
    )
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('按保护规则：受保护路径')
    expect(screen.getByTestId('project-rules-approval')).toHaveTextContent(
      '仅当候选改动命中受保护路径时需要人工审批',
    )
    expect(screen.getByTestId('project-rules-scope')).toHaveTextContent('仅受保护路径上的改动')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('main')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md、docs/**')
  })

  it('states automatic delivery is still bounded by review, checks and merge conditions', () => {
    render(<ProjectRules project={project({ base: 'develop' })} />)
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('自动交付：当前无需人工审批')
    expect(screen.getByTestId('project-rules-approval')).toHaveTextContent('仍受独立评审、托管检查与合入条件约束')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('未设置')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('未设置')
    expect(screen.queryByTestId('project-rules-warning')).toBeNull()
  })

  it('never infers automatic delivery when the approval payload is missing', () => {
    const legacy = project({ manual: false, approval: undefined })
    expect(describeProjectRules(legacy)).toMatchObject({ mode: 'unknown', complete: false })
    render(<ProjectRules project={legacy} />)
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('规则未完整确认')
    expect(screen.getByTestId('project-rules-mode')).not.toHaveTextContent('自动交付')
    expect(screen.getByTestId('project-rules-approval')).toHaveTextContent('不推断为自动合并')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('未知')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('未知')
    const warning = screen.getByTestId('project-rules-warning')
    expect(warning).toHaveTextContent('GET /api/status')
    expect(warning).toHaveTextContent('交付规则资料未返回')
    // Known project identity and branch are preserved.
    expect(screen.getByTestId('project-rules')).toHaveTextContent('demo')
    expect(screen.getByTestId('project-rules')).toHaveTextContent('main')
    expect(screen.getByTestId('project-rules')).toHaveTextContent('acme/demo')
  })

  it('preserves a known legacy global manual rule while flagging incomplete rules', () => {
    render(<ProjectRules project={project({ manual: true, approval: undefined })} />)
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('全部人工（规则资料不完整）')
    expect(screen.getByTestId('project-rules-mode')).not.toHaveTextContent('自动交付')
    expect(screen.getByTestId('project-rules-warning')).toHaveTextContent('交付规则资料未返回')
  })

  it('shows a partial rule read error with scope and reason without claiming auto or dropping known lists', () => {
    const broken = project({
      approval: {
        mode: 'auto',
        protected_branches: ['main'],
        protected_paths: ['AGENTS.md'],
        error: 'protected_paths pattern invalid: [',
      },
    })
    render(<ProjectRules project={broken} />)
    expect(screen.getByTestId('project-rules-mode')).not.toHaveTextContent('自动交付')
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('规则未完整确认')
    expect(screen.getByTestId('project-rules-approval')).toHaveTextContent('不推断为自动合并')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('main')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md')
    const warning = screen.getByTestId('project-rules-warning')
    expect(warning).toHaveTextContent('项目交付规则')
    expect(warning).toHaveTextContent('protected_paths pattern invalid: [')
  })

  it('does not fabricate a remote path when a GitHub project has no repository', () => {
    render(<ProjectRules project={project({ name: 'LocalOnly', kind: 'github', repo: undefined })} />)
    expect(screen.getByTestId('project-rules')).toHaveTextContent('未返回仓库标识')
    expect(screen.getByTestId('project-rules')).not.toHaveTextContent('LocalOnly/LocalOnly')
    expect(screen.getByTestId('project-rules-warning')).toHaveTextContent('仓库标识未返回')
    expect(screen.getByTestId('project-rules-warning')).toHaveTextContent('未按项目名拼接远端路径')
  })

  it('labels a local project without inventing a repository', () => {
    render(<ProjectRules project={project({ name: 'local-demo', kind: 'local', repo: undefined })} />)
    expect(screen.getByTestId('project-rules')).toHaveTextContent('本地仓库（无远端标识）')
    expect(screen.queryByTestId('project-rules-warning')).toBeNull()
  })

  it('tolerates null lists from Go and malformed lists without crashing', () => {
    const rawNull = project({
      approval: {
        mode: 'paths',
        protected_branches: null as unknown as string[],
        protected_paths: null as unknown as string[],
      },
    })
    expect(describeProjectRules(rawNull)).toMatchObject({
      mode: 'paths',
      complete: true,
      branchText: '未设置',
      pathText: '未设置',
    })
    const rawBad = project({
      approval: {
        mode: 'paths',
        protected_branches: ['main'],
        protected_paths: 'AGENTS.md' as unknown as string[],
      },
    })
    render(<ProjectRules project={rawBad} />)
    expect(screen.getByTestId('project-rules-mode')).toHaveTextContent('规则未完整确认')
    expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('main')
    expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('未知')
    expect(screen.getByTestId('project-rules-warning')).toHaveTextContent('受保护路径清单缺失或格式异常')
  })
})

describe('status parsing for project repo and approval rules', () => {
  const baseProject = {
    name: 'demo',
    kind: 'github',
    base: 'main',
    manual: false,
    require_spec: false,
    queue: null,
  }

  it('normalizes Go null lists, trims repository identity and preserves legacy absence as absent', () => {
    const normalized = normalizeStatus(
      makeStatus([
        {
          ...baseProject,
          repo: '  acme/demo  ',
          approval: { mode: 'branch', protected_branches: null, protected_paths: ['AGENTS.md'] },
        } as unknown as ProjectStatusView,
        { ...baseProject, name: 'legacy' } as unknown as ProjectStatusView,
      ]),
    )
    expect(normalized).not.toBeNull()
    expect(normalized!.projects[0].queue).toEqual([])
    expect(normalized!.projects[0].repo).toBe('acme/demo')
    expect(normalized!.projects[0].approval).toEqual({
      mode: 'branch',
      protected_branches: [],
      protected_paths: ['AGENTS.md'],
    })
    expect(normalized!.projects[1].approval).toBeUndefined()
    expect(normalized!.projects[1].repo).toBeUndefined()
  })

  it('degrades a malformed approval or repo locally instead of discarding known project and queue data', () => {
    const normalized = normalizeStatus(
      makeStatus([
        {
          ...baseProject,
          name: 'broken',
          repo: { path: '/secret/local/path' } as unknown as string,
          manual: false,
          approval: {
            mode: 'auto',
            protected_branches: ['main'],
            protected_paths: 42,
          } as unknown as ProjectStatusView['approval'],
          queue: [{ issue: '12', stage: 'wait', drifts: 0 }],
        } as unknown as ProjectStatusView,
      ]),
    )
    expect(normalized).not.toBeNull()
    const p = normalized!.projects[0]
    expect(p.name).toBe('broken')
    expect(p.base).toBe('main')
    expect(p.repo).toBeUndefined()
    expect(p.queue).toHaveLength(1)
    expect(p.approval?.mode).toBe('auto')
    expect(p.approval?.protected_branches).toEqual(['main'])
    expect(p.approval?.protected_paths).toEqual([])
    expect(p.approval?.error).toContain('受保护路径清单缺失或格式异常')
    const rules = describeProjectRules(p)
    expect(rules.complete).toBe(false)
    expect(rules.mode).toBe('unknown')
    expect(rules.protectedBranches).toEqual(['main'])
  })
})

describe('ops runtime rules, failure paths and project switching', () => {
  it('renders the actual rule mode, repository and protected lists on each runtime card', async () => {
    const foo = project({
      name: 'foo',
      base: 'main',
      approval: {
        mode: 'paths',
        protected_branches: ['main'],
        protected_paths: ['AGENTS.md', 'docs/**'],
      },
    })
    const bar = project({
      name: 'bar',
      repo: 'acme/bar',
      base: 'release/1',
      approval: {
        mode: 'branch',
        protected_branches: ['release/*'],
        protected_paths: [],
      },
    })
    stubStatus(makeStatus([foo, bar]))
    render(<OpsRuntime {...props} />)
    await screen.findByTestId('runtime-data')
    const fooCard = within(screen.getByRole('article', { name: 'foo' }))
    expect(fooCard.getByText('acme/demo')).toBeVisible()
    expect(fooCard.getByText('按保护规则：受保护路径')).toBeVisible()
    expect(fooCard.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md、docs/**')
    const barCard = within(screen.getByRole('article', { name: 'bar' }))
    expect(barCard.getByText('acme/bar')).toBeVisible()
    expect(barCard.getByText('release/1')).toBeVisible()
    expect(barCard.getByText('按保护规则：目标分支受保护')).toBeVisible()
    expect(barCard.getByTestId('project-rules-branches')).toHaveTextContent('release/*')
  })

  it('shows a queue read failure while keeping the known project rules', async () => {
    stubStatus(makeStatus([project({ name: 'foo', queue_error: true })]))
    render(<OpsRuntime {...props} />)
    await screen.findByTestId('runtime-data')
    const card = within(screen.getByRole('article', { name: 'foo' }))
    expect(card.getByText('自动交付：当前无需人工审批')).toBeVisible()
    expect(card.getByText('合并队列暂不可用')).toBeVisible()
  })

  it('keeps the queue view anchored to the selected project across switches and never shows stale rules', async () => {
    const foo = project({
      name: 'foo',
      repo: 'acme/foo',
      base: 'main',
      approval: {
        mode: 'paths',
        protected_branches: [],
        protected_paths: ['foo-only/**'],
      },
    })
    const bar = project({
      name: 'bar',
      repo: 'acme/bar',
      base: 'develop',
      approval: {
        mode: 'branch',
        protected_branches: ['develop'],
        protected_paths: [],
      },
    })
    stubStatus(makeStatus([foo, bar]))
    const view = render(<OpsRuntime {...props} project="foo" lockedProject />)
    expect(await screen.findByText('foo-only/**')).toBeInTheDocument()
    expect(screen.getByText('acme/foo')).toBeInTheDocument()
    expect(screen.queryByText('develop')).toBeNull()

    view.rerender(<OpsRuntime {...props} project="bar" lockedProject />)
    expect(await screen.findByText('acme/bar')).toBeInTheDocument()
    expect(screen.getAllByText('develop').length).toBeGreaterThan(0)
    expect(screen.queryByText('foo-only/**')).toBeNull()
    expect(screen.queryByText('acme/foo')).toBeNull()

    // A missing project keeps its failure local and does not retain bar's rules.
    view.rerender(<OpsRuntime {...props} project="ghost" lockedProject />)
    expect(await screen.findByRole('alert')).toHaveTextContent('未读取到项目 ghost')
    expect(screen.getByRole('alert')).toHaveTextContent('GET /api/status')
    expect(screen.queryByText('develop')).toBeNull()
    expect(screen.queryByTestId('project-rules')).toBeNull()
  })

  it('keeps the last valid project rules when a locked queue refresh fails and offers retry', async () => {
    const foo = project({
      name: 'foo',
      approval: {
        mode: 'paths',
        protected_branches: [],
        protected_paths: ['foo-only/**'],
      },
    })
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(jsonResponse(makeStatus([foo])))
      .mockRejectedValueOnce(new Error('network down'))
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} project="foo" lockedProject />)
    expect(await screen.findByText('foo-only/**')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '刷新合并队列' }))
    expect(await screen.findByTestId('runtime-error')).toHaveTextContent('运行态读取失败')
    // Issue #1084: a failed refresh keeps the last valid view (including
    // its rules) instead of flashing to empty; the error offers a retry.
    expect(screen.getByText('foo-only/**')).toBeInTheDocument()
    expect(screen.getByTestId('project-rules')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument()
  })
})

describe('Project check evidence settings', () => {
  it('links to the setup guide without running anything', () => {
    const fetchSpy = vi.fn()
    vi.stubGlobal('fetch', fetchSpy)
    render(<ProjectRules project={project()} />)
    expect(screen.getByRole('link', { name: '测试证据接入指南' })).toHaveAttribute(
      'href',
      'https://github.com/ai-daming/clickvibe/blob/dev/docs/project-check-evidence.md',
    )
    expect(fetchSpy).not.toHaveBeenCalled()
  })
})
