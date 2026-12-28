import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import ConversationList from './components/ConversationList'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem } from './test/helpers'
import type { ActiveScopeView, StartGroupView } from './api/types'

// Issue #957 Web acceptance: multi-item scope presentation with exactly one
// start entry, persisted distinct start-group receipts with real numbers,
// and no regression of the legacy single-item start button.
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

const doneGroup: StartGroupView = {
  id: 'g1',
  round: 'r-scope-1',
  revision: 101,
  phase: 'done',
  updated_at: '2025-01-01T01:00:00Z',
  items: [
    { local_id: 'A', state: 'released', issue_id: '42', depends_on: [] },
    { local_id: 'B', state: 'released', issue_id: '43', depends_on: ['A'] },
    { local_id: 'C', state: 'released', issue_id: '7', reused: true },
  ],
}

const partialGroup: StartGroupView = {
  id: 'g2',
  round: 'r-scope-2',
  revision: 102,
  phase: 'failed',
  reason: '第 2 项创建结果未确认，已停止后续写入',
  updated_at: '2025-01-01T02:00:00Z',
  items: [
    { local_id: 'A', state: 'created', issue_id: '44' },
    { local_id: 'B', state: 'unknown' },
    { local_id: 'C', state: 'pending', depends_on: ['A'] },
    { local_id: 'D', state: 'created', issue_id: '47', withdrawn: true },
  ],
}

function renderChat(conv = makeConv(), item?: ReturnType<typeof makeItem>) {
  const callbacks = {
    onRefresh: vi.fn(), readIntakeSnapshot: vi.fn(), onActionBusyChange: vi.fn(), onConflict: vi.fn(), onApprovalError: vi.fn(), onLocate: vi.fn(),
  }
  const approveIntent = { current: null }
  const pane = (nextConv: typeof conv) => (
    <ChatPane
      conv={nextConv}
      item={item}
      modelEnabled
      actionBusy={false}
      approveIntent={approveIntent}
      detailRead={{ started: () => 0, last: null }}
      {...callbacks}
    />
  )
  const view = render(pane(conv))
  return {
    ...callbacks,
    update: (nextConv: typeof conv) => view.rerender(pane(nextConv)),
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
    renderChat(makeConv({ active_scope: scope }))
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
    renderChat(makeConv({ active_scope: withDupes }))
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
    renderChat(makeConv({ active_scope: resolved }))
    expect(screen.queryByText(/待选择/)).not.toBeInTheDocument()
    expect(screen.getByTestId('start-scope-development')).toBeEnabled()
  })

  it('renders a paused scope without any start entry', () => {
    renderChat(makeConv({ active_scope: { ...scope, paused: true } }))
    expect(screen.getByTestId('scope-paused')).toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.queryByTestId('start-development')).not.toBeInTheDocument()
  })

  it('keeps the legacy single-item start button when no active scope exists', () => {
    renderChat(makeConv({ dev_round: 'r1', messages: [{ at: '', role: 'assistant', text: '需求收敛' }] }))
    expect(screen.getByTestId('start-development')).toBeInTheDocument()
    expect(screen.queryByTestId('active-scope')).not.toBeInTheDocument()
  })
})

describe('ChatPane: persisted start-group receipts (#957)', () => {
  it('renders each start group distinct with real created/reused/released counts', () => {
    renderChat(makeConv({ active_scope: scope, start_groups: [doneGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('开工组（登录页记住我 等 3 项）')
    expect(group).toHaveTextContent('已完成')
    expect(group).toHaveTextContent('共 3 项')
    // Newly created and reused are distinguished; actual issue IDs stay.
    expect(group).toHaveTextContent('新建 2')
    expect(group).toHaveTextContent('沿用 1')
    expect(group).toHaveTextContent('已放行 3')
    expect(within(group).getByText('登录页记住我（#42） · 已放行')).toBeInTheDocument()
    expect(within(group).getByText(/依赖 A/)).toBeInTheDocument()
    expect(screen.queryByTestId('start-group-reason')).not.toBeInTheDocument()
  })

  it('shows partial counts, unknown outcomes and the interruption reason, and offers the supported resume flow', async () => {
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/conversations/start')
      expect(JSON.parse(String(init?.body))).toEqual({ conversation_id: 'c1', round: 'r-scope-2' })
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderChat(makeConv({ active_scope: { round: 'r-scope-2', scope: { items: scope.scope.items.concat([{ local_id: 'D', title: '多余项', body: '正文D' }]) } }, start_groups: [partialGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('已中断')
    // 4 items, one withdrawn: #44 and the withdrawn #47 keep their confirmed
    // created receipts, 1 unknown, 1 pending; release shows its actual zero
    // and names the withdrawal exclusion.
    expect(group).toHaveTextContent('共 4 项')
    expect(group).toHaveTextContent('新建 2')
    expect(group).toHaveTextContent('已放行 0')
    expect(group).toHaveTextContent('等待执行 1')
    expect(group).toHaveTextContent('结果未确认 1')
    expect(group).toHaveTextContent('已撤回 1（不参与放行）')
    // The withdrawn item keeps its confirmed receipt visible but is never
    // rendered as a release success.
    expect(within(group).getByText('多余项（#47） · 已创建 · 已撤回，不参与放行')).toBeInTheDocument()
    expect(screen.getByTestId('start-group-reason')).toHaveTextContent('第 2 项创建结果未确认')
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('shows live running progress per actual issue identity', () => {
    const runningGroup: StartGroupView = {
      id: 'g0',
      round: 'r-scope-1',
      revision: 100,
      phase: 'running',
      updated_at: '2025-01-01T00:30:00Z',
      items: [
        { local_id: 'A', state: 'created', issue_id: '41' },
        { local_id: 'B', state: 'pending', depends_on: ['A'] },
      ],
    }
    renderChat(makeConv({ active_scope: scope, start_groups: [runningGroup] }))
    const group = screen.getByTestId('start-group')
    expect(group).toHaveTextContent('执行中')
    expect(group).toHaveTextContent('登录页记住我（#41） · 已创建')
    expect(within(group).getByText('导出按钮 · 等待执行 · 依赖 A')).toBeInTheDocument()
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
  })

  it('keeps one action entry per round: the recoverable group resumes and the scope panel offers no second start', () => {
    renderChat(makeConv({ active_scope: { round: 'r-scope-2', scope: { items: scope.scope.items.concat([{ local_id: 'D', title: '多余项', body: '正文D' }]) } }, start_groups: [partialGroup] }))
    expect(screen.getByTestId('start-group-resume')).toBeInTheDocument()
    expect(screen.getByTestId('scope-resuming')).toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
  })

  it('offers no actionable retry for a paused or superseded failed group', () => {
    // Superseded round: the failed group belongs to an older round token.
    renderChat(makeConv({ active_scope: scope, start_groups: [partialGroup] }))
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
    expect(screen.getByTestId('start-scope-development')).toBeEnabled()
    cleanup()
    // Paused scope: no resume anywhere and no start entry either.
    renderChat(makeConv({ active_scope: { round: 'r-scope-2', scope: { items: scope.scope.items }, paused: true }, start_groups: [partialGroup] }))
    expect(screen.queryByTestId('start-group-resume')).not.toBeInTheDocument()
    expect(screen.queryByTestId('start-scope-development')).not.toBeInTheDocument()
    expect(screen.getByTestId('scope-paused')).toBeInTheDocument()
  })

  it('disables the resume retry while the model is unavailable and while the start request is pending', async () => {
    let resolveFetch: (v: Response) => void = () => {}
    const fetchMock = vi.fn(() => new Promise<Response>((res) => { resolveFetch = res }))
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const conv = makeConv({ active_scope: { round: 'r-scope-2', scope: { items: scope.scope.items } }, start_groups: [partialGroup] })
    const pane = (nextConv: typeof conv, modelEnabled: boolean) => (
      <ChatPane
        conv={nextConv}
        modelEnabled={modelEnabled}
        actionBusy={false}
        approveIntent={{ current: null }}
        detailRead={{ started: () => 0, last: null }}
        onRefresh={vi.fn()} readIntakeSnapshot={vi.fn()} onActionBusyChange={vi.fn()} onConflict={vi.fn()} onApprovalError={vi.fn()} onLocate={vi.fn()}
      />
    )
    const view = render(pane(conv, false))
    expect(screen.getByTestId('start-group-resume')).toBeDisabled()
    view.rerender(pane(conv, true))
    expect(screen.getByTestId('start-group-resume')).toBeEnabled()
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
    // While the start request is still pending, the retry stays disabled.
    expect(screen.getByTestId('start-group-resume')).toBeDisabled()
    resolveFetch(jsonResponse({ conversation_id: 'c1', reply: '' }))
  })

  it('keeps earlier groups intact after a later overlapping start (reload shows both)', () => {
    const conv = makeConv({ active_scope: scope, start_groups: [doneGroup] })
    const chat = renderChat(conv)
    expect(screen.getAllByTestId('start-group')).toHaveLength(1)
    // A second start appends its own group; the first group's facts are unchanged.
    chat.update(makeConv({ active_scope: scope, start_groups: [doneGroup, partialGroup] }))
    const groups = screen.getAllByTestId('start-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveTextContent('开工组（登录页记住我 等 3 项）')
    expect(groups[0]).toHaveTextContent('已放行 3')
    expect(groups[1]).toHaveTextContent('开工组（登录页记住我 等 3 项）')
    expect(groups[1]).toHaveTextContent('已中断')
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
