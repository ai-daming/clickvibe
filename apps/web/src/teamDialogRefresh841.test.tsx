import { useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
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
  it('keeps a paused discussion clock when an older running list response arrives', async () => {
    stubWide()
    const start = new Date(Date.now() - 120_000).toISOString()
    const running = makeItem({
      project: 'demo', issue: { id: '42', title: 'Review target', body: '' },
      status: 'running', run_seconds: 600, run_started_at: start,
    })
    const waiting: Item = {
      ...running, question_id: 'q1', run_seconds: 660, run_started_at: undefined,
    }
    const conv = makeConv({ id: 'c42', project: 'demo', issue_id: '42' })
    let sendOldList!: (response: Response) => void
    const oldList = new Promise<Response>((resolve) => { sendOldList = resolve })
    let listRequests = 0
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      const url = new URL(path, 'http://localhost')
      switch (url.pathname) {
        case '/api/projects': return jsonResponse({ projects: ['demo'], model_enabled: true })
        case '/api/conversations': return jsonResponse({ conversations: [conv] })
        case '/api/conversations/c42': return jsonResponse(conv)
        case '/api/items/runtime': return jsonResponse({ items: [] })
        case '/api/items':
          listRequests++
          return oldList
        case '/api/issues/discussion': return jsonResponse({ item: waiting, messages: [] })
        case '/api/logs/collaboration': return jsonResponse(collaboration('42'))
        case '/api/status': return jsonResponse({ projects: [] })
        default: throw new Error(`unexpected fetch: ${path}`)
      }
    }))
    // #1145: the team rail reads on the exact (project, issue) standalone
    // ticket page; the shell consumes the focus like the real App.
    function FocusDesk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({ project: 'demo', issue: '42', nonce: 1 })
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<FocusDesk />)
    const rail = await screen.findByTestId('team-rail-summary')
    await waitFor(() => expect(rail).toHaveTextContent('11 分钟'))
    await act(async () => sendOldList(jsonResponse({ items: [running] })))
    expect(rail).toHaveTextContent('11 分钟')
    fireEvent.click(screen.getByRole('button', { name: '查看团队详情' }))
    expect(await screen.findByTestId('team-dialog-summary')).toHaveTextContent('11 分钟')
    fireEvent.mouseDown(screen.getByTestId('team-dialog-backdrop'))
    fireEvent.click(screen.getByRole('button', { name: '工单列表' }))
    const row = await screen.findByTestId('ops-item-demo-42')
    expect(within(row).getByTestId('run-cell')).toHaveTextContent('11m')
  })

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
    // #1145: enter the exact (project, issue) standalone ticket work page.
    function FocusDesk() {
      const [focus, setFocus] = useState<{ project: string; issue: string; nonce: number } | null>({ project: 'demo', issue: '42', nonce: 1 })
      return <Workspace focusIssue={focus} onFocusConsumed={() => setFocus(null)} />
    }
    render(<FocusDesk />)
    // Both the chat timeline and the ticket detail pane legally render an
    // option button; scope to the chat intent like questionOptions833/837.
    const chat = within(await screen.findByRole('region', { name: '对话' }))
    await user.click(await chat.findByRole('button', { name: 'Answer' }))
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
    await waitFor(() => expect(chat.queryByRole('button', { name: 'Answer' })).not.toBeInTheDocument())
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
