import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/react'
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
  revision: 'rev-1',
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
  revision: 'rev-2',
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
    expect(group).toHaveTextContent('开工组 g1')
    expect(group).toHaveTextContent('已完成')
    expect(group).toHaveTextContent('共 3 项')
    expect(group).toHaveTextContent('已建/沿用 3')
    expect(group).toHaveTextContent('已放行 3')
    expect(within(group).getByText('#42 · 已放行')).toBeInTheDocument()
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
    // 4 items, one withdrawn: 44 created, 1 unknown, 1 pending, 1 withdrawn.
    expect(group).toHaveTextContent('共 4 项')
    expect(group).toHaveTextContent('已建/沿用 1')
    expect(group).toHaveTextContent('等待执行 1')
    expect(group).toHaveTextContent('结果未确认 1')
    expect(group).toHaveTextContent('已撤回 1')
    // The withdrawn item is never rendered as a success.
    expect(within(group).getByText(/已撤回，不参与放行/)).toBeInTheDocument()
    expect(screen.getByTestId('start-group-reason')).toHaveTextContent('第 2 项创建结果未确认')
    await user.click(screen.getByTestId('start-group-resume'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })

  it('keeps earlier groups intact after a later overlapping start (reload shows both)', () => {
    const conv = makeConv({ active_scope: scope, start_groups: [doneGroup] })
    const chat = renderChat(conv)
    expect(screen.getAllByTestId('start-group')).toHaveLength(1)
    // A second start appends its own group; the first group's facts are unchanged.
    chat.update(makeConv({ active_scope: scope, start_groups: [doneGroup, partialGroup] }))
    const groups = screen.getAllByTestId('start-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveTextContent('开工组 g1')
    expect(groups[0]).toHaveTextContent('已放行 3')
    expect(groups[1]).toHaveTextContent('开工组 g2')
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
