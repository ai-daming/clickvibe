import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ConvView } from './api/types'

// Issue #946: the workbench address carries the selected project and the
// displayed issue as query parameters on the existing root path
// (/?project=X, /?project=X&issue=Y). A shared link opens that exact
// resource, a refresh re-lands on it, back/forward revisit previous
// targets, restricted or unknown targets keep the URL and show a
// diagnosable error, and transient UI state never enters the URL.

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

function openAt(search: string) {
  // A jsdom "reload" is a fresh mount at the same address; the history
  // entry (including its state marker) travels with it.
  window.history.replaceState(window.history.state, '', search)
  return render(<App />)
}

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
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  window.localStorage.clear()
  window.history.replaceState(null, '', '')
})

describe('workbench share links (#946)', () => {
  it('opens a bound issue directly and keeps the address on a re-render (refresh)', async () => {
    stubApi()
    const { unmount } = openAt('/?project=demo&issue=42')
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')
    // The address never gained extra pushes for the same target.
    expect(window.history.length).toBe(1)

    // Refresh: a fresh mount at the same address lands on the same issue.
    unmount()
    stubApi()
    openAt('/?project=demo&issue=42')
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('opens an issue without a conversation through the discussion entry', async () => {
    stubApi({ conversations: [makeConv({ id: 'c1', project: 'demo', issue_id: '42' })] })
    openAt('/?project=demo&issue=77')
    // The dev-mode desk opens for the requested issue (heading names it).
    await screen.findByText('#77')
    expect(window.location.search).toBe('?project=demo&issue=77')
  })

  it('keeps a link to an unknown project and shows a diagnosable state', async () => {
    stubApi()
    openAt('/?project=ghost&issue=42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('原项目已不可用')
    // The address still names the exact requested resource — no silent
    // switch to another project.
    expect(window.location.search).toBe('?project=ghost&issue=42')
  })

  it('keeps a link to an unknown issue and reports the failure', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'not found' }, 404) })
    openAt('/?project=demo&issue=999')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #999）')
    expect(window.location.search).toBe('?project=demo&issue=999')
  })

  it('reports an unauthorized (401) issue link without bypassing auth', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'unauthorized' }, 401) })
    openAt('/?project=demo&issue=42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('登录状态已失效')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('reports a forbidden (403) issue link with the denial reason', async () => {
    stubApi({ discussion: () => jsonResponse({ error: 'forbidden' }, 403) })
    openAt('/?project=demo&issue=42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('没有执行此操作的权限')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('surfaces a denied detail read for a bound-conversation issue link', async () => {
    // The link names a conversation that exists, but the issue-side detail
    // read is denied: the visible state names the exact failure and the
    // link still names the requested resource.
    stubApi({ discussion: () => jsonResponse({ error: 'forbidden' }, 403) })
    openAt('/?project=demo&issue=42')
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('读取工单讨论失败（demo #42）')
    expect(alert).toHaveTextContent('没有执行此操作的权限')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('pushes an address per selection and drops the issue when the project changes', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: makeConvs() })
    const user = userEvent.setup()
    openAt('/')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    expect(window.location.search).toBe('?project=demo')

    await user.click((await expectSide()).getByRole('button', { name: /#43/ }))
    await expectCurrentIssue('43')
    expect(window.location.search).toBe('?project=demo&issue=43')

    await user.click(screen.getByRole('button', { name: '收起侧栏' }))
    expect(window.location.search).toBe('?project=demo&issue=43')

    await user.selectOptions(screen.getByRole('combobox', { name: '选择项目' }), 'beta')
    await (await expectSide()).findByRole('button', { name: '新建需求' })
    expect(window.location.search).toBe('?project=beta')
    expect(window.location.search).not.toContain('issue=')
  })

  it('revisits the previous issue on browser back', async () => {
    stubApi()
    const user = userEvent.setup()
    openAt('/')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    await user.click((await expectSide()).getByRole('button', { name: /#42/ }))
    await expectCurrentIssue('42')
    await user.click((await expectSide()).getByRole('button', { name: /#43/ }))
    await expectCurrentIssue('43')

    window.history.back()
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('returns from an issue to the same project page on back and re-enters on forward', async () => {
    stubApi()
    openAt('/?project=demo&issue=42')
    await expectCurrentIssue('42')

    window.history.back()
    // The desk lands on the project page: the previous issue is deselected.
    await waitFor(() =>
      expect(within(screen.getByRole('complementary', { name: '会话列表' })).getByRole('button', { name: /#42/ }))
        .not.toHaveAttribute('aria-current', 'true'))
    expect(window.location.search).toBe('?project=demo')
    // The cleared selection must not overwrite the popped address again.
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    expect(window.location.search).toBe('?project=demo')

    // Forward re-enters the issue through the shared link contract.
    window.history.forward()
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('revisits the previous project on back and forward across projects', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    const user = userEvent.setup()
    openAt('/')
    await (await expectSide()).findByRole('button', { name: '新建需求' })
    expect(window.location.search).toBe('?project=demo')

    await user.selectOptions(screen.getByRole('combobox', { name: '选择项目' }), 'beta')
    expect(window.location.search).toBe('?project=beta')

    window.history.back()
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('demo'))
    expect(window.location.search).toBe('?project=demo')

    window.history.forward()
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(window.location.search).toBe('?project=beta')
  })

  it('lands a non-default project link on that project and keeps it on refresh', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    const { unmount } = openAt('/?project=beta')
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(window.location.search).toBe('?project=beta')

    // Refresh: a fresh mount at the same address stays on the same project.
    unmount()
    stubApi({ projects: ['demo', 'beta'], conversations: [] })
    openAt('/?project=beta')
    await waitFor(() => expect(screen.getByRole('combobox', { name: '选择项目' })).toHaveValue('beta'))
    expect(window.location.search).toBe('?project=beta')
  })

  // The rules-page origin (#847 return location) lives in the current
  // history entry's state: only a genuine reload of, or history return
  // to, that entry restores the rules page. (jsdom has no Navigation
  // Timing, so the marker alone decides — the Chromium run covers the
  // navigate/reload/back_forward distinction.)
  const savedOrigin = (project = 'demo', issue = '42') =>
    window.history.replaceState({ 'cv.config-return': { project, issue } }, '', window.location.href)

  it('honors an explicit project link when the tab has a saved rules origin', async () => {
    stubApi()
    savedOrigin()
    openAt('/?project=demo')
    await expectSide()
    // The explicit project address is kept: it is never rewritten into the
    // origin's bound issue address, and the rules page never shows.
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    expect(window.location.search).toBe('?project=demo')
    expect(screen.queryByTestId('project-config')).toBeNull()
  })

  it('restores the rules page only on a refresh of its own bound address', async () => {
    stubApi()
    savedOrigin()
    openAt('/?project=demo&issue=42')
    await screen.findByTestId('project-config')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('goes back from the restored rules page to the project and forward onto the origin entry', async () => {
    stubApi()
    const user = userEvent.setup()
    openAt('/?project=demo')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    expect(window.location.search).toBe('?project=demo')
    await user.click((await expectSide()).getByRole('button', { name: /#42/ }))
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')

    // The user opens the rules page from the issue; the origin binds to
    // the shared address entry. A refresh re-lands on the rules page.
    cleanup()
    stubApi()
    savedOrigin()
    openAt('/?project=demo&issue=42')
    await screen.findByTestId('project-config')
    expect(window.location.search).toBe('?project=demo&issue=42')

    // Back is real navigation: the project page, not the rules page.
    window.history.back()
    await waitFor(() => expect(screen.queryByTestId('project-config')).toBeNull())
    expect(window.location.search).toBe('?project=demo')
    await waitFor(() =>
      expect(within(screen.getByRole('complementary', { name: '会话列表' })).getByRole('button', { name: /#42/ }))
        .not.toHaveAttribute('aria-current', 'true'))

    // Forward re-enters the origin entry itself: the rules page comes
    // back on its own address — the entry, not a tab-level marker.
    window.history.forward()
    await screen.findByTestId('project-config')
    expect(window.location.search).toBe('?project=demo&issue=42')

    // 返回工单 (exercised by the #847 suite) cleared the origin on the
    // entry: a later fresh open of the address stays on the issue page.
    cleanup()
    stubApi()
    window.history.replaceState(null, '', '/?project=demo&issue=42')
    openAt('/?project=demo&issue=42')
    await expectCurrentIssue('42')
    expect(screen.queryByTestId('project-config')).toBeNull()
  })

  it('keeps the original root entry on back and its forward history on forward', async () => {
    stubApi()
    const user = userEvent.setup()
    openAt('/')
    await (await expectSide()).findByRole('button', { name: /#42/ })
    expect(window.location.search).toBe('?project=demo')
    await user.click((await expectSide()).getByRole('button', { name: /#42/ }))
    await expectCurrentIssue('42')
    const atIssue = window.history.length

    // Back to the project page, then to the original root address: the
    // desk resets, and no project-only address is pushed over the
    // popped /.
    window.history.back()
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    window.history.back()
    await waitFor(() => expect(window.location.search).toBe(''))
    await waitFor(() => expect(window.location.search).toBe(''))
    expect(window.location.search).toBe('')
    expect(window.history.length).toBe(atIssue)
    expect(
      within(screen.getByRole('complementary', { name: '会话列表' })).queryByRole('button', { name: /#42/ }),
    ).not.toHaveAttribute('aria-current', 'true')

    // Forward revisits the project page, then the issue — the forward
    // history survived the root popstate.
    window.history.forward()
    await waitFor(() => expect(window.location.search).toBe('?project=demo'))
    expect(window.location.search).toBe('?project=demo')

    window.history.forward()
    await expectCurrentIssue('42')
    expect(window.location.search).toBe('?project=demo&issue=42')
  })

  it('an old saved origin never revives for explicit links to other projects or issues', async () => {
    stubApi({ projects: ['demo', 'beta'], conversations: [makeConv({ id: 'c9', project: 'beta', issue_id: '7' })] })
    savedOrigin('demo', '42')
    openAt('/?project=beta&issue=7')
    await expectCurrentIssue('7')
    expect(window.location.search).toBe('?project=beta&issue=7')
    expect(screen.queryByTestId('project-config')).toBeNull()

    // The stale origin is gone: a refresh of the other project's link stays
    // on that issue and never brings the rules page back.
    cleanup()
    stubApi({ projects: ['demo', 'beta'], conversations: [makeConv({ id: 'c9', project: 'beta', issue_id: '7' })] })
    openAt('/?project=beta&issue=7')
    await expectCurrentIssue('7')
    expect(screen.queryByTestId('project-config')).toBeNull()
  })
})
