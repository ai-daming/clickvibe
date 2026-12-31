import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ConvView } from './api/types'

// Issue #946/#1135: the workbench address is the single authority for the
// console's position. A shared link (/projects/X/issues/Y, /projects/X/chats/C,
// /projects/X/<page>) opens that exact resource, a refresh re-lands on it,
// back/forward revisit previous targets, restricted or unknown targets keep
// the URL and show a diagnosable, retryable state, and transient UI state
// never enters the URL. Conversation and issue addresses stay separated:
// an explicit issue link is never rewritten into a chat address.

function makeConvs(): ConvView[] {
  return [
    makeConv({ id: 'c1', project: 'demo', issue_id: '42', updated_at: '2025-01-02T00:00:00Z' }),
    makeConv({ id: 'c2', project: 'demo', issue_id: '43', updated_at: '2025-01-03T00:00:00Z' }),
  ]
}

function stubApi(options: { projects?: string[]; conversations?: ConvView[]; discussion?: (project: string, issue: string) => Response } = {}) {
  const convs = options.conversations ?? makeConvs()
  vi.stubGlobal(
    'fetch',
    vi.fn(async (raw: string | URL) => {
      const u = new URL(String(raw), 'http://localhost')
      const path = u.pathname
      if (path === '/api/projects') {
        return jsonResponse({ projects: options.projects ?? ['demo'], model_enabled: true })
      }
      if (path === '/api/status') return jsonResponse({ projects: [] })
      if (path === '/api/conversations') return jsonResponse({ conversations: convs })
      if (path.startsWith('/api/conversations/')) {
        const id = decodeURIComponent(path.slice('/api/conversations/'.length))
        const c = convs.find((entry) => entry.id === id)
        if (!c) return jsonResponse({ error: 'not found' }, 404)
        return jsonResponse(c)
      }
      if (path === '/api/items') {
        const project = u.searchParams.get('project') ?? ''
        return jsonResponse({
          items: convs
            .filter((c) => c.project === project && c.issue_id)
            .map((c) => makeItem({ project, issue: { id: c.issue_id!, title: `工单 ${c.issue_id}`, body: '' } })),
        })
      }
      if (path === '/api/issues/discussion') {
        const res = options.discussion?.(u.searchParams.get('project') ?? '', u.searchParams.get('issue') ?? '')
        if (res) return res
        return jsonResponse({
          project: u.searchParams.get('project'),
          issue_id: u.searchParams.get('issue'),
          id: `issue:${u.searchParams.get('project')}#${u.searchParams.get('issue')}`,
          kind: 'development',
          messages: [],
          item: makeItem({ project: u.searchParams.get('project')!, issue: { id: u.searchParams.get('issue')!, title: '工单讨论', body: '' } }),
        })
      }
      throw new Error('unexpected fetch: ' + String(raw))
    }),
  )
}

function openAt(address: string) {
  // A jsdom "reload" is a fresh mount at the same address; the history
  // entry travels with it.
  window.history.replaceState(window.history.state, '', address)
  return render(<App />)
}

const address = () => window.location.pathname + window.location.search

const side = () => within(screen.getByRole('complementary', { name: '会话列表' }))

async function expectSide() {
  await screen.findByRole('complementary', { name: '会话列表' })
  return side()
}

async function expectCurrentIssue(issue: string) {
  const scope = await expectSide()
  const button = await scope.findByRole('button', { name: new RegExp(`#${issue}`) })
  // The highlight is applied by the focus effect right after the row
  // renders; wait for it instead of racing the intermediate render.
  await waitFor(() => expect(button).toHaveAttribute('aria-current', 'true'))
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  window.localStorage.clear()
  window.history.replaceState(null, '', '/')
})

describe('workbench share links (#946/#1135 route contract)', () => {
  it('lands the root through replace and keeps the original root entry on back', async () => {
    stubApi()
    const user = userEvent.setup()
    // Seed the history so a genuine root entry exists under the address
    // the landing will replace (jsdom starts with a single entry).
    window.history.replaceState(null, '', '/projects/demo')
    window.history.pushState(null, '', '/')
    const seeded = window.history.length
    openAt('/')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    // The landing is a replace, not a push: the shared jsdom history keeps
    // earlier entries in a file run, so the landing must not add one.
    expect(address()).toBe('/projects/demo')
    const landed = window.history.length
    expect(landed).toBe(seeded)

    await user.click((await expectSide()).getByRole('button', { name: /#42/ }))
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/chats/c1')
    // The selection is a real push: exactly one new entry over the landing.
    expect(window.history.length).toBe(landed + 1)

    // Back to the project page, then to the original root address: the
    // desk resets, and no project-only address is pushed over the
    // popped root.
    window.history.back()
    await waitFor(() => expect(address()).toBe('/projects/demo'))
    window.history.back()
    // The entry under the landing is the seeded pre-root project address:
    // the landing replaced the root entry in place instead of pushing.
    await waitFor(() => expect(address()).toBe('/projects/demo'))
    // The pops consumed exactly the landing push; no duplicate entries.
    expect(window.history.length).toBe(landed + 1)
    expect(
      within(screen.getByRole('complementary', { name: '会话列表' })).queryByRole('button', { name: /#42/ }),
    ).not.toHaveAttribute('aria-current', 'true')

    // Forward revisits the project page, then the conversation — the
    // forward history survived the root popstate.
    window.history.forward()
    await waitFor(() => expect(address()).toBe('/projects/demo'))
    window.history.forward()
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/chats/c1')
  })

  it('opens a bound issue directly, keeps the issue address, and re-lands on refresh', async () => {
    stubApi()
    const fresh = window.history.length
    const { unmount } = openAt('/projects/demo/issues/42')
    await expectCurrentIssue('42')
    // The conversation and issue addresses stay separated: the explicit
    // issue link is never rewritten into the conversation's chat address.
    expect(address()).toBe('/projects/demo/issues/42')
    // The address never gained extra pushes for the same target.
    expect(window.history.length).toBe(fresh)

    // Refresh: a fresh mount at the same address lands on the same issue.
    unmount()
    stubApi()
    openAt('/projects/demo/issues/42')
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/issues/42')
  })

  it('opens an issue without a conversation through the discussion entry', async () => {
    stubApi({ conversations: [makeConv({ id: 'c1', project: 'demo', issue_id: '42' })] })
    openAt('/projects/demo/issues/77')
    // The dev-mode desk opens for the requested issue (heading names it).
    await screen.findByText('#77')
    expect(address()).toBe('/projects/demo/issues/77')
  })

  it('keeps a link to an unknown project and shows a diagnosable, retryable state', async () => {
    stubApi()
    openAt('/projects/ghost/issues/42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('原项目已不可用')
    // The address still names the exact requested resource — no silent
    // switch to another project.
    expect(address()).toBe('/projects/ghost/issues/42')
    // The diagnostic is retryable: the 重试 entry re-attempts the same
    // link without rewriting it.
    expect(screen.getByRole('button', { name: '重试' })).toBeVisible()
  })

  it('keeps a link to an unknown issue and reports the failure with a retry', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'not found' }, 404) })
    openAt('/projects/demo/issues/999')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #999）')
    expect(address()).toBe('/projects/demo/issues/999')
    expect(screen.getByRole('button', { name: '重试读取' })).toBeVisible()
  })

  it('reports an unauthorized (401) issue link without bypassing auth', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'unauthorized' }, 401) })
    openAt('/projects/demo/issues/42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('登录状态已失效')
    expect(address()).toBe('/projects/demo/issues/42')
  })

  it('reports a forbidden (403) issue link with the denial reason', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'forbidden' }, 403) })
    openAt('/projects/demo/issues/42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('没有执行此操作的权限')
    expect(address()).toBe('/projects/demo/issues/42')
  })

  it('surfaces a denied detail read for a bound-conversation issue link', async () => {
    // The link names a conversation that exists, but the issue-side detail
    // read is denied: the visible state names the exact failure and the
    // link still names the requested resource.
    stubApi({ discussion: () => jsonResponse({ error: 'forbidden' }, 403) })
    openAt('/projects/demo/issues/42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('没有执行此操作的权限')
    expect(address()).toBe('/projects/demo/issues/42')
    expect(screen.getByRole('button', { name: '重试读取' })).toBeVisible()
  })

  it('opens a chat link directly on its conversation', async () => {
    stubApi()
    const fresh = window.history.length
    openAt('/projects/demo/chats/c2')
    await expectCurrentIssue('43')
    expect(address()).toBe('/projects/demo/chats/c2')
    expect(window.history.length).toBe(fresh)
  })

  it('pushes an address per selection and drops the identity when the project changes', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: makeConvs() })
    const user = userEvent.setup()
    openAt('/projects/demo')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    expect(address()).toBe('/projects/demo')

    await user.click((await expectSide()).getByRole('button', { name: /#43/ }))
    await expectCurrentIssue('43')
    expect(address()).toBe('/projects/demo/chats/c2')

    // Collapsing the sidebar is transient shell state: never in the URL.
    await user.click(screen.getByRole('button', { name: '收起侧栏' }))
    expect(address()).toBe('/projects/demo/chats/c2')

    await user.selectOptions(screen.getByRole('combobox', { name: '选择项目' }), 'beta')
    await (await expectSide()).findByRole('button', { name: '新建需求' })
    expect(address()).toBe('/projects/beta')
  })

  it('revisits the previous conversation on browser back and forward', async () => {
    stubApi()
    const user = userEvent.setup()
    openAt('/projects/demo')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    await user.click((await expectSide()).getByRole('button', { name: /#42/ }))
    await expectCurrentIssue('42')
    await user.click((await expectSide()).getByRole('button', { name: /#43/ }))
    await expectCurrentIssue('43')

    window.history.back()
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/chats/c1')

    window.history.forward()
    await expectCurrentIssue('43')
    expect(address()).toBe('/projects/demo/chats/c2')
  })

  it('re-applies an issue address on back after the desk moved away', async () => {
    stubApi()
    openAt('/projects/demo/issues/42')
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/issues/42')

    // Leave for the project home, then history back onto the issue
    // address: it re-applies against the now-empty desk.
    await userEvent.setup().click(screen.getByRole('button', { name: '新建需求' }))
    await waitFor(() => expect(address()).toBe('/projects/demo'))
    await expectSide().then((s) => s.findByRole('button', { name: '新建需求' }))

    window.history.back()
    await expectCurrentIssue('42')
    expect(address()).toBe('/projects/demo/issues/42')

    // End at the top of the stack so later tests' pushState appends again
    // (jsdom truncates forward entries from a mid-stack position).
    window.history.forward()
    await waitFor(() => expect(address()).toBe('/projects/demo'))
  })

  it('lands a non-default project link on that project and keeps it on refresh', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    const { unmount } = openAt('/projects/beta')
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(address()).toBe('/projects/beta')

    // Refresh: a fresh mount at the same address stays on the same project.
    unmount()
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    openAt('/projects/beta')
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(address()).toBe('/projects/beta')
  })

  it('falls back to the first directory project from the root when the remembered project is gone', async () => {
    // The remembered selection is not an address: the root lands on the
    // first current project instead of demanding an explicit choice.
    window.localStorage.setItem('cv-workbench-project', 'gone')
    stubApi({ projects: ['demo'], conversations: [] })
    openAt('/')
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('demo'))
    expect(screen.queryByRole('alert')).toBeNull()
    expect(address()).toBe('/projects/demo')
  })

  it('keeps an unrecognizable address and renders a diagnostic instead of rewriting it', async () => {
    stubApi()
    openAt('/projects/demo/unknown')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('地址无法识别')
    expect(alert).toHaveTextContent('/projects/demo/unknown')
    expect(address()).toBe('/projects/demo/unknown')
  })

  it('revisits the previous project on back and forward across projects', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    const user = userEvent.setup()
    openAt('/projects/demo')
    await (await expectSide()).findByRole('button', { name: '新建需求' })
    expect(address()).toBe('/projects/demo')

    await user.selectOptions(screen.getByRole('combobox', { name: '选择项目' }), 'beta')
    expect(address()).toBe('/projects/beta')

    window.history.back()
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('demo'))
    expect(address()).toBe('/projects/demo')

    window.history.forward()
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(address()).toBe('/projects/beta')
  })

  it('drives the issues list/graph view and the project pages through real addresses', async () => {
    stubApi()
    const user = userEvent.setup()
    openAt('/projects/demo/issues?view=graph')
    await screen.findByRole('tab', { name: '依赖图' })
    expect(screen.getByRole('tab', { name: '依赖图' })).toHaveAttribute('aria-selected', 'true')
    expect(address()).toBe('/projects/demo/issues?view=graph')

    // Switching the view is a real address movement.
    await user.click(screen.getByRole('tab', { name: '工单列表' }))
    await waitFor(() => expect(address()).toBe('/projects/demo/issues'))
    expect(screen.getByRole('tab', { name: '工单列表' })).toHaveAttribute('aria-selected', 'true')

    // The observation pages carry their own addresses.
    await user.click(screen.getByRole('button', { name: '项目配置' }))
    await screen.findByTestId('project-config')
    expect(address()).toBe('/projects/demo/config')
    await user.click(screen.getByRole('button', { name: '执行日志' }))
    expect(address()).toBe('/projects/demo/logs')
  })
})
