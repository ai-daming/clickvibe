import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import ConversationList from './components/ConversationList'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ActiveScopeView, Item, StartGroupView } from './api/types'

// Issue #957 Web acceptance: multi-item scope presentation with exactly one
// authorized start/retry entry, persisted distinct start-group receipts
// with real numbers, genuine live per-issue status joined from the
// Workspace ticket snapshot by project + actual issue ID, durable titles
// that never join previous groups against current scope local IDs, exact
// issue navigation, and no regression of the legacy single-item button.
afterEach(() => {
  vi.unstubAllGlobals()
  resetPendingWritesForTest()
})

const scope: ActiveScopeView = {
  round: 'r-scope-1',
  scope: {
    version: 1,
    items: [
      { local_id: 'A', title: '登录页记住我', body: '正文A' },
      { local_id: 'B', title: '导出按钮', body: '正文B', depends_on: ['A'] },
      { local_id: 'C', title: '移动端适配', body: '正文C', decision: 'reuse', reuse: '7' },
    ],
  },
}

// Authorized conversation: the durable active scope round is still the
// live DevRound token the Connector verifies.
function activeConv(patch: Parameters<typeof makeConv>[0] = {}) {
  return makeConv({ active_scope: scope, dev_round: 'r-scope-1', ...patch })
}

const doneGroup: StartGroupView = {
  id: 'g1',
  round: 'r-scope-1',
  revision: 101,
  phase: 'done',
  updated_at: '2025-01-01T01:00:00Z',
  items: [
    { local_id: 'A', key: 'A', title: '登录页记住我', state: 'released', issue_id: '42', depends_on: [] },
    { local_id: 'B', key: 'B', title: '导出按钮', state: 'released', issue_id: '43', depends_on: ['A'] },
    { local_id: 'C', key: 'C', title: '移动端适配', state: 'released', issue_id: '7', reused: true },
  ],
}

// Interrupted start: the Connector keeps the group Running with a bounded
// reason so the same authorized round token resumes it by facts.
const partialGroup: StartGroupView = {
  id: 'g2',
  round: 'r-scope-2',
  revision: 102,
  phase: 'running',
  reason: '第 2 项创建结果未确认，已停止后续写入',
  updated_at: '2025-01-01T02:00:00Z',
  items: [
    { local_id: 'A', key: 'A', title: '登录页记住我', state: 'created', issue_id: '44' },
    { local_id: 'B', key: 'B', title: '导出按钮', state: 'unknown' },
    { local_id: 'C', key: 'C', title: '移动端适配', state: 'pending', depends_on: ['A'] },
    { local_id: 'D', key: 'D', title: '多余项', state: 'created', issue_id: '47', withdrawn: true },
  ],
}

// Failed start: the Connector records a pre-write conflict and expects a
// scope adjustment, not a retry click (no resumable action on this group).
const failedGroup: StartGroupView = {
  ...partialGroup,
  id: 'g-conflict',
  phase: 'failed',
  reason: '第 2 项受阻：依赖未满足，请继续讨论调整范围',
}

function renderChat(
  conv = makeConv(),
  options: {
    item?: ReturnType<typeof makeItem>
    modelEnabled?: boolean
    itemFor?: (project: string, issue: string) => Item | undefined
    onOpenIssue?: (project: string, issue: string) => void
  } = {},
) {
  const callbacks = {
    onRefresh: vi.fn(), readIntakeSnapshot: vi.fn(), onActionBusyChange: vi.fn(), onConflict: vi.fn(), onApprovalError: vi.fn(), onLocate: vi.fn(),
  }
  const approveIntent = { current: null }
  const pane = (nextConv: typeof conv, modelEnabled = options.modelEnabled ?? true) => (
    <ChatPane
      conv={nextConv}
      item={options.item}
      standalone={!!options.item && !!nextConv.issue_id}
      itemFor={options.itemFor}
      modelEnabled={modelEnabled}
      actionBusy={false}
      approveIntent={approveIntent}
      detailRead={{ started: () => 0, last: null }}
      onOpenIssue={options.onOpenIssue}
      {...callbacks}
    />
  )
  const view = render(pane(conv))
  return {
    ...callbacks,
    update: (nextConv: typeof conv, modelEnabled = options.modelEnabled ?? true) => view.rerender(pane(nextConv, modelEnabled)),
  }
}

describe('ChatPane: active multi-item scope (#957)', () => {
  it('shows the exact item count, dependencies, reuse choice and one start entry bound to the round token', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r-scope-1' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(activeConv())
    expect(screen.getByTestId('active-scope')).toHaveTextContent('本次范围共 3 项工单')
    const items = screen.getByTestId('active-scope-items')
    expect(within(items).getByText('登录页记住我')).toBeInTheDocument()
    expect(within(items).getByText(/依赖 A/)).toBeInTheDocument()
    expect(within(items).getByText(/沿用 #7/)).toBeInTheDocument()
    // Exactly one start entry; the legacy single-item button stays hidden.
    expect(screen.getByTestId('start-scope-development')).toBeInTheDocument()
    expect(screen.queryByTestId('start-development')).not.toBeInTheDocument()
    await user.click(screen.getByTestId('start-scope-development'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('keeps undecided duplicate choices from enabling the start entry', () => {
    const withDupes: ActiveScopeView = {
      round: 'r-scope-1',
      scope: {
        items: [
          { local_id: 'A', title: '登录页记住我', body: '正文A', duplicates: [{ id: '7', title: '相似的旧需求' }] },
        ],
      },
    }
    renderChat(activeConv({ active_scope: withDupes }))
    expect(screen.getByText(/待选择：相似工单 #7/)).toBeInTheDocument()
    expect(screen.getByTestId('start-scope-development')).toBeDisabled()
  })

  it('stops marking an already resolved new/reuse decision as 待选择 and unblocks the start', () => {
    const resolved: ActiveScopeView = {
      round: 'r-scope-1',
      scope: {
        items: [
          { local_id: 'A', title: '登录页记住我', body: '正文A', duplicates: [{ id: '7', title: '相似的旧需求' }], decision: 'new' },
          { local_id: 'B', title: '导出按钮', body: '正文B', duplicates: [{ id: '8', title: '旧导出' }], decision: 'reuse', reuse: '8' },
        ],
      },
    }
    renderChat(activeConv({ active_scope: resolved }))
    expect(screen.queryByText(/待选择/)).not.toBeInTheDocument()
    expect(screen.getByTestId('start-scope-development')).toBeEnabled()
  })

  it('requires the exact live authorized round token: missing, mismatched or paused scope offers no start entry', () => {
    renderChat(makeConv({ active_scope: scope }))
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.getByTestId('scope-not-authorized')).toBeInTheDocument()
    cleanup()
    renderChat(makeConv({ active_scope: scope, dev_round: 'r-other' }))
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.getByTestId('scope-not-authorized')).toBeInTheDocument()
    cleanup()
    renderChat(makeConv({ active_scope: { ...scope, paused: true }, dev_round: 'r-scope-1' }))
    expect(screen.getByTestId('scope-paused')).toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.queryByTestId('scope-not-authorized')).not.toBeInTheDocument()
  })

  it('keeps the legacy single-item start button when no active scope exists', () => {
    renderChat(makeConv({ dev_round: 'r1', messages: [{ at: '', role: 'assistant', text: '需求收敛' }] }))
    expect(screen.getByTestId('start-development')).toBeInTheDocument()
    expect(screen.queryByTestId('active-scope')).not.toBeInTheDocument()
  })
})

describe('ChatPane: persisted start-group receipts (#957)', () => {
  it('renders each start group distinct with real created/reused/released counts and durable titles', () => {
    renderChat(makeConv({ active_scope: scope, start_groups: [doneGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('开工组（登录页记住我 等 3 项）')
    expect(group).toHaveTextContent('已完成')
    expect(group).toHaveTextContent('共 3 项')
    expect(group).toHaveTextContent('新建 2')
    expect(group).toHaveTextContent('沿用 1')
    expect(group).toHaveTextContent('已放行 3')
    expect(within(group).getByText('登录页记住我（#42） · 已放行')).toBeInTheDocument()
    expect(within(group).getByText(/依赖 A/)).toBeInTheDocument()
    expect(screen.queryByTestId('start-group-reason')).not.toBeInTheDocument()
  })

  it('uses durable item titles from the group receipt and never joins the current scope local IDs', () => {
    const historical: StartGroupView = {
      id: 'g-hist',
      round: 'r-old',
      revision: 90,
      phase: 'done',
      updated_at: '2025-01-01T00:00:00Z',
      items: [{ local_id: 'A', key: 'A', title: '历史项', state: 'released', issue_id: '42' }],
    }
    renderChat(makeConv({ active_scope: scope, start_groups: [historical] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('开工组（历史项）')
    expect(group).toHaveTextContent('历史项（#42） · 已放行')
    // Current scope also has local_id A titled 登录页记住我; it must not leak.
    expect(group).not.toHaveTextContent('登录页记住我')
  })

  it('shows partial counts, unknown outcomes and the interruption reason, and offers the supported resume flow', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r-scope-2' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const active: ActiveScopeView = {
      round: 'r-scope-2',
      scope: { items: scope.scope.items.concat([{ local_id: 'D', title: '多余项', body: '正文D' }]) },
    }
    renderChat(makeConv({ active_scope: active, dev_round: 'r-scope-2', start_groups: [partialGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('执行中')
    // 4 items, one withdrawn: #44 and the withdrawn #47 keep their confirmed
    // created receipts, 1 unknown, 1 pending; release shows its actual zero
    // and names the withdrawal exclusion.
    expect(group).toHaveTextContent('共 4 项')
    expect(group).toHaveTextContent('新建 2')
    expect(group).toHaveTextContent('已放行 0')
    expect(group).toHaveTextContent('待开工 1')
    expect(group).toHaveTextContent('结果未确认 1')
    expect(group).toHaveTextContent('已撤回 1（不放行）')
    // The withdrawn item keeps its confirmed receipt visible under the
    // shared 已撤回（不放行） wording and is never rendered as a release.
    expect(within(group).getByText('多余项（#47） · 已创建 · 已撤回（不放行）')).toBeInTheDocument()
    expect(screen.getByTestId('start-group-reason')).toHaveTextContent('第 2 项创建结果未确认')
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('shows live per-issue status joined from the Workspace snapshot by actual issue ID, never substituting the opening state or guessing', () => {
    const runningGroup: StartGroupView = {
      id: 'g0',
      round: 'r-scope-1',
      revision: 100,
      phase: 'running',
      reason: '第 2 项放行未确认，已确认结果保持不变',
      updated_at: '2025-01-01T00:30:00Z',
      items: [
        // No durable title: the title and live status both come from the
        // authoritative issue snapshot by actual issue ID.
        { local_id: 'A', state: 'created', issue_id: '41' },
        { local_id: 'B', state: 'pending', depends_on: ['A'] },
      ],
    }
    const liveItems = new Map<string, Item>([
      ['demo:41', makeItem({ issue: { id: '41', title: '登录页记住我', body: '' }, status: 'available' })],
    ])
    const itemFor = (project: string, issue: string) => liveItems.get(`${project}:${issue}`)
    const view = renderChat(activeConv({ start_groups: [runningGroup] }), { itemFor })
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('执行中')
    expect(group).toHaveTextContent('登录页记住我（#41） · 已创建 · 工单状态：待领取')
    // The group's own running/created opening state never stands in for
    // live issue status; a pending item without an issue has no live status.
    expect(group).not.toHaveTextContent('工单状态：进行中')
    expect(screen.getAllByTestId('start-group-item-status')).toHaveLength(1)
    // Reason is shown for any non-done phase (core keeps reason on running
    // interruptions), not only failed groups.
    expect(screen.getByTestId('start-group-reason')).toHaveTextContent('中断原因：第 2 项放行未确认')
    // The same Workspace snapshot changing updates the live status without
    // any independent polling or local inference.
    liveItems.set('demo:41', makeItem({ issue: { id: '41', title: '登录页记住我', body: '' }, status: 'running' }))
    view.update(activeConv({ start_groups: [runningGroup] }))
    expect(screen.getByTestId('start-group')).toHaveTextContent('工单状态：进行中')
    // Missing snapshot facts stay guarded with the shared 状态待确认 wording.
    liveItems.clear()
    view.update(activeConv({ start_groups: [runningGroup] }))
    expect(screen.getByTestId('start-group')).toHaveTextContent('工单状态：状态待确认')
  })

  it('resolves titles for two starts reusing the same local IDs from durable facts and issue IDs, not the current scope', () => {
    const oldGroup: StartGroupView = {
      id: 'g-old',
      round: 'r-old',
      revision: 90,
      phase: 'done',
      updated_at: '2025-01-01T00:00:00Z',
      items: [
        { local_id: 'A', state: 'released', issue_id: '42' },
        { local_id: 'B', state: 'pending' },
      ],
    }
    const newGroup: StartGroupView = {
      id: 'g-new',
      round: 'r-scope-2',
      revision: 103,
      phase: 'running',
      updated_at: '2025-01-01T03:00:00Z',
      items: [{ local_id: 'A', state: 'created', issue_id: '43' }],
    }
    const currentScope: ActiveScopeView = {
      round: 'r-scope-2',
      scope: {
        items: [
          { local_id: 'A', title: '第二次的新范围标题', body: '正文' },
          { local_id: 'B', title: '不属于旧组的当前项', body: '正文' },
        ],
      },
    }
    const items = new Map<string, Item>([
      ['demo:42', makeItem({ issue: { id: '42', title: '第一次历史标题', body: '' }, status: 'closed' })],
      ['demo:43', makeItem({ issue: { id: '43', title: '第二次开工标题', body: '' }, status: 'running' })],
      ['other:42', makeItem({ project: 'other', issue: { id: '42', title: '其他项目标题', body: '' }, status: 'closed' })],
    ])
    renderChat(
      makeConv({ active_scope: currentScope, dev_round: 'r-scope-2', start_groups: [oldGroup, newGroup] }),
      { itemFor: (project, issue) => items.get(`${project}:${issue}`) },
    )
    const groups = screen.getAllByTestId('start-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveTextContent('第一次历史标题（#42）')
    expect(groups[0]).not.toHaveTextContent('第二次的新范围标题')
    // An old unconfirmed item falls back to its own group item identity,
    // never the current scope's same-local-ID title.
    expect(groups[0]).toHaveTextContent('B · 待开工')
    expect(groups[0]).not.toHaveTextContent('不属于旧组的当前项')
    expect(groups[1]).toHaveTextContent('第二次开工标题（#43）')
    expect(groups[1]).not.toHaveTextContent('第一次历史标题')
  })

  it('opens the exact created issue through the existing Web routing for each confirmed item', async () => {
    const onOpenIssue = vi.fn()
    renderChat(makeConv({ active_scope: scope, start_groups: [doneGroup] }), {
      itemFor: (project, issue) => makeItem({ project, issue: { id: issue, title: `工单${issue}`, body: '' }, status: 'available' }),
      onOpenIssue,
    })
    const user = userEvent.setup()
    const group = screen.getByTestId('start-group')
    const buttons = within(group).getAllByTestId('start-group-open-issue')
    expect(buttons).toHaveLength(3)
    await user.click(within(group).getByRole('button', { name: '查看工单 #43' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '43')
    await user.click(within(group).getByRole('button', { name: '查看工单 #7' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '7')
  })

  it('offers no issue link for an item without an actual issue ID', () => {
    renderChat(makeConv({ active_scope: scope, start_groups: [partialGroup] }), { onOpenIssue: vi.fn() })
    const group = screen.getByTestId('start-group')
    expect(within(group).queryByRole('button', { name: '查看工单 #B' })).not.toBeInTheDocument()
    // Only the two items with real confirmed issue IDs have navigation.
    expect(within(group).getAllByTestId('start-group-open-issue')).toHaveLength(2)
  })

  it('keeps one action entry per authorized round: an incomplete current group retries and the scope panel offers no second start', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r-scope-2' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const active: ActiveScopeView = {
      round: 'r-scope-2',
      scope: { items: scope.scope.items.concat([{ local_id: 'D', title: '多余项', body: '正文D' }]) },
    }
    renderChat(makeConv({ active_scope: active, dev_round: 'r-scope-2', start_groups: [partialGroup] }))
    expect(screen.getByTestId('start-group-resume')).toBeInTheDocument()
    expect(screen.getByTestId('scope-resuming')).toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('authorizes start/retry only from the live round token: superseded and paused groups stay read-only', () => {
    const activeRound2: ActiveScopeView = {
      round: 'r-scope-2',
      scope: { items: scope.scope.items },
    }
    // Superseded failed group from an older round while the current round is
    // authorized: no retry on the old group, exactly one current start entry.
    renderChat(makeConv({ active_scope: activeRound2, dev_round: 'r-scope-2', start_groups: [{ ...partialGroup, round: 'r-old-scope' }] }))
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
    expect(screen.getByTestId('start-scope-development')).toBeEnabled()
    cleanup()
    // Paused scope: no retry and no start even though dev_round still matches.
    renderChat(makeConv({ active_scope: { ...activeRound2, paused: true }, dev_round: 'r-scope-2', start_groups: [partialGroup] }))
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.getByTestId('scope-paused')).toBeInTheDocument()
    cleanup()
    // Current incomplete group but the round token is missing (consumed or
    // expired): neither retry nor start is executable.
    renderChat(makeConv({ active_scope: activeRound2, start_groups: [partialGroup] }))
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.getByTestId('scope-not-authorized')).toBeInTheDocument()
  })

  it('disables the resume retry while the model is unavailable and while the start request is pending', async () => {
    let resolveFetch: (v: Response) => void = () => {}
    const fetchMock = vi.fn(() => new Promise<Response>((res) => { resolveFetch = res }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const conv = activeConv({
      active_scope: { round: 'r-scope-2', scope: { items: scope.scope.items } },
      dev_round: 'r-scope-2',
      start_groups: [partialGroup],
    })
    const view = renderChat(conv, { modelEnabled: false })
    expect(screen.getByTestId('start-group-resume')).toBeDisabled()
    view.update(conv, true)
    expect(screen.getByTestId('start-group-resume')).toBeEnabled()
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    // While the start request is still pending, the retry stays disabled.
    expect(screen.getByTestId('start-group-resume')).toBeDisabled()
    resolveFetch(jsonResponse({ conversation_id: 'c1', reply: '' }))
  })

  it('keeps earlier groups intact after a later overlapping start (reload shows both)', () => {
    const conv = activeConv({ start_groups: [doneGroup] })
    const chat = renderChat(conv)
    expect(screen.getAllByTestId('start-group')).toHaveLength(1)
    // A second start appends its own group; the first group's facts are unchanged.
    chat.update(activeConv({ start_groups: [doneGroup, { ...partialGroup, round: 'r-scope-1' }] }))
    const groups = screen.getAllByTestId('start-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveTextContent('开工组（登录页记住我 等 3 项）')
    expect(groups[0]).toHaveTextContent('已放行 3')
    expect(groups[1]).toHaveTextContent('开工组（登录页记住我 等 4 项）')
    expect(groups[1]).toHaveTextContent('执行中')
  })

  it('offers the same retry action for a failed current-round group under its still-valid token, with no second start entry', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r-scope-2' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const active: ActiveScopeView = { round: 'r-scope-2', scope: { items: scope.scope.items } }
    renderChat(makeConv({ active_scope: active, dev_round: 'r-scope-2', start_groups: [failedGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('已中断')
    expect(screen.getByTestId('start-group-reason')).toHaveTextContent('第 2 项受阻：依赖未满足')
    // Connector StartDevelopment accepts the retry click under the same
    // token: running resumes by facts, failed re-authorizes a fresh group.
    expect(screen.getByTestId('start-group-resume')).toBeInTheDocument()
    expect(screen.getByTestId('scope-resuming')).toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })
})

describe('ConversationList: multi-issue grouping with #957 receipts', () => {
  it("renders the conversation's verified issues as separate work groups without inferring extra ones", () => {
    const items = [
      makeItem(),
      makeItem({ issue: { id: '43', title: '导出按钮', body: '正文B' } }),
    ]
    const conv = makeConv({
      id: 'c-multi',
      issue_id: '42',
      issues: [{ id: '42' }, { id: '43' }, { id: '7' }],
      active_scope: scope,
      start_groups: [doneGroup],
    })
    render(
      <ConversationList
        conversations={[conv]}
        itemOf={(c) => items.find((i) => i.issue.id === c.issue_id)}
        itemFor={(_project, issue) => items.find((i) => i.issue.id === issue)}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled
      />,
    )
    const entry = screen.getByRole('listitem')
    // Groups are collapsed by default; expanding shows each server-verified
    // association as its own group. Receipts never invent a fourth group and
    // #7 (no desk item) says its status is unknown instead of guessing.
    fireEvent.click(within(entry).getByRole('button', { name: /展开 .* 的开工分组/ }))
    const groups = within(entry).getByRole('list', { name: /的开工分组/ })
    const groupEntries = within(groups).getAllByRole('listitem')
    expect(groupEntries).toHaveLength(3)
    expect(within(groupEntries[0]).getByText(/登录页记住我/)).toBeInTheDocument()
    expect(within(groupEntries[1]).getByText(/导出按钮/)).toBeInTheDocument()
    expect(within(groupEntries[2]).getByText('#7')).toBeInTheDocument()
    expect(within(groupEntries[2]).getByText('状态未知')).toBeInTheDocument()
  })
})

it('distinguishes a requested hold from a verified hold without counting a release', () => {
  const active = { ...scope, scope: { ...scope.scope, items: [{ ...scope.scope.items[0], keep_ignored: true }] } }
  const group: StartGroupView = { ...doneGroup, items: [{ ...doneGroup.items[0], state: 'created', kept_ignored: true }] }
  renderChat(makeConv({ active_scope: active, start_groups: [group] }))
  expect(screen.getByTestId('active-scope-items')).toHaveTextContent('建单后保留忽略')
  expect(screen.getByTestId('start-group')).toHaveTextContent('已按要求保留忽略')
  expect(screen.getByTestId('start-group')).toHaveTextContent('已放行 0')
})
