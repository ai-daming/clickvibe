import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ProjectStatusView } from './api/types'

// Issue #846 App-layer round trip: a project merge queue opens its source
// issue through the existing onOpenIssue(project, issue) contract, and the
// existing 合并队列 project navigation entry returns to that same queue.
// Two projects share issue #101, so each jump must stay on the project it
// was clicked in — whether the issue has a linked conversation or opens the
// direct issue discussion — and returning must never mix the two queues.

const iso = (offsetSeconds: number) =>
  new Date(Date.UTC(2025, 0, 1, 0, 0, offsetSeconds)).toISOString()

function projectStatus(name: string, queue: ProjectStatusView['queue']): ProjectStatusView {
  return { name, kind: 'github', base: 'main', manual: true, require_spec: false, queue }
}

const alphaProject = projectStatus('alpha', [
  { issue: '101', stage: 'verify', drifts: 0, note: '队列重验中' },
  {
    issue: '102',
    stage: 'verify',
    drifts: 0,
    note: '等待托管 CI',
    wait: { kind: 'checks', fault: false, count: 2, next: iso(60) },
  },
])
const betaProject = projectStatus('beta', [
  {
    issue: '101',
    stage: 'publish',
    drifts: 1,
    note: '外部故障退避',
    wait: { kind: 'merge', fault: true, count: 1, next: iso(120), reason: 'HTTP 429' },
  },
])

const alphaConversation = makeConv({
  id: 'alpha-101',
  project: 'alpha',
  issue_id: '101',
})
const alphaItem = makeItem({
  project: 'alpha',
  issue: { id: '101', title: 'alpha 合并候选', body: '' },
  status: 'running',
})

function discussionItem(project: string, issue: string) {
  return makeItem({
    project,
    issue: { id: issue, title: `工单 ${project} #${issue}`, body: '' },
    status: 'running',
  })
}

function setup() {
  const calls: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const path = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url
      calls.push(path)
      const url = new URL(path, 'http://localhost')
      const base = url.pathname
      if (base === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], version: 'v1' })
      if (base === '/api/status') {
        return jsonResponse({
          runners: [],
          teams: [],
          channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled' } },
          projects: [alphaProject, betaProject],
        })
      }
      if (base === '/api/conversations') return jsonResponse({ conversations: [alphaConversation] })
      if (base === `/api/conversations/${alphaConversation.id}`) return jsonResponse(alphaConversation)
      if (base === '/api/items') {
        const project = url.searchParams.get('project')
        return jsonResponse({ items: project === 'alpha' ? [alphaItem] : [] })
      }
      if (base === '/api/issues/discussion') {
        const project = url.searchParams.get('project') ?? ''
        const issue = url.searchParams.get('issue') ?? ''
        return jsonResponse({ messages: [], item: discussionItem(project, issue) })
      }
      throw new Error('unexpected fetch: ' + path)
    }),
  )
  return { calls }
}

async function openProjectQueue(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByRole('button', { name: '合并队列' }))
  return screen.findAllByTestId('runtime-queue-row')
}

const discussionCalls = (calls: string[]) =>
  calls.filter((path) => path.startsWith('/api/issues/discussion?'))

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
})

describe('V4 merge queue to issue round trip (#846)', () => {
  it('opens a queued issue of the current project and returns to the same queue in server order', async () => {
    const { calls } = setup()
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')

    let rows = await openProjectQueue(user)
    expect(rows.map((row) => [row.getAttribute('data-project'), row.getAttribute('data-issue')])).toEqual([
      ['alpha', '101'],
      ['alpha', '102'],
    ])

    await user.click(within(rows[0]).getByRole('button', { name: '打开工单 alpha #101' }))
    expect(await screen.findByRole('heading', { name: '#101 alpha 合并候选' })).toBeVisible()
    // #1145: the queue entry lands on the exact (project, issue) standalone
    // ticket work page, which reads the discussion.
    expect(discussionCalls(calls)).toContain('/api/issues/discussion?project=alpha&issue=101')
    expect(screen.getByLabelText('选择项目')).toHaveValue('alpha')

    rows = await openProjectQueue(user)
    expect(rows.map((row) => [row.getAttribute('data-project'), row.getAttribute('data-issue')])).toEqual([
      ['alpha', '101'],
      ['alpha', '102'],
    ])
    expect(within(rows[0]).getByRole('button', { name: '打开工单 alpha #101' })).toBeVisible()
    expect(within(rows[1]).getByRole('button', { name: '打开工单 alpha #102' })).toBeVisible()
  })

  it('resolves the same issue number to the project it was opened from and returns to that project queue', async () => {
    const { calls } = setup()
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByLabelText('选择项目')).toHaveValue('alpha')

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    expect(await screen.findByLabelText('选择项目')).toHaveValue('beta')
    let rows = await openProjectQueue(user)
    expect(rows.map((row) => [row.getAttribute('data-project'), row.getAttribute('data-issue')])).toEqual([
      ['beta', '101'],
    ])
    expect(screen.queryByRole('button', { name: '打开工单 alpha #101' })).toBeNull()

    await user.click(within(rows[0]).getByRole('button', { name: '打开工单 beta #101' }))
    expect(await screen.findByRole('heading', { name: '#101 工单 beta #101' })).toBeVisible()
    await waitFor(() =>
      expect(discussionCalls(calls)).toContain('/api/issues/discussion?project=beta&issue=101'),
    )
    expect(discussionCalls(calls).some((path) => path.includes('project=alpha'))).toBe(false)
    expect(calls).not.toContain(`/api/conversations/${alphaConversation.id}`)
    expect(screen.queryByText('alpha 合并候选')).toBeNull()
    expect(screen.getByLabelText('选择项目')).toHaveValue('beta')

    rows = await openProjectQueue(user)
    expect(rows.map((row) => [row.getAttribute('data-project'), row.getAttribute('data-issue')])).toEqual([
      ['beta', '101'],
    ])
    expect(within(rows[0]).getByRole('button', { name: '打开工单 beta #101' })).toBeVisible()
    expect(screen.queryByRole('button', { name: '打开工单 alpha #101' })).toBeNull()
  })

  it('opens the same-project issue from the system overview queue and returns to its project queue', async () => {
    const { calls } = setup()
    const user = userEvent.setup()
    render(<App />)
    await screen.findByLabelText('选择项目')

    await user.click(screen.getByRole('tab', { name: 'Runner 与 Team' }))
    await user.click(screen.getByRole('tab', { name: '系统总览' }))
    const betaCard = await screen.findByRole('article', { name: 'beta' })
    const betaRow = within(betaCard).getAllByTestId('runtime-queue-row')[0]
    await user.click(within(betaRow).getByRole('button', { name: '打开工单 beta #101' }))

    expect(await screen.findByRole('heading', { name: '#101 工单 beta #101' })).toBeVisible()
    await waitFor(() =>
      expect(discussionCalls(calls)).toContain('/api/issues/discussion?project=beta&issue=101'),
    )
    expect(screen.getByLabelText('选择项目')).toHaveValue('beta')

    const rows = await openProjectQueue(user)
    expect(rows.map((row) => [row.getAttribute('data-project'), row.getAttribute('data-issue')])).toEqual([
      ['beta', '101'],
    ])
    expect(within(rows[0]).getByRole('button', { name: '打开工单 beta #101' })).toBeVisible()
  })
})
