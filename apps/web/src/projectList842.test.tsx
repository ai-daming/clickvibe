import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProjectPage from './components/ProjectPage'
import Workspace from './components/Workspace'
import type { Item } from './api/types'
import type { ProjectScope } from './components/ProjectNav'
import { flushInitialLoad, jsonResponse, makeItem } from './test/helpers'

// Issue #842: the project 工单列表 — searchable, status-filterable open list
// with aligned desktop columns and two-layer narrow summaries, issue vs
// team click outcomes, and distinct loading / empty / refresh-failure
// states. All cells read the existing Item contract; absent facts read
// 未记录 instead of being inferred.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
})

// Local stamp exactly as formatInstant renders it (no TZ assumptions).
function localStamp(iso: string): string {
  const d = new Date(iso)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

function richItem(patch: Partial<Item> = {}): Item {
  return makeItem({
    issue: { id: '842', title: '统一工单列表', body: '' },
    status: 'running',
    run_seconds: 3600,
    first_start: { started_at: '2025-05-30T09:00:00Z', kind: 'team-start' },
    usage: {
      requests: 4,
      reported: 4,
      true_zero: 0,
      missing: 0,
      input_tokens: 100,
      output_tokens: 200,
      cache_read_tokens: 0,
      cache_write_tokens: 0,
    },
    progress: {
      stage: '实现中',
      pulse: '',
      needs_action: false,
      active_at: '2025-06-01T11:55:00Z',
      members: [
        { role: 'worker', id: 'w1', state: 'running', activity: '写代码', elapsed_seconds: 30 },
        { role: 'reviewer', id: 'r1', state: 'queued' },
      ],
    },
    ...patch,
  })
}

function scopeOf(project = 'demo'): ProjectScope {
  return { project } as unknown as ProjectScope
}

function renderList(items: Item[], props: Partial<Parameters<typeof ProjectPage>[0]> = {}) {
  return render(
    <ProjectPage
      page="list"
      scope={scopeOf()}
      items={items}
      error={null}
      stale={false}
      loading={false}
      refresh={() => {}}
      openIssue={vi.fn()}
      {...props}
    />,
  )
}

describe('project issue list rows (#842)', () => {
  it('renders the aligned desktop columns and every cell from Item fields', () => {
    const openIssue = vi.fn()
    renderList([richItem()], { openIssue })
    const row = screen.getByTestId('ops-item-demo-842')
    // Column headers align the rows on desktop.
    const header = screen.getByTestId('list-header')
    for (const label of ['状态', '编号 / 标题', '进展 / 等待', '团队 / Runner', '首次开始', '累计运行', '已报 Tokens', '更新时间']) {
      expect(within(header).getByText(label)).toBeInTheDocument()
    }
    expect(within(row).getByTestId('status-badge')).toHaveTextContent('进行中')
    expect(within(row).getByTestId('issue-id')).toHaveTextContent('#842')
    expect(within(row).getByTestId('issue-project')).toHaveTextContent('demo')
    expect(within(row).getByTestId('progress-cell')).toHaveTextContent('阶段：实现中')
    expect(within(row).getByTestId('team-cell-text')).toHaveTextContent('2 名成员在岗')
    expect(within(row).getByTestId('team-cell-text')).toHaveTextContent('Runner 未记录')
    expect(within(row).getByTestId('first-start-cell')).toHaveTextContent(localStamp('2025-05-30T09:00:00Z'))
    expect(within(row).getByTestId('run-cell')).toHaveTextContent('1h 00m')
    expect(within(row).getByTestId('tokens-cell')).toHaveTextContent('300 Tokens')
    expect(within(row).getByTestId('updated-cell')).toHaveTextContent(localStamp('2025-06-01T11:55:00Z'))
  })

  it('orders narrow-screen cells so layer one is status, title, progress and updated time', () => {
    renderList([richItem()])
    const row = screen.getByTestId('ops-item-demo-842')
    const order = (testId: string) =>
      within(row).getByTestId(testId).className.match(/max-md:order-(\d)/)?.[1]
    // First layer: 状态 → 标题 → 进展 → 更新时间.
    expect(order('status-cell-demo-842')).toBe('1')
    expect(within(row).getAllByTestId('issue-id')[0].closest('.max-md\\:order-2')).not.toBeNull()
    expect(within(row).getByTestId('progress-cell').className).toContain('max-md:order-3')
    expect(order('updated-cell')).toBe('4')
    // Second layer: team/runner, then times and usage.
    expect(order('team-cell')).toBe('5')
    expect(order('first-start-cell')).toBe('6')
    expect(order('run-cell')).toBe('7')
    expect(order('tokens-cell')).toBe('8')
  })

  it('shows 未记录 for facts the payload does not carry, and 未领取 with a reason for unclaimed work', () => {
    renderList([
      makeItem({ issue: { id: '10', title: '未领取', body: '' }, status: 'available' }),
      makeItem({ issue: { id: '11', title: '缺资料', body: '' }, status: 'blocked', detail: '依赖 #9' }),
    ])
    const claimed = screen.getByTestId('ops-item-demo-10')
    expect(within(claimed).getByTestId('team-cell-text')).toHaveTextContent('未领取')
    expect(within(claimed).getByTestId('first-start-cell')).toHaveTextContent('未记录')
    expect(within(claimed).getByTestId('run-cell')).toHaveTextContent('未记录')
    expect(within(claimed).getByTestId('tokens-cell')).toHaveTextContent('未记录')
    expect(within(claimed).getByTestId('updated-cell')).toHaveTextContent('未记录')
    const blocked = screen.getByTestId('ops-item-demo-11')
    expect(within(blocked).getByTestId('status-badge')).toHaveTextContent('受阻')
    expect(within(blocked).getByTestId('progress-cell')).toHaveTextContent('依赖 #9')
    expect(within(blocked).getByTestId('team-cell-text')).toHaveTextContent('暂无活跃成员')
  })

  it('distinguishes blocked subclasses and shows the known next retry time', () => {
    renderList([
      makeItem({
        issue: { id: '12', title: '等CI', body: '' },
        status: 'blocked',
        wait_kind: 'checks',
        wait_next: '2025-06-01T12:10:00Z',
        detail: 'CI 未通过',
      }),
    ])
    const row = screen.getByTestId('ops-item-demo-12')
    expect(within(row).getByTestId('status-badge')).toHaveTextContent('等待 CI')
    expect(within(row).getByTestId('progress-cell')).toHaveTextContent(`下次查询：${new Date('2025-06-01T12:10:00Z').toLocaleString('zh-CN', { hour12: false })}`)
  })

  it('keeps the 等待你答复 badge for a question while the clock is not running', () => {
    renderList([
      richItem({
        status: 'running',
        question_id: 'q1',
        run_started_at: undefined,
        progress: { stage: '进行中', pulse: '', needs_action: true },
      }),
    ])
    const row = screen.getByTestId('ops-item-demo-842')
    expect(within(row).getByTestId('status-badge')).toHaveTextContent('等待你答复')
  })

  it('overflows member capsules with +N and keeps the 查看团队 entry', () => {
    const members = Array.from({ length: 5 }, (_, i) => ({
      role: 'worker',
      id: `w${i}`,
      state: 'running' as const,
      activity: '执行',
      elapsed_seconds: 1,
    }))
    renderList([richItem({ progress: { stage: '进行中', pulse: '', needs_action: false, members } })])
    const row = screen.getByTestId('ops-item-demo-842')
    expect(within(row).getAllByTestId('member-capsule')).toHaveLength(3)
    expect(within(row).getByTestId('member-overflow')).toHaveTextContent('+2')
  })
})

describe('search and status filter (#842)', () => {
  const items = [
    richItem(),
    richItem({ issue: { id: '900', title: '另一个标题', body: '' }, status: 'blocked', detail: '等待依赖 #842' }),
  ]

  it('searches by number with or without the # prefix and by title', async () => {
    const user = userEvent.setup()
    renderList(items)
    await user.type(screen.getByRole('searchbox'), '#842')
    expect(screen.getByTestId('ops-item-demo-842')).toBeInTheDocument()
    expect(screen.queryByTestId('ops-item-demo-900')).toBeNull()
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: '另一个标题' } })
    expect(screen.getByTestId('ops-item-demo-900')).toBeInTheDocument()
    expect(screen.queryByTestId('ops-item-demo-842')).toBeNull()
  })

  it('filters by status with the default open scope first', async () => {
    const user = userEvent.setup()
    renderList(items)
    expect(screen.getByTestId('ops-item-demo-842')).toBeInTheDocument()
    expect(screen.getByTestId('ops-item-demo-900')).toBeInTheDocument()
    await user.selectOptions(screen.getByLabelText('状态筛选'), 'blocked')
    expect(screen.getByTestId('ops-item-demo-900')).toBeInTheDocument()
    expect(screen.queryByTestId('ops-item-demo-842')).toBeNull()
    await user.selectOptions(screen.getByLabelText('状态筛选'), '')
    expect(screen.getByTestId('ops-item-demo-842')).toBeInTheDocument()
  })

  it('combines search and status and reports no matches without dropping the default empty wording rules', async () => {
    const user = userEvent.setup()
    renderList(items)
    await user.selectOptions(screen.getByLabelText('状态筛选'), 'running')
    await user.type(screen.getByRole('searchbox'), '900')
    expect(screen.queryByTestId('ops-item-demo-842')).toBeNull()
    expect(screen.queryByTestId('ops-item-demo-900')).toBeNull()
    expect(screen.getByText('没有匹配的工单')).toBeInTheDocument()
  })
})

describe('list states (#842)', () => {
  it('shows the initial loading state and the genuinely empty state', () => {
    const { rerender } = renderList([], { loading: true })
    expect(screen.getByText('正在加载工单…')).toBeInTheDocument()
    rerender(
      <ProjectPage
        page="list"
        scope={scopeOf()}
        items={[]}
        error={null}
        stale={false}
        loading={false}
        refresh={() => {}}
        openIssue={vi.fn()}
      />,
    )
    expect(screen.getByText('暂无开放工单')).toBeInTheDocument()
  })

  it('keeps verified rows and marks the failed refresh instead of clearing them', () => {
    renderList([richItem()], {
      error: '读取工单失败',
      stale: true,
    })
    expect(screen.getByTestId('ops-item-demo-842')).toBeInTheDocument()
    expect(screen.getByRole('alert')).toHaveTextContent('刷新失败，显示的是上次结果：读取工单失败')
  })
})

describe('issue vs team clicks through the workspace (#842)', () => {
  function fetchFor(items: Item[]) {
    return vi.fn(async (path: string) => {
      if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'beta'] })
      if (path === '/api/status') return jsonResponse({ projects: [] })
      if (path === '/api/conversations') return jsonResponse({ conversations: [] })
      if (path.startsWith('/api/items?')) {
        const project = new URLSearchParams(path.split('?')[1]).get('project')
        return jsonResponse({ items: items.filter((item) => item.project === project) })
      }
      if (path.startsWith('/api/issues/discussion')) {
        const params = new URLSearchParams(path.split('?')[1])
        const item = items.find(
          (c) => c.project === params.get('project') && c.issue.id === params.get('issue'),
        )
        return jsonResponse({ item, messages: [] })
      }
      if (path.startsWith('/api/usage')) return jsonResponse({ generated: '', time_zone: 'UTC', rows: [] })
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ members: [], review: { rounds: [], ready: false } })
      }
      if (path.startsWith('/api/logs')) return jsonResponse({ events: [], complete: true })
      return jsonResponse({})
    })
  }

  it('opens the issue from the title and only the team from a member avatar, keeping filter and position after close', async () => {
    const betaTwin = makeItem({
      project: 'beta',
      issue: { id: '842', title: '同名工单在别的项目', body: '' },
      status: 'available',
    })
    const demo = richItem()
    const fetchMock = fetchFor([demo, betaTwin])
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click((await flushInitialLoad(), screen.getByRole('button', { name: /工单列表/ })))

    // Same number across projects: the current project scope keeps beta out.
    const row = await screen.findByTestId('ops-item-demo-842')
    expect(screen.queryByTestId('ops-item-beta-842')).toBeNull()
    const listTop = row.getBoundingClientRect().top

    // Narrow the list first: the filter must survive the team dialog.
    await user.selectOptions(screen.getByLabelText('状态筛选'), 'running')

    // Title opens the issue conversation…
    await user.click(within(row).getByTestId('open-issue'))
    expect(await screen.findByLabelText('需求讨论输入框')).toBeInTheDocument()
    const discussionCalls = () =>
      fetchMock.mock.calls.filter(([path]) => String(path).startsWith('/api/issues/discussion')).length
    // …then back to the list (navigating away re-creates the page, so the
    // filter is set again for the team-dialog part of this scenario).
    await user.click(screen.getByRole('button', { name: /工单列表/ }))
    await screen.findByTestId('ops-item-demo-842')
    await user.selectOptions(screen.getByLabelText('状态筛选'), 'running')

    // Member avatar opens only the team dialog.
    const filteredRow = await screen.findByTestId('ops-item-demo-842')
    const discussionBefore = discussionCalls()
    await user.click(within(filteredRow).getAllByTestId('member-capsule')[0])
    const dialog = await screen.findByRole('dialog', { name: /团队详情/ })
    expect(dialog).toHaveTextContent('demo #842')
    // The avatar click opened no issue conversation: no further discussion read.
    expect(discussionCalls()).toBe(discussionBefore)

    // Closing the dialog restores the list with the same filter.
    await user.click(within(dialog).getByRole('button', { name: '关闭' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /团队详情/ })).toBeNull())
    expect(await screen.findByTestId('ops-item-demo-842')).toBeInTheDocument()
    expect(screen.queryByTestId('ops-item-beta-842')).toBeNull()
    expect(screen.getByLabelText('状态筛选')).toHaveValue('running')
    const restored = screen.getByTestId('ops-item-demo-842')
    expect(Math.abs(restored.getBoundingClientRect().top - listTop)).toBeLessThan(2)
  })
})
