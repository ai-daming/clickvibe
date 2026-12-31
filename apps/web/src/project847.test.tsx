import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './App'
import ProjectDeliveryPreview from './components/ProjectDeliveryPreview'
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
  sessionStorage.clear()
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
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item()] })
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
  // #1145: ticket execution lives on the exact (project, issue) standalone
  // ticket work page; App enters it through the shared project+issue link.
  window.history.replaceState(null, '', '/?project=demo&issue=42')
  render(<Workspace />)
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
        comparison: {
          auto: { mode: 'auto', reason: '假设自动（仅试算，试算中清空人工与保护规则）：此候选无需人工审批' },
          rules: { mode: 'paths', reason: '假设按规则（仅试算）：候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'] },
          manual: { mode: 'manual', branch_wide: true, reason: '假设全部人工（仅试算，启用全局人工审批）：所有交付都需人工批准' },
        },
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

  it('compares the three hypothetical modes for the same candidate without refetching', async () => {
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
        comparison: {
          auto: { mode: 'auto', reason: '假设自动（仅试算，试算中清空人工与保护规则）：此候选无需人工审批' },
          rules: { mode: 'paths', reason: '假设按规则（仅试算）：候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'] },
          manual: { mode: 'manual', branch_wide: true, reason: '假设全部人工（仅试算，启用全局人工审批）：所有交付都需人工批准' },
        },
      }),
    )
    const previewArea = within(await screen.findByTestId('project-config')).getByTestId('project-preview')
    const group = within(previewArea).getByTestId('project-preview-modes')
    // Default selection is 按规则 and it is a radio control, not a switch.
    expect(within(previewArea).getByTestId('project-preview-trial-mode')).toHaveTextContent('按规则')
    expect(within(group).getByRole('radio', { name: '全部人工' })).not.toBeChecked()
    await user.click(within(group).getByRole('radio', { name: '全部人工' }))
    expect(within(previewArea).getByTestId('project-preview-trial')).toHaveTextContent('全部人工')
    expect(within(previewArea).getByTestId('project-preview-trial')).toHaveTextContent('所有交付都需人工批准')
    await user.click(within(group).getByRole('radio', { name: '自动' }))
    expect(within(previewArea).getByTestId('project-preview-trial')).toHaveTextContent('自动：')
    // Switching the compared mode is local: still exactly one preview request.
    expect(mock.mock.calls.filter(([path]) => String(path).startsWith('/api/approval/preview'))).toHaveLength(1)
    // The comparison never claims a merge or a saved setting.
    expect(within(previewArea).getByTestId('project-preview-comparison')).toHaveTextContent('不代表合并必然成功')
    expect(within(previewArea).getByTestId('project-preview-scope')).toHaveTextContent('试算结果，不是生效值')
  })

  it('drops an old preview when the candidate changes and never substitutes it', async () => {
    const responses: Record<string, object> = {}
    const mock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/approval/preview')) {
        const url = new URL(path, 'http://test')
        const body = responses[url.searchParams.get('head') ?? '']
        if (!body) throw new Error('unexpected head ' + path)
        // Delay the first answer so it can only arrive after the switch.
        await new Promise((r) => setTimeout(r, 20))
        return jsonResponse(body)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', mock)
    const base = { project: 'demo', target_branch: 'main' }
    responses[HEAD] = { ...base, head: HEAD, base: BASE, mode: 'auto', reason: '项目未设置触发人工审批的规则；此候选无需人工审批' }
    const view = render(
      <ProjectDeliveryPreview project="demo" candidate={approvalItem()} />,
    )
    // Switch to another candidate before the first answer lands.
    const OTHER = 'ffff9999ffff9999'
    responses[OTHER] = {
      ...base, head: OTHER, base: BASE, mode: 'paths',
      reason: '候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'],
      comparison: {
        auto: { mode: 'auto', reason: '假设自动（仅试算，试算中清空人工与保护规则）：此候选无需人工审批' },
        rules: { mode: 'paths', reason: '假设按规则（仅试算）：候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'] },
        manual: { mode: 'manual', branch_wide: true, reason: '假设全部人工（仅试算，启用全局人工审批）：所有交付都需人工批准' },
      },
    }
    view.rerender(
      <ProjectDeliveryPreview
        project="demo"
        candidate={approvalItem({ pr: { id: '656', branch: 'candidate', head: OTHER, base: BASE } })}
      />,
    )
    // The late, stale answer never renders as this candidate's result.
    await screen.findByTestId('project-preview-trial')
    expect(within(screen.getByTestId('project-preview')).getByTestId('project-preview-trial-mode')).toHaveTextContent('按规则')
    expect(within(screen.getByTestId('project-preview')).getByTestId('project-preview-mode')).toHaveTextContent('命中受保护路径')
    expect(screen.queryByText('自动：此候选无需人工审批')).toBeNull()
    const heads = mock.mock.calls
      .filter(([p]) => String(p).startsWith('/api/approval/preview'))
      .map(([p]) => new URL(String(p), 'http://test').searchParams.get('head'))
    expect(heads).toEqual([HEAD, OTHER])
  })

  it('restores the rules page origin after a refresh and returns to the exact issue', async () => {
    const user = userEvent.setup()
    await openDeskAndRules(user, () => approvalItem(), (url) =>
      jsonResponse({
        project: 'demo', target_branch: 'main', head: url.searchParams.get('head'),
        base: url.searchParams.get('base'), mode: 'paths',
        reason: '候选命中受保护路径，需人工批准', protected_paths_hit: ['AGENTS.md'],
      }),
    )
    await screen.findByTestId('project-config')
    // Simulate a browser refresh: a fresh Workspace over the same session.
    cleanup()
    render(<Workspace />)
    const config = await screen.findByTestId('project-config')
    // The rules page and its return origin are restored, never substituted.
    expect(within(config).getByTestId('project-preview')).toBeVisible()
    expect(within(config).getByTestId('config-return-issue')).toBeVisible()
    // The bound share address survives the refresh with the rules page on top.
    expect(window.location.search).toBe('?project=demo&issue=42')
    await user.click(within(config).getByTestId('config-return-issue'))
    expect(await screen.findByTestId('delivery-approval-card')).toHaveTextContent('#42')
    expect(screen.queryByTestId('project-config')).toBeNull()
  })

  it('opens no substitute issue from a stale stored origin', async () => {
    localStorage.setItem('cv-workbench-project', 'demo')
    // The origin lives on the history entry it was saved from (#946 F1).
    window.history.replaceState({ 'cv.config-return': { project: 'demo', issue: '42' } }, '', '/?project=demo&issue=42')
    // The item list keeps #42, but the discussion is gone server-side: the
    // refresh must not open a different issue in its place.
    stubWorkspace(() => approvalItem())
    render(<Workspace />)
    const config = await screen.findByTestId('project-config')
    expect(within(config).getByTestId('config-return-issue')).toBeVisible()
    expect(screen.queryByTestId('delivery-approval-card')).toBeNull()
    window.history.replaceState(null, '', '/?project=demo&issue=42')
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
    // An unverifiable candidate offers no three-mode comparison to mistype as fact.
    expect(within(previewArea).queryByTestId('project-preview-modes')).toBeNull()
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
    // #1145: this test only exercises the config page entry; no ticket
    // focus is needed.
    window.history.replaceState(null, '', '/')
    render(<Workspace />)
    await screen.findByRole('button', { name: '工单列表' })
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
