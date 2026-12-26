import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import type { Item } from './api/types'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// #841 regression: a same-conversation question/body refresh must not close
// the team dialog or the member detail the user is viewing. Only a real
// selection change closes the team dialog.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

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

const members = Array.from({ length: 8 }, (_, index) => ({
  id: `worker-${index}`,
  session: 's1',
  role: 'worker',
}))

function collaboration(issue: string) {
  return {
    project: 'demo',
    issue,
    active_session: 's1',
    members,
    runtime: {
      first_start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's1' },
      runs: [
        {
          session: 's1',
          start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's1' },
          seconds: 30,
        },
      ],
      members,
    },
    review: { rounds: [], ready: false },
  }
}

describe('#841 team dialog lifecycle on same-selection refresh', () => {
  it('keeps the open member detail when an answered question refreshes with a failed discussion read, and closes on a real switch', async () => {
    stubWide()
    const item42 = makeItem({
      project: 'demo',
      issue: { id: '42', title: 'Review target', body: '正文' },
      status: 'running',
      question_id: 'q1',
    })
    const item43 = makeItem({
      project: 'demo',
      issue: { id: '43', title: '另一张工单', body: '另一张正文' },
      status: 'running',
    })
    const conv42 = makeConv({ id: 'c42', project: 'demo', issue_id: '42' })
    const conv43 = makeConv({ id: 'c43', project: 'demo', issue_id: '43' })
    const cleared42: Item = { ...item42 }
    delete cleared42.question_id

    let failed42 = false
    let collabCalls = 0
    let opened43 = false
    let markPosted = () => {}
    const posted = new Promise<void>((resolve) => {
      markPosted = resolve
    })
    let releaseAnswer = () => {}
    const answerResponse = new Promise<void>((resolve) => {
      releaseAnswer = resolve
    })

    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = new URL(path, 'http://localhost')
        if (url.pathname === '/api/projects') return jsonResponse({ projects: ['demo'], model_enabled: true })
        if (url.pathname === '/api/status') return jsonResponse({ projects: [] })
        if (url.pathname === '/api/conversations') return jsonResponse({ conversations: [conv42, conv43] })
        if (url.pathname === '/api/conversations/c42') return jsonResponse(conv42)
        if (url.pathname === '/api/conversations/c43') {
          opened43 = true
          return jsonResponse(conv43)
        }
        if (url.pathname === '/api/items') {
          return jsonResponse({ items: [failed42 ? cleared42 : item42, item43] })
        }
        if (url.pathname === '/api/issues/discussion') {
          const issue = url.searchParams.get('issue')
          if (issue === '42') {
            if (failed42) return jsonResponse({ error: 'discussion offline' }, 503)
            return jsonResponse({
              item: item42,
              messages: [
                {
                  at: '2025-01-01T01:00:00Z',
                  role: 'lead',
                  text: 'Question',
                  request_id: 'q1',
                  options: ['Answer'],
                },
              ],
            })
          }
          if (issue === '43') return jsonResponse({ item: item43, messages: [] })
        }
        if (url.pathname === '/api/logs/collaboration') {
          const issue = url.searchParams.get('issue') ?? ''
          if (issue === '42') collabCalls++
          return jsonResponse(collaboration(issue))
        }
        if (url.pathname === '/api/actions') {
          markPosted()
          await answerResponse
          failed42 = true
          return jsonResponse({ ok: true })
        }
        throw new Error(`unexpected fetch: ${path}`)
      }),
    )

    const user = userEvent.setup()
    render(<Workspace />)
    // First mount waits on /api/items; under a loaded full-suite run the
    // response can exceed the 1s default, so give the initial wait a bound
    // wider than the fetch, not the assertion (see lead-ef50ca6b run).
    await user.click(await screen.findByRole('button', { name: /#42 Review target/ }, { timeout: 10000 }))
    await user.click(await screen.findByRole('button', { name: 'Answer' }))
    await posted

    // While the answer response waits, open the team dialog of this ticket
    // and its eighth member.
    await user.click(screen.getByRole('button', { name: '查看团队详情' }))
    const dialog = await screen.findByRole('dialog', { name: /团队详情/ })
    await user.click(await within(dialog).findByRole('button', { name: /worker-7/ }))
    await waitFor(() => expect(screen.getByRole('dialog', { name: /成员详情/ })).toBeInTheDocument())
    expect(screen.getByRole('dialog', { name: /成员详情/ })).toHaveTextContent('worker-7')
    expect(collabCalls).toBe(1)

    releaseAnswer()
    // The accepted answer refreshes the same conversation: the discussion
    // read fails locally and the list clears question_id. The open member
    // detail survives because the real selection did not change.
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Answer' })).not.toBeInTheDocument())
    expect(await screen.findByTestId('option-stale-notice')).toHaveTextContent('原问题已刷新')
    expect(screen.getByText(/读取工单讨论失败（demo #42）/)).toBeInTheDocument()
    expect(screen.getByRole('dialog', { name: /成员详情/ })).toHaveTextContent('worker-7')
    expect(collabCalls).toBe(1)

    // A real selection change still closes the dialog.
    fireEvent.click(screen.getByRole('button', { name: /#43 另一张工单/ }))
    await waitFor(() => expect(opened43).toBe(true))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /成员详情/ })).toBeNull())
    expect(screen.queryByRole('dialog', { name: /团队详情/ })).toBeNull()
  })
})
