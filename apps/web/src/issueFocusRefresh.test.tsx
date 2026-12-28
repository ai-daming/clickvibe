import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useCallback, useState } from 'react'
import Workspace from './components/Workspace'
import type { FocusIssue } from './components/ops/contracts'
import { jsonResponse, makeItem, projectsResponse } from './test/helpers'

// Regression test for the round-12 review finding, updated for #953: the
// ops jump into a conversation-less ticket (focusIssue) opens the standalone
// ticket detail, and after the jump is consumed an explicit TicketNote send
// must still be followed by a re-read of the detail's own reads — otherwise
// the delivered note and the Lead's reply never appear in the detail.
//
// AppLike reproduces the real App's contract: focusIssue is stateful and is
// cleared once the jump is consumed.

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

const advance = (ms = 0) => act(() => vi.advanceTimersByTimeAsync(ms))

function AppLike({ initial }: { initial: FocusIssue }) {
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(initial)
  const focusConsumed = useCallback(() => setFocusIssue(null), [])
  return <Workspace focusIssue={focusIssue} onFocusConsumed={focusConsumed} />
}

describe('issueTarget refresh after focus consumed', () => {
  it('re-reads the ticket detail after the note is sent once the focus is consumed', async () => {
    const messages = [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: 'Lead 提问' }] as Array<{ at: string; role: string; text: string }>
    const posts: Array<Record<string, unknown>> = []
    const discussionCalls: number[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path === '/api/projects') return jsonResponse(projectsResponse())
        if (path === '/api/conversations') return jsonResponse({ conversations: [] })
        if (path === '/api/items?project=demo' || path === '/api/items') {
          return jsonResponse({ items: [makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' })] })
        }
        if (path.startsWith('/api/issues/discussion?project=demo&issue=99')) {
          discussionCalls.push(Date.now())
          // Source-less snapshot: no backing conversation id, so the real
          // direct entry is the standalone ticket detail.
          return jsonResponse({
            project: 'demo',
            issue_id: '99',
            messages,
            item: makeItem({ issue: { id: '99', title: '历史工单', body: '' }, status: 'running' }),
          })
        }
        if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
        if (path.startsWith('/api/logs/collaboration')) {
          return jsonResponse({ project: 'demo', issue: '99', members: [], review: { rounds: [], ready: false } })
        }
        if (path === '/api/conversations/talk') {
          posts.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
          messages.push({ at: '2025-01-01T02:00:00Z', role: 'user', text: '请补充验收标准' })
          return jsonResponse({ conversation_id: 'dev-1', reply: '' })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<AppLike initial={{ project: 'demo', issue: '99', nonce: 1 }} />)
    await advance()
    // The real direct-entry behavior for a source-less ticket: the
    // standalone detail, not a talk composer.
    expect(screen.getByTestId('ticket-detail')).toBeInTheDocument()
    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #99')

    // The explicit note goes out on the issue-comment branch...
    fireEvent.change(within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容'), { target: { value: '请补充验收标准' } })
    const before = discussionCalls.length
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await advance()
    expect(screen.getByTestId('ticket-detail-comments')).toHaveTextContent('请补充验收标准')

    // ...and only appears because the detail re-read after the send —
    // the regression point: consuming the focus must not drop the read.
    expect(discussionCalls.length).toBeGreaterThan(before)
    expect(posts).toHaveLength(1)
    expect(posts[0]).toMatchObject({ project: 'demo', issue: '99', text: '请补充验收标准' })
    expect(posts[0]).not.toHaveProperty('conversation_id')
  })
})
