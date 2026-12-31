import { createElement } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import OpsRules from './components/ops/OpsRules'
import { SYSTEM_PAGES, entryForPage, normalizeEntryPage } from './components/ops/contracts'
import {
  formatModelPreference,
  parseModelsConfig,
  selectDeliveryCandidate,
} from './components/ops/projectManagementModel'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// Issue #1135: the shell is URL-driven; the workspace contract is wave A's
// scope and stubbed here.

// Issue #1088: shell/navigation integration for the dedicated
// 系统与管理 → Runner 探针与路径配置 subview and the project-management tab.
// The RunnerManagement component itself is owned by its own worker; the
// shell contract is that its default export mounts with no required props
// only in that subview.

vi.mock('./components/ops/RunnerManagement', () => ({
  default: () => createElement('div', { 'data-testid': 'runner-management-mounted' }, 'RunnerManagement'),
}))

vi.mock('./components/Workspace', async () => ({ default: (await import('./test/workspaceStub')).default }))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  window.history.replaceState({}, '', '/')
})

const topNav = () => within(screen.getByRole('tablist', { name: '主导航' }))

function stubShellFetch() {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (url.startsWith('/api/status')) return jsonResponse({ projects: [{ name: 'demo', base: 'dev' }] })
      if (url.startsWith('/api/conversations')) return jsonResponse({ conversations: [makeConv()] })
      if (url.startsWith('/api/items/runtime')) {
        return jsonResponse({ projects: [], teams: [], runners: [], channels: {}, audit_preservation: {} })
      }
      if (url.startsWith('/api/items')) return jsonResponse({ items: [] })
      if (url.startsWith('/api/logs')) return jsonResponse({ events: [], complete: true })
      throw new Error('unexpected fetch: ' + url)
    }),
  )
}

describe('system management navigation (#1088)', () => {
  it('owns Runner 探针与路径配置 under 系统与管理 and mounts RunnerManagement there', async () => {
    stubShellFetch()
    const user = userEvent.setup()
    render(<App />)
    expect(entryForPage('runner-config')).toBe('system')
    expect(normalizeEntryPage('runners', 'runner-config')).toBe('runtime')
    expect(SYSTEM_PAGES).toContain('runner-config')

    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    // The existing default view is preserved; no RunnerManagement mounts yet.
    expect(screen.getByRole('tab', { name: '工单总览', selected: true })).toBeTruthy()
    expect(screen.queryByTestId('runner-management-mounted')).toBeNull()

    await user.click(screen.getByRole('tab', { name: 'Runner 探针与路径配置' }))
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    expect(screen.getByTestId('runner-management-mounted')).toBeInTheDocument()
    expect(within(screen.getByRole('main', { name: '运维与观察' })).getAllByText('Runner 探针与路径配置').length)
      .toBeGreaterThan(0)

    // Switching to another entry and back remembers the system entry's page.
    await user.click(topNav().getByRole('tab', { name: '留言板' }))
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    expect(screen.getByTestId('runner-management-mounted')).toBeInTheDocument()
  })

  it('keeps the Runner 与 Team status entry read-only while its shortcut opens the management subview', async () => {
    stubShellFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: 'Runner 与 Team' }))
    const main = screen.getByRole('main', { name: '运维与观察' })
    expect(main.querySelectorAll('input, select, textarea')).toHaveLength(0)
    expect(within(main).getByText('纯只读实时状态：每台 Runner 正在跑哪张单、成员实时活动与探针健康。')).toBeInTheDocument()

    await user.click(screen.getByTestId('runner-config-shortcut'))
    expect(topNav().getByRole('tab', { name: '系统与管理', selected: true })).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    expect(screen.getByTestId('runner-management-mounted')).toBeInTheDocument()
  })

  it('project management links to the fallback model entry through the shell', async () => {
    stubShellFetch()
    const user = userEvent.setup()
    render(<App />)
    await user.click(topNav().getByRole('tab', { name: '系统与管理' }))
    await user.click(screen.getByRole('tab', { name: '项目管理与规则' }))
    const area = await screen.findByTestId('ops-rules')
    await user.selectOptions(within(area).getByLabelText('系统项目筛选'), 'demo')
    const link = await within(area).findByTestId('ops-project-fallback-link')
    await user.click(link)
    expect(screen.getByRole('tab', { name: 'Runner 探针与路径配置', selected: true })).toBeTruthy()
    expect(screen.getByTestId('runner-management-mounted')).toBeInTheDocument()
  })

  it('OpsRules requests the runner-config subview without owning navigation state', async () => {
    const onSubviewChange = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = String(path)
        if (url.startsWith('/api/status')) {
          return jsonResponse({
            projects: [{ name: 'demo', kind: 'github', base: 'main', repo: 'ai-daming/demo', queue: [], approval: { mode: 'auto', protected_branches: [], protected_paths: [] } }],
          })
        }
        if (url.startsWith('/api/models/config')) return jsonResponse({ global: null, projects: {}, runners: {} })
        if (url.startsWith('/api/items')) return jsonResponse({ items: [] })
        throw new Error('unexpected fetch: ' + url)
      }),
    )
    render(
      <OpsRules
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        onSubviewChange={onSubviewChange}
      />,
    )
    await waitFor(() => expect(screen.getByTestId('project-rules')).toBeInTheDocument())
    await screen.findByTestId('ops-project-fallback-link')
    await screen.findByTestId('ops-project-model-value')
    expect(screen.getByTestId('ops-project-model-value')).toHaveTextContent('未单独设置兜底模型')
    screen.getByTestId('ops-project-fallback-link').click()
    expect(onSubviewChange).toHaveBeenCalledWith('runner-config')
  })
})

describe('project management model helpers (#1088)', () => {
  it('parses model tiers truthfully and rejects malformed entries', () => {
    const parsed = parseModelsConfig({
      global: { cli: 'codex', model: 'gpt-x' },
      projects: {
        demo: { cli: 'claude', model: 'claude-x', effort: 'high' },
        partial: { cli: 'pi' },
        broken: { cli: 42 },
        absent: null,
      },
    })
    expect(parsed).not.toBeNull()
    expect(formatModelPreference(parsed!.global)).toBe('codex → gpt-x')
    expect(formatModelPreference(parsed!.projects.demo)).toBe('claude → claude-x · effort high')
    expect(parsed!.projects.absent).toBeUndefined()
    expect(formatModelPreference(parsed!.projects.partial)).toBe('pi → （继承模型）')
    expect(parsed!.malformed).toContain('项目 broken')
    expect(parseModelsConfig({ projects: [] })).toBeNull()
    expect(parseModelsConfig('bad')).toBeNull()
  })

  it('selects a live candidate and excludes outcome and pre-enrollment rows', () => {
    const pre = makeItem({
      issue: { id: '1', title: 'pre', body: '' },
      status: 'approval',
      pre_enrollment: true,
      pr: { id: '1', branch: 'b', head: 'head1', base: 'base' },
    })
    const delivered = makeItem({
      issue: { id: '2', title: 'done', body: '' },
      status: 'running',
      outcome: 'delivered',
      pr: { id: '2', branch: 'b', head: 'head2', base: 'base' },
    })
    const plain = makeItem({
      issue: { id: '3', title: 'plain', body: '' },
      status: 'running',
      pr: { id: '3', branch: 'b', head: 'head3', base: 'base' },
    })
    const approval = makeItem({
      issue: { id: '4', title: 'approval', body: '' },
      status: 'approval',
      pr: { id: '4', branch: 'b', head: 'head4', base: 'base' },
    })
    expect(selectDeliveryCandidate([pre, delivered, plain, approval])?.issue.id).toBe('4')
    expect(selectDeliveryCandidate([pre, delivered])).toBeUndefined()
  })
})
