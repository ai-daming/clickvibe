import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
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
  window.history.replaceState(null, '', search)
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
  await expect(button).toHaveAttribute('aria-current', 'true')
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
})
