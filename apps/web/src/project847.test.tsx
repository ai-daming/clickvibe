import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { Item } from './api/types'

// #847 delivery-rule preview and rules entry coverage, driven through the
// real workbench flow:
// - the approval card leads to the correct project's rules page and 返回工单
//   returns to the exact issue;
// - the effective rule and the candidate trial stay separate: the preview is
//   labelled a trial, binds to the candidate on screen, and an unknown or
//   failed preview never reads as automatic delivery;
// - without a verifiable candidate only known facts, the limitation and the
//   existing management entry show; there is no write switch and no preview
//   request ever writes.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
})

const HEAD = 'abcd1234abcd1234'
const BASE = 'base9988base9988'

function approvalItem(patch: Partial<Item> = {}): Item {
  return makeItem({
    ...patch,
    project: 'demo',
    issue: patch.issue ?? { id: '42', title: '登录页记住我', body: '' },
    status: 'approval',
    pr: { id: '656', branch: 'candidate', head: HEAD, base: BASE, ...patch.pr },
    approval: { reason: '候选命中受保护路径，需要人工审批', head: HEAD, base: BASE, ...patch.approval },
  })
}

function stubWorkspace(item: () => Item, preview?: (url: URL) => Response) {
  const conv = makeConv({ id: 'c1', issue_id: '42' })
  const mock = vi.fn(async (path: string) => {
    if (path.endsWith('/api/status')) {
      return jsonResponse({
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
      })
    }
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
    if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [item()] })
    if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
    if (path.startsWith('/api/issues/discussion')) {
      return jsonResponse({ ...conv, issue_id: '42', messages: [], item: item() })
    }
    if (path.startsWith('/api/logs/collaboration')) {
      return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
    }
    if (path.startsWith('/api/approval/preview')) {
      if (!preview) throw new Error('unexpected preview fetch: ' + path)
      return preview(new URL(path, 'http://test'))
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', mock)
  return mock
}

async function openDeskAndRules(user: ReturnType<typeof userEvent.setup>, item: () => Item, preview?: (url: URL) => Response) {
  const mock = stubWorkspace(item, preview)
  render(<Workspace />)
  await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
  const entry = await screen.findByTestId('open-project-rules')
  await user.click(entry)
  return mock
}

describe('#847 project rules entry, trial preview and documented save limit', () => {
  it('keeps the rules entry, preview and return behavior on a narrow screen', async () => {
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
    const user = userEvent.setup()
    await openDeskAndRules(user, () => approvalItem(), (url) =>
      jsonResponse({
        project: 'demo', target_branch: 'main', head: url.searchParams.get('head'),
        base: url.searchParams.get('base'), mode: 'auto', reason: '项目未设置触发人工审批的规则；此候选无需人工审批',
      }),
    )
    const config = await screen.findByTestId('project-config')
    expect(within(config).getByTestId('project-rules')).toBeVisible()
    const previewArea = within(config).getByTestId('project-preview')
    expect(within(previewArea).getByTestId('project-preview-mode')).toBeVisible()
    expect(within(config).getByTestId('config-return-issue')).toBeVisible()
  })

  it('shows the effective rule, a trial-only preview bound to the candidate, and the management limit', async () => {
    const user = userEvent.setup()
    const mock = await openDeskAndRules(user, () => approvalItem(), (url) =>
      jsonResponse({
        project: 'demo',
        target_branch: 'main',
        head: url.searchParams.get('head'),
        base: url.searchParams.get('base'),
        mode: 'paths',
        reason: '候选命中受保护路径，需人工批准',
        protected_paths_hit: ['AGENTS.md'],
      }),
    )
    const config = await screen.findByTestId('project-config')
    // Effective rule stays the authoritative section, preview stays separate.
    expect(within(config).getByTestId('project-rules')).toHaveTextContent('生效规则')
    const previewArea = within(config).getByTestId('project-preview')
    expect(within(previewArea).getByTestId('project-preview-scope')).toHaveTextContent('试算结果，不是生效值')
    expect(within(previewArea).getByTestId('project-preview-mode')).toHaveTextContent('按规则：命中受保护路径')
    expect(within(previewArea).getByTestId('project-preview-result')).toHaveTextContent('AGENTS.md')
    expect(within(previewArea).getByTestId('project-preview-result')).toHaveTextContent('不写配置')
    // The preview request carried the candidate on screen and never writes.
    const previewCalls = mock.mock.calls.filter(([path]) => String(path).startsWith('/api/approval/preview'))
    expect(previewCalls).toHaveLength(1)
    const url = new URL(String(previewCalls[0][0]), 'http://test')
    expect(url.searchParams.get('project')).toBe('demo')
    expect(url.searchParams.get('head')).toBe(HEAD)
    expect(url.searchParams.get('base')).toBe(BASE)
    // The documented save limitation and the existing management entry.
    expect(within(config).getByTestId('project-preview-limit')).toHaveTextContent('server.json')
    expect(within(config).getByTestId('project-preview-limit')).toHaveTextContent('重启 Server')
    expect(within(config).queryByRole('switch')).toBeNull()
    expect(within(config).queryByRole('button', { name: /保存/ })).toBeNull()
  })

  it('returns from the rules page to the exact issue', async () => {
    const user = userEvent.setup()
    await openDeskAndRules(user, () => approvalItem(), (url) =>
      jsonResponse({
        project: 'demo', target_branch: 'main', head: url.searchParams.get('head'),
        base: url.searchParams.get('base'), mode: 'paths',
        reason: '候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'],
      }),
    )
    await screen.findByTestId('project-config')
    await user.click(await screen.findByTestId('config-return-issue'))
    // Back on the desk: the approval card for #42 is visible again.
    expect(await screen.findByTestId('delivery-approval-card')).toHaveTextContent('#42')
    expect(screen.queryByTestId('project-config')).toBeNull()
  })

  it('shows an unknown or failed preview without ever claiming automatic delivery', async () => {
    const user = userEvent.setup()
    await openDeskAndRules(user, () => approvalItem(), () =>
      jsonResponse({
        project: 'demo', target_branch: 'main', head: HEAD, base: BASE,
        mode: 'unknown', error: '候选无法核实（基线关系或提交读取失败）：git diff exited with status 128',
      }),
    )
    const previewArea = within(await screen.findByTestId('project-config')).getByTestId('project-preview')
    expect(within(previewArea).getByTestId('project-preview-mode')).toHaveTextContent('无法试算')
    expect(within(previewArea).getByTestId('project-preview-unknown')).toHaveTextContent('不推断为自动合并')
  })

  it('keeps only known facts, the limitation and no auto claim when the preview read fails', async () => {
    const user = userEvent.setup()
    await openDeskAndRules(user, () => approvalItem(), () =>
      new Response('{"error":"boom"}', { status: 503, headers: { 'Content-Type': 'application/json' } }),
    )
    const previewArea = within(await screen.findByTestId('project-config')).getByTestId('project-preview')
    expect(within(previewArea).getByTestId('project-preview-error')).toHaveTextContent('试算读取失败')
    expect(within(previewArea).queryByText(/自动：/)).toBeNull()
  })

  it('renders the empty state without a verifiable candidate and still no write entry', async () => {
    const user = userEvent.setup()
    stubWorkspace(() => approvalItem({ pr: { id: '', branch: '', head: '', base: '' } }))
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /#42 登录页记住我/ }))
    // No candidate head means no rules entry on the approval card; the nav
    // still reaches the config page.
    expect(screen.queryByTestId('open-project-rules')).toBeNull()
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    const config = await screen.findByTestId('project-config')
    const previewArea = within(config).getByTestId('project-preview')
    expect(within(previewArea).getByTestId('project-preview-empty')).toHaveTextContent('当前没有可试算的候选')
    expect(within(config).getByTestId('project-preview-limit')).toHaveTextContent('server.json')
  })
})
