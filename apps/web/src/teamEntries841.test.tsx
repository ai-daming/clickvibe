import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import Workspace from './components/Workspace'
import OpsItemCard from './components/ops/OpsItemCard'
import type { Item } from './api/types'
import type { TeamDetailData, TeamDialogProps, TeamRailProps, TeamSurfaceScope } from './components/team/contracts'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// Entry wiring for #841. The hook and the two display surfaces are owned by
// other workers; these tests capture the exact props the existing entries
// hand them and stay independent of their implementation.
const mocks = vi.hoisted(() => ({
  hookCalls: [] as Array<TeamSurfaceScope & { item?: Item }>,
  railProps: [] as TeamRailProps[],
  dialogProps: [] as TeamDialogProps[],
  result: {
    data: null as TeamDetailData | null,
    loading: false,
    error: null as string | null,
    onRetry: () => {},
  },
}))

vi.mock('./components/team/useTeamDetail', () => ({
  useTeamDetail: (scope: TeamSurfaceScope & { item?: Item }) => {
    mocks.hookCalls.push(scope)
    return mocks.result
  },
}))

vi.mock('./components/team/TeamRail', () => ({
  default: (props: TeamRailProps) => {
    mocks.railProps.push(props)
    return (
      <div
        data-testid="team-rail"
        data-project={props.project}
        data-issue={props.issue}
        data-runner={props.data?.runner?.name ?? ''}
        data-loading={String(!!props.loading)}
        data-error={props.error ?? ''}
      >
        <button type="button" onClick={props.onOpenTeam}>打开团队</button>
        <button type="button" onClick={() => props.onSelectMember?.({ session: 'sess-1', id: 'w1' })}>
          成员W1
        </button>
        <button type="button" onClick={() => props.onRetry?.()}>重试团队</button>
      </div>
    )
  },
}))

vi.mock('./components/team/TeamDialog', () => ({
  default: (props: TeamDialogProps) => {
    mocks.dialogProps.push(props)
    return (
      <div
        role="dialog"
        aria-label="团队详情"
        data-project={props.project}
        data-issue={props.issue}
        data-member={props.initialMember ? `${props.initialMember.session}:${props.initialMember.id}` : ''}
        data-runner={props.data?.runner?.name ?? ''}
        data-loading={String(!!props.loading)}
        data-error={props.error ?? ''}
      >
        <button type="button" onClick={props.onClose}>关闭团队</button>
        <button type="button" onClick={() => props.onRetry?.()}>重试弹窗</button>
        <button
          type="button"
          onClick={() => props.onLocate?.({ view: 'usage', locate: { project: props.project, issue: props.issue } })}
        >
          定位用量
        </button>
        <button type="button" onClick={() => props.onOpenIssue?.('beta', '42')}>打开跨项目工单</button>
      </div>
    )
  },
}))

function teamData(project: string, issue: string, runner: string): TeamDetailData {
  return { project, issue, runner: { name: runner }, groups: [] }
}

function fetchFor(items: Item[], conversations = [] as ReturnType<typeof makeConv>[]) {
  return vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'beta'] })
    if (path === '/api/status') return jsonResponse({ projects: [] })
    if (path === '/api/conversations') return jsonResponse({ conversations })
    if (path.startsWith('/api/items?')) {
      const project = new URLSearchParams(path.split('?')[1]).get('project')
      return jsonResponse({ items: items.filter((item) => item.project === project) })
    }
    if (path.startsWith('/api/conversations/')) {
      const id = decodeURIComponent(path.slice('/api/conversations/'.length))
      const conv = conversations.find((candidate) => candidate.id === id)
      if (conv) return jsonResponse(conv)
    }
    if (path.startsWith('/api/issues/discussion?')) {
      const params = new URLSearchParams(path.split('?')[1])
      const project = params.get('project')
      const issue = params.get('issue')
      const item = items.find((candidate) => candidate.project === project && candidate.issue.id === issue)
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

function stubWide() {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: query.includes('min-width: 1140px'),
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  )
}

function lastScope() {
  return mocks.hookCalls[mocks.hookCalls.length - 1]
}

const item42 = makeItem({
  project: 'demo',
  issue: { id: '42', title: '共享读取工单', body: '' },
  progress: {
    stage: '进行中',
    pulse: '',
    needs_action: false,
    members: [{ role: 'worker', id: 'w1', state: 'running', activity: '写代码', elapsed_seconds: 30 }],
  },
})
const item43 = makeItem({
  project: 'demo',
  issue: { id: '43', title: '另一张工单', body: '' },
})
const itemBeta = makeItem({
  project: 'beta',
  issue: { id: '42', title: 'Beta 同号工单', body: '' },
})

beforeEach(() => {
  mocks.hookCalls.length = 0
  mocks.railProps.length = 0
  mocks.dialogProps.length = 0
  mocks.result = {
    data: teamData('demo', '42', 'runner-42'),
    loading: false,
    error: null,
    onRetry: vi.fn(),
  }
})

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  resetPendingWritesForTest()
})

describe('#841 entry wiring: right rail and shared dialog', () => {
  it('passes the same hook read to TeamRail and TeamDialog and opens member detail directly', async () => {
    stubWide()
    vi.stubGlobal('fetch', fetchFor([item42]))
    const user = userEvent.setup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)

    const rail = await screen.findByTestId('team-rail')
    expect(rail).toHaveAttribute('data-project', 'demo')
    expect(rail).toHaveAttribute('data-issue', '42')
    expect(rail).toHaveAttribute('data-runner', 'runner-42')
    await waitFor(() =>
      expect([...mocks.hookCalls].reverse().find((call) => call.project === 'demo' && call.issue === '42')).toBeTruthy(),
    )
    const selectedCall = [...mocks.hookCalls].reverse().find((call) => call.project === 'demo' && call.issue === '42')
    expect(selectedCall?.item?.issue.id).toBe('42')

    await user.click(within(rail).getByRole('button', { name: '打开团队' }))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(dialog).toHaveAttribute('data-project', 'demo')
    expect(dialog).toHaveAttribute('data-issue', '42')
    expect(dialog).toHaveAttribute('data-member', '')
    expect(dialog).toHaveAttribute('data-runner', 'runner-42')
    expect(mocks.dialogProps[mocks.dialogProps.length - 1].data).toBe(mocks.result.data)

    await user.click(within(dialog).getByRole('button', { name: '关闭团队' }))
    expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull()
    expect(screen.getByTestId('team-rail')).toBeInTheDocument()

    await user.click(within(screen.getByTestId('team-rail')).getByRole('button', { name: '成员W1' }))
    const memberDialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(memberDialog).toHaveAttribute('data-member', 'sess-1:w1')
    expect(mocks.dialogProps[mocks.dialogProps.length - 1].data).toBe(mocks.result.data)
    expect(mocks.dialogProps[mocks.dialogProps.length - 1].initialMember).toEqual({ session: 'sess-1', id: 'w1' })

    // Retry from the dialog and from the rail both target the same hook read.
    await user.click(within(memberDialog).getByRole('button', { name: '重试弹窗' }))
    expect(mocks.result.onRetry).toHaveBeenCalledTimes(1)
    await user.click(within(screen.getByTestId('team-rail')).getByRole('button', { name: '重试团队' }))
    expect(mocks.result.onRetry).toHaveBeenCalledTimes(2)
  })

  it('forwards loading, error and retry to both surfaces', async () => {
    stubWide()
    mocks.result = {
      data: teamData('demo', '42', 'runner-42'),
      loading: true,
      error: '协作记录读取失败',
      onRetry: vi.fn(),
    }
    vi.stubGlobal('fetch', fetchFor([item42]))
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const rail = await screen.findByTestId('team-rail')
    expect(rail).toHaveAttribute('data-loading', 'true')
    expect(rail).toHaveAttribute('data-error', '协作记录读取失败')
    fireEvent.click(within(rail).getByRole('button', { name: '打开团队' }))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(dialog).toHaveAttribute('data-loading', 'true')
    expect(dialog).toHaveAttribute('data-error', '协作记录读取失败')
  })

  it('a late conversation read does not re-apply the same focus and close the team dialog', async () => {
    stubWide()
    const conv42 = makeConv({ id: 'c42', project: 'demo', issue_id: '42' })
    const base = fetchFor([item42], [conv42])
    vi.stubGlobal('fetch', base)
    const user = userEvent.setup()
    // The same logical focus request re-delivered (what the parent does while
    // a late read re-runs the effect before consuming the focus) must not be
    // re-applied: the user's open team dialog survives it.
    const { rerender } = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const rail = await screen.findByTestId('team-rail')
    await user.click(within(rail).getByRole('button', { name: '打开团队' }))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    rerender(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    expect(screen.getByRole('dialog', { name: '团队详情' })).toBe(dialog)
    expect(dialog).toHaveAttribute('data-issue', '42')
  })

  it('clears the team dialog and re-targets the read on issue and project switches', async () => {
    stubWide()
    const conv42 = makeConv({ id: 'c42', project: 'demo', issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', project: 'demo', issue_id: '43' })
    const convBeta = makeConv({ id: 'cbeta', project: 'beta', issue_id: '42' })
    vi.stubGlobal('fetch', fetchFor([item42, item43, itemBeta], [conv42, conv43, convBeta]))
    const user = userEvent.setup()
    const { rerender } = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const rail = await screen.findByTestId('team-rail')
    await user.click(within(rail).getByRole('button', { name: '打开团队' }))
    expect(await screen.findByRole('dialog', { name: '团队详情' })).toHaveAttribute('data-issue', '42')

    rerender(<Workspace focusIssue={{ project: 'demo', issue: '43', nonce: 2 }} />)
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull())
    await waitFor(() =>
      expect(mocks.hookCalls[mocks.hookCalls.length - 1]).toMatchObject({ project: 'demo', issue: '43' }),
    )
    const rail43 = await screen.findByTestId('team-rail')
    expect(rail43).toHaveAttribute('data-issue', '43')

    mocks.result = {
      data: teamData('demo', '43', 'runner-43'),
      loading: false,
      error: null,
      onRetry: vi.fn(),
    }
    await user.click(within(screen.getByTestId('team-rail')).getByRole('button', { name: '打开团队' }))
    expect(await screen.findByRole('dialog', { name: '团队详情' })).toHaveAttribute('data-issue', '43')

    // Switching project remounts ProjectDesk and clears any prior dialog.
    rerender(<Workspace focusIssue={{ project: 'beta', issue: '42', nonce: 3 }} />)
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull())
    await waitFor(() =>
      expect(mocks.hookCalls[mocks.hookCalls.length - 1]).toMatchObject({ project: 'beta', issue: '42' }),
    )
    expect(await screen.findByTestId('team-rail')).toHaveAttribute('data-project', 'beta')
    expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull()
  })

  it('hands dialog locates and cross-project issue opens to the shell and closes the dialog', async () => {
    stubWide()
    const navigations: unknown[] = []
    vi.stubGlobal('fetch', fetchFor([item42]))
    const user = userEvent.setup()
    function Desk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({
        project: 'demo',
        issue: '42',
        nonce: 1,
      })
      return (
        <Workspace
          focusIssue={focus}
          onFocusConsumed={() => setFocus(null)}
          onProjectNavigate={(route) => navigations.push(route)}
        />
      )
    }
    render(<Desk />)
    await screen.findByTestId('team-rail')
    await user.click(screen.getByRole('button', { name: '打开团队' }))
    let dialog = await screen.findByRole('dialog', { name: '团队详情' })
    await user.click(within(dialog).getByRole('button', { name: '打开跨项目工单' }))
    expect(navigations[navigations.length - 1]).toMatchObject({ kind: 'project', project: 'beta', page: 'issue', issueId: '42' })
    expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull()

    await user.click(screen.getByRole('button', { name: '打开团队' }))
    dialog = await screen.findByRole('dialog', { name: '团队详情' })
    await user.click(within(dialog).getByRole('button', { name: '定位用量' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull())
    expect(await screen.findByRole('heading', { name: '模型用量' })).toBeInTheDocument()
  })
})

describe('#841 entry wiring: narrow details drawer stays behind the team dialog', () => {
  it('closes the team dialog back to the drawer and keeps Escape from closing both', async () => {
    vi.stubGlobal('fetch', fetchFor([item42]))
    vi.stubGlobal(
      'matchMedia',
      vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })),
    )
    const user = userEvent.setup()
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findByLabelText('需求讨论输入框')
    // The narrow rail is closed: no background team read yet.
    expect(mocks.hookCalls.every((call) => !call.project && !call.issue)).toBe(true)
    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    await user.click(toggle)
    await waitFor(() => expect(lastScope()).toMatchObject({ project: 'demo', issue: '42' }))
    const drawer = screen.getByRole('dialog', { name: '进展与详情' })
    const rail = await within(drawer).findByTestId('team-rail')
    await user.click(within(rail).getByRole('button', { name: '成员W1' }))
    const teamDialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(screen.getByRole('dialog', { name: '进展与详情' })).toBeInTheDocument()

    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.getByRole('dialog', { name: '团队详情' })).toBeInTheDocument()
    expect(screen.getByRole('dialog', { name: '进展与详情' })).toBeInTheDocument()

    await user.click(within(teamDialog).getByRole('button', { name: '关闭团队' }))
    expect(screen.queryByRole('dialog', { name: '团队详情' })).toBeNull()
    expect(screen.getByRole('dialog', { name: '进展与详情' })).toBeInTheDocument()

    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog', { name: '进展与详情' })).toBeNull()
    expect(toggle).toHaveFocus()
    await waitFor(() => expect(lastScope()).toEqual({ project: '', issue: '' }))
  })
})

describe('#841 entry wiring: read runs only while the rail or dialog is actually shown', () => {
  it('keeps the read idle while inactive', async () => {
    vi.stubGlobal('fetch', fetchFor([item42]))
    render(<Workspace active={false} focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await waitFor(() => expect(mocks.hookCalls.length).toBeGreaterThan(0))
    expect(mocks.hookCalls.every((call) => !call.project && !call.issue)).toBe(true)
  })

  it('stops for a collapsed wide rail or a non-desk page and resumes for a list dialog', async () => {
    stubWide()
    const conv42 = makeConv({ id: 'c42', project: 'demo', issue_id: '42' })
    vi.stubGlobal('fetch', fetchFor([item42], [conv42]))
    const user = userEvent.setup()
    // #1145: the team rail reads only on the standalone ticket page; the
    // shell consumes the focus request like the real App does.
    function FocusDesk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({ project: 'demo', issue: '42', nonce: 1 })
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<FocusDesk />)
    await waitFor(() => expect(lastScope()).toMatchObject({ project: 'demo', issue: '42' }))

    const toggle = screen.getByRole('button', { name: '进展与详情面板' })
    await user.click(toggle)
    await waitFor(() => expect(lastScope()).toEqual({ project: '', issue: '' }))

    await user.click(toggle)
    await waitFor(() => expect(lastScope()).toMatchObject({ project: 'demo', issue: '42' }))

    await user.click(screen.getByRole('button', { name: /工单列表/ }))
    await waitFor(() => expect(lastScope()).toEqual({ project: '', issue: '' }))

    const card = await screen.findByTestId('ops-item-demo-42')
    await user.click(within(card).getByTestId('open-team'))
    await waitFor(() => expect(lastScope()).toMatchObject({ project: 'demo', issue: '42' }))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    await user.click(within(dialog).getByRole('button', { name: '关闭团队' }))
    await waitFor(() => expect(lastScope()).toEqual({ project: '', issue: '' }))
  })
})

describe('#841 entry wiring: issue list opens the same team dialog directly', () => {
  it('opens a historical card team from the list without opening the issue, and keeps buttons un-nested', async () => {
    const paused = makeItem({
      project: 'demo',
      issue: { id: '41', title: '历史团队工单', body: '' },
      status: 'paused',
      progress: {
        stage: '已暂停',
        pulse: '',
        needs_action: false,
        members: [{ role: 'worker', id: 'w-old', state: 'running', activity: '旧活动', elapsed_seconds: 12 }],
      },
    })
    const fetchMock = fetchFor([item42, paused])
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    const card = await screen.findByTestId('ops-item-demo-41')
    expect(card.querySelectorAll('button button')).toHaveLength(0)

    await user.click(within(card).getByTestId('open-team'))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(dialog).toHaveAttribute('data-project', 'demo')
    expect(dialog).toHaveAttribute('data-issue', '41')
    expect(mocks.hookCalls[mocks.hookCalls.length - 1]).toMatchObject({ project: 'demo', issue: '41' })
    expect(mocks.hookCalls[mocks.hookCalls.length - 1].item?.issue.id).toBe('41')
    // The list stays mounted; no issue conversation was opened.
    expect(screen.getByTestId('ops-item-demo-42')).toBeInTheDocument()
    expect(fetchMock.mock.calls.map(([path]) => path)).not.toContain('/api/issues/discussion?project=demo&issue=41')
  })

  it('lets a running card member capsule open the team instead of opening the issue', async () => {
    vi.stubGlobal('fetch', fetchFor([item42]))
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await screen.findByRole('button', { name: /工单列表/ }))
    const card = await screen.findByTestId('ops-item-demo-42')
    await user.click(within(card).getByTestId('member-capsule'))
    const dialog = await screen.findByRole('dialog', { name: '团队详情' })
    expect(dialog).toHaveAttribute('data-issue', '42')
    // Still on the list, not in the issue conversation.
    expect(screen.getByTestId('ops-item-demo-42')).toBeInTheDocument()
    expect(screen.queryByLabelText('需求讨论输入框')).toBeNull()
  })

  it('keeps OpsItemCard legacy behavior when onOpenTeam is omitted', async () => {
    const onOpen = vi.fn()
    const onOpenTeam = vi.fn()
    const item = makeItem({
      project: 'demo',
      issue: { id: '42', title: '卡片', body: '' },
      progress: {
        stage: '进行中',
        pulse: '',
        needs_action: false,
        members: [{ role: 'worker', id: 'w1', state: 'running', activity: '写代码', elapsed_seconds: 5 }],
      },
    })
    const { rerender } = render(
      <OpsItemCard item={item} downstream={0} now={Date.now()} onOpen={onOpen} />,
    )
    const card = screen.getByTestId('ops-item-demo-42')
    expect(within(card).queryByTestId('open-team')).toBeNull()
    fireEvent.click(within(card).getByTestId('member-capsule'))
    expect(onOpen).toHaveBeenCalledWith('demo', '42')
    expect(onOpenTeam).not.toHaveBeenCalled()

    onOpen.mockClear()
    rerender(
      <OpsItemCard item={item} downstream={0} now={Date.now()} onOpen={onOpen} onOpenTeam={onOpenTeam} />,
    )
    const wired = screen.getByTestId('ops-item-demo-42')
    fireEvent.click(within(wired).getByTestId('member-capsule'))
    expect(onOpenTeam).toHaveBeenCalledWith('demo', '42')
    expect(onOpen).not.toHaveBeenCalled()
    fireEvent.click(within(wired).getByTestId('open-team'))
    expect(onOpenTeam).toHaveBeenCalledTimes(2)
    expect(onOpen).not.toHaveBeenCalled()
  })
})
