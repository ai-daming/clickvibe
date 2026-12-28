import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ActiveScopeView, ConvView, Item, StartGroupView } from './api/types'

// Issue #957 Web integration: on the real Workspace entry, a start group's
// per-issue live status joins the existing authoritative ticket snapshot
// (/api/items + detail itemFacts) by project + actual issue ID, and the
// item link selects the exact created issue through the existing ticket
// routing (including a second associated issue whose conversation differs).

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

const items: Item[] = [
  makeItem({ issue: { id: '42', title: '登录页记住我', body: '正文A' }, status: 'available' }),
  makeItem({ issue: { id: '43', title: '导出按钮', body: '正文B' }, status: 'running' }),
  makeItem({ issue: { id: '7', title: '移动端适配', body: '正文C' }, status: 'closed' }),
]

const activeScope: ActiveScopeView = {
  round: 'r-scope-2',
  scope: {
    items: [
      { local_id: 'A', title: '当前范围标题A', body: '正文A' },
      { local_id: 'B', title: '当前范围标题B', body: '正文B', depends_on: ['A'] },
    ],
  },
}

// Previous group local IDs overlap the current scope, and it carries no
// durable item titles: titles/status must come from actual issue IDs in
// the Workspace snapshot, never from the current scope's local IDs.
const group: StartGroupView = {
  id: 'g-w1',
  round: 'r-scope-2',
  revision: 7,
  phase: 'running',
  updated_at: '2025-01-01T01:00:00Z',
  items: [
    { local_id: 'A', state: 'created', issue_id: '42', depends_on: [] },
    { local_id: 'B', state: 'created', issue_id: '43', depends_on: ['A'] },
    { local_id: 'C', state: 'released', issue_id: '7', reused: true },
  ],
}

function stubFetch(conv: ConvView) {
  return vi.fn(async (path: string) => {
    const url = path.split('?')[0]
    if (url === '/api/status') return jsonResponse({ projects: [] })
    if (url === '/api/projects') return jsonResponse(projectsResponse())
    if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
    if (url === '/api/items') return jsonResponse({ items })
    if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
    if (url === '/api/issues/discussion') {
      const issue = new URLSearchParams(path.split('?')[1]).get('issue') ?? ''
      return jsonResponse({
        project: 'demo',
        issue_id: issue,
        item: items.find((i) => i.issue.id === issue),
        messages: [],
      })
    }
    if (url === '/api/logs') return jsonResponse({ events: [] })
    if (url === '/api/logs/collaboration') {
      return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
    }
    throw new Error('unexpected fetch: ' + path)
  })
}

describe('Workspace #957 start-group live status and exact issue navigation', () => {
  it('joins live per-issue status from the Workspace ticket snapshot and opens the exact created issue', async () => {
    const conv = makeConv({
      id: 'c-scope',
      issue_id: '42',
      issues: [{ id: '42' }, { id: '43' }, { id: '7' }],
      active_scope: activeScope,
      dev_round: 'r-scope-2',
      start_groups: [group],
    })
    vi.stubGlobal('fetch', stubFetch(conv))
    const user = userEvent.setup()
    render(<Workspace />)
    await flushInitialLoad()
    await user.click((await screen.findAllByRole('button', { name: /#42 登录页记住我/ }))[0])
    const groupCard = await screen.findByTestId('start-group')
    // Titles and live statuses come from /api/items by project + issue ID,
    // not the current scope's local-ID titles (local IDs overlap).
    expect(groupCard).toHaveTextContent('登录页记住我（#42） · 已创建 · 工单状态：待领取')
    expect(groupCard).toHaveTextContent('导出按钮（#43） · 已创建 · 依赖 A · 工单状态：进行中')
    expect(groupCard).toHaveTextContent('移动端适配（#7） · 已放行 · 工单状态：已关闭')
    expect(groupCard).not.toHaveTextContent('当前范围标题A')
    expect(groupCard).not.toHaveTextContent('当前范围标题B')

    // Clicking the created issue opens that exact ticket's standalone detail
    // through the existing Workspace routing (second linked issue).
    await user.click(within(groupCard).getByRole('button', { name: '查看工单 #43' }))
    await screen.findByTestId('ticket-detail')
    await waitFor(() => expect(screen.getByTestId('ticket-detail-goal')).toHaveTextContent('导出按钮'))
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #43 · 导出按钮')
  })
})
