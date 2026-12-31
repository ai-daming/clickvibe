import { afterEach, describe, expect, it, vi, type MockInstance } from 'vitest'
import { act, cleanup, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

// Issue #953 · targeted regression for the shared per-(project+issue) fact
// selection (itemFacts): the work-start groups, the standalone legacy entry
// (itemOf) and the original conversation todos (itemFor) must resolve the
// same facts, so
// 1. after a failed discussion refresh, a newer items list overrides the
//    stale detail question (a processed ticket never shows a pending
//    question again), and
// 2. ticket isolation holds: one ticket's detail read never answers another
//    ticket's group/todo, and an item of another project never answers a
//    group of the current one.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
})

function stub(
  conv: ConvView,
  items: Item[],
  discussion: () => Promise<Response>,
): ReturnType<typeof vi.fn> {
  return vi.fn(async (path: string) => {
    if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items })
    if (path.includes(conv.id)) return jsonResponse(conv)
    if (path.startsWith('/api/issues/discussion')) return await discussion()
    throw new Error('unexpected fetch: ' + path)
  })
}

function waitingItem(issue = '42', question = '登录态用哪种存储？'): Item {
  return makeItem({
    issue: { id: issue, title: '工单 ' + issue, body: '' },
    status: 'needs_input',
    question_id: 'q-' + issue,
    result: { kind: 'needs_input', question, wait_id: 'q-' + issue, detail: '请确认' },
  })
}

function processedItem(issue = '42'): Item {
  return makeItem({
    issue: { id: issue, title: '工单 ' + issue, body: '' },
    status: 'available',
  })
}

// Grabs the most recent callback registered for each poll period and runs
// it once: 30000ms = desk list/items refresh, 5000ms = discussion reread.
async function runPolls(spy: MockInstance<(handler: TimerHandler, timeout?: number) => number>): Promise<void> {
  const run = async (ms: number) => {
    const tick = spy.mock.calls.filter(([, period]) => period === ms).pop()?.[0]
    if (typeof tick !== 'function') throw new Error('Missing ' + ms + 'ms polling callback')
    await act(async () => {
      await tick()
    })
  }
  await run(30000)
  await run(5000)
}

describe('itemFacts953: the shared per-ticket fact selection', () => {
  it('a failed discussion refresh lets the newer items list override the stale detail question', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const items = [waitingItem('42')]
    let discussionReads = 0
    const intervalSpy = vi.spyOn(window, 'setInterval')
    const fetchMock = stub(conv, items, async () => {
      discussionReads++
      if (discussionReads === 1) {
        return jsonResponse({ ...conv, item: waitingItem('42'), messages: [] })
      }
      // The issue discussion reread fails after the detail landed.
      throw new TypeError('Failed to fetch')
    })
    vi.stubGlobal('fetch', fetchMock)
    try {
      // #1145: the conversation todos of the exact ticket live on the
      // standalone (project, issue) ticket page.
      render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
      // The detail read answered with the pending question.
      expect(await screen.findByTestId('conv-todo-question-42')).toHaveTextContent('登录态用哪种存储？')
      // The desk list refreshes to a processed ticket, then the discussion
      // reread fails. The newer list must win: no resurrected question.
      items[0] = processedItem('42')
      await runPolls(intervalSpy)
      expect(screen.queryByTestId('conv-todo-question-42')).toBeNull()
      expect(screen.getByTestId('conv-todo-42')).toHaveTextContent('该工单当前没有待答问题')
    } finally {
      intervalSpy.mockRestore()
    }
  })

  it('ticket isolation: another ticket\'s detail never answers this group, and another project\'s item never enters', async () => {
    const conv = makeConv({ id: 'c1', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
    // Only another project knows a ticket #7 — it must never answer the
    // demo #7 group. Demo #42 has no desk item at all before the detail.
    const items = [{ ...waitingItem('7', '其他项目的问题'), project: 'other' }]
    const intervalSpy = vi.spyOn(window, 'setInterval')
    const fetchMock = stub(
      conv,
      items,
      async () => jsonResponse({ ...conv, item: waitingItem('42', '工单四十二的问题'), messages: [] }),
    )
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    try {
      render(<Workspace />)
      const row = await vi.waitFor(() => {
        const row = screen
          .getAllByRole('button')
          .find((b) => (b.getAttribute('title') ?? '').startsWith('#42'))
        if (!row) throw new Error('conversation row #42 not rendered yet')
        return row
      })
      await user.click(row)
      // #1145: the row is a pure intake entry; continue to the ticket page
      // through its read-only record.
      await user.click(await screen.findByRole('button', { name: '关联工单 #42，查看工单' }))
      // The displayed ticket's detail supplements only its own ticket.
      expect(await screen.findByTestId('conv-todo-question-42')).toHaveTextContent('工单四十二的问题')
      // Ticket #7's group stays empty: no cross-ticket, no cross-project leak.
      expect(screen.queryByTestId('conv-todo-question-7')).toBeNull()
      expect(screen.getByTestId('conv-todo-7')).toHaveTextContent('该工单当前没有待答问题')
    } finally {
      intervalSpy.mockRestore()
    }
  })
})
