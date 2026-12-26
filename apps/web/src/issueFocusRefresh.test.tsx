import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useCallback, useState } from 'react'
import Workspace from './components/Workspace'
import type { FocusIssue } from './components/ops/contracts'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeItem, projectsResponse } from './test/helpers'

// Regression test for the round-12 review finding: the ops jump into a
// conversation-less development dialog (openIssueDiscussion) must record the
// target in selectedIdRef/displayedIdRef, like openConv does. Otherwise, once
// the real App consumes focusIssue, refreshSelected's guard drops the
// re-read: the just-sent comment never appears, and onConflict /
// onApprovalError notices are silently dropped.
//
// AppLike reproduces the real App's contract: focusIssue is stateful and is
// cleared once the jump is consumed.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

function AppLike({ initial }: { initial: FocusIssue }) {
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(initial)
  const focusConsumed = useCallback(() => setFocusIssue(null), [])
  return <Workspace focusIssue={focusIssue} onFocusConsumed={focusConsumed} />
}

describe('issueTarget refresh after focus consumed', () => {
  it('re-reads the discussion after sending once the focus is consumed', async () => {
    const user = userEvent.setup()
    const messages = [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: 'Lead 提问' }]
    const discussionCalls: number[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === '/api/projects') return jsonResponse(projectsResponse())
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items?project=demo') return jsonResponse({ items: [] })
        if (path.startsWith('/api/issues/discussion?project=demo&issue=99')) {
          discussionCalls.push(Date.now())
          return jsonResponse({
            id: '',
            project: 'demo',
            issue_id: '99',
            messages,
            item: makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' }),
          })
        }
        if (path === '/api/conversations/talk') {
          messages.push({ at: '2025-01-01T02:00:00Z', role: 'user', text: '请补充验收标准' })
          return jsonResponse({ conversation_id: 'dev-1', reply: '' })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<AppLike initial={{ project: 'demo', issue: '99', nonce: 1 }} />)
    await user.type(await screen.findByLabelText('需求讨论输入框'), '请补充验收标准')
    const before = discussionCalls.length
    await user.click(screen.getByRole('button', { name: '发送' }))

    // The just-sent comment only appears if the discussion is re-read.
    expect(await screen.findByText('请补充验收标准', {}, { timeout: 2000 })).toBeInTheDocument()
    expect(discussionCalls.length).toBeGreaterThan(before)
  })
})
