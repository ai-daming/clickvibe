import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useCallback, useState } from 'react'
import Workspace from './components/Workspace'
import type { FocusIssue } from './components/ops/contracts'
import type { ProjectRoute } from './consoleRoute'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item } from './api/types'

// #953: the real second-ticket entry gap. focusIssue/openItem only matched
// conversations by their own issue_id, and Connector's
// GET /api/issues/discussion names a conversation id only for the primary
// issue — so a direct/desk entry naming a second linked ticket fell into
// the source-less detail and could never return to the original
// conversation. The fix addresses by the #952 server-verified associations
// the conversation list already carries: the exact second ticket's
// standalone detail opens over its associated conversation (quote-back and
// 返回原会话 land on the correct original conversation), the direct address
// keeps naming the entry's ticket, and the drafts and legacy source-less
// entries keep their existing behaviour. Real response shapes throughout:
// the second ticket's discussion snapshot carries NO conversation id; the
// association lives only in the conversation list.

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

import { cleanup } from '@testing-library/react'

// AppLike reproduces the real App contract: focusIssue is stateful and is
// cleared once the jump is consumed; explicit navigation publishes the
// project route the shell then owns (#1135).
function AppLike({ initial, onLink }: { initial: FocusIssue; onLink?: (route: ProjectRoute) => void }) {
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(initial)
  const focusConsumed = useCallback(() => setFocusIssue(null), [])
  const onProjectNavigate = useCallback(
    (route: ProjectRoute) => onLink?.(route),
    [onLink],
  )
  return <Workspace focusIssue={focusIssue} onFocusConsumed={focusConsumed} onProjectNavigate={onProjectNavigate} />
}

const item42 = makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'running' })
const item7 = makeItem({
  issue: { id: '7', title: '导出日历', body: '' },
  status: 'needs_input',
  question_id: 'q-7',
  result: { kind: 'needs_input', question: '导出哪个月？', wait_id: 'q-7', detail: '' },
})
const items: Item[] = [item42, item7]

function stubFetch(conv: ConvView, talk?: (body: Record<string, unknown>) => Response) {
  return vi.fn(async (path: string, init?: RequestInit) => {
    if (path.split('?')[0] === '/api/conversations/talk') {
      return talk?.(JSON.parse(String(init?.body))) ?? jsonResponse({ ok: true })
    }
    const url = path.split('?')[0]
    if (url === '/api/projects') return jsonResponse(projectsResponse())
    if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
    if (url === '/api/items') return jsonResponse({ items })
    if (url === `/api/conversations/${conv.id}`) return jsonResponse(conv)
    if (url === '/api/issues/discussion') {
      // Real shape: the second linked ticket's discussion carries no
      // conversation id — the association lives only in the list.
      const issue = new URLSearchParams(path.split('?')[1]).get('issue')
      return jsonResponse({
        project: 'demo',
        issue_id: issue,
        item: items.find((i) => i.issue.id === issue),
        messages: [],
      })
    }
    if (url === '/api/logs') return jsonResponse({ events: [] })
    if (url === '/api/logs/collaboration') return jsonResponse({ project: 'demo', issue: '42', members: [], review: { rounds: [], ready: false } })
    throw new Error('unexpected fetch: ' + path)
  })
}

describe('real second-ticket entries address by the #952 associations', () => {
  it('a direct entry naming the second linked ticket opens its exact standalone detail over the original conversation, and the address keeps the entry issue', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
    const links: ProjectRoute[] = []
    vi.stubGlobal('fetch', stubFetch(conv))
    const user = userEvent.setup()
    render(<AppLike initial={{ project: 'demo', issue: '7', nonce: 1 }} onLink={(l) => links.push(l)} />)

    // #1145: the entry lands on the standalone ticket work page; its
    // detail entry (with the quote-back conversation) opens from the rail.
    await screen.findByLabelText('需求讨论输入框')
    await user.click(await screen.findByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    await waitFor(() => expect(screen.getByTestId('ticket-detail-goal')).toHaveTextContent('导出日历'))
    expect(screen.getByTestId('ticket-detail-back')).toBeInTheDocument()
    // The associated original conversation stays mounted underneath.
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    // The direct address keeps naming the ticket the entry named — the
    // issue route is never rewritten into the conversation's chat address
    // (#1135: conversation and issue addresses stay separated).
    await waitFor(() => expect(links[links.length - 1]).toMatchObject({ kind: 'project', project: 'demo', page: 'issue', issueId: '7' }))
    expect(links.some((l) => l.kind === 'project' && l.page === 'chat')).toBe(false)

    // A draft typed while the detail is open survives closing it.
    await user.type(screen.getByLabelText('需求讨论输入框'), '继续追问导出格式')
    await user.click(screen.getByTestId('ticket-detail-back'))
    await waitFor(() => expect(screen.queryByTestId('ticket-detail')).toBeNull())
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue('继续追问导出格式')
  })

  it('quoting from the second ticket detail asks in the correct original conversation', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
    const talkCalls: Record<string, unknown>[] = []
    vi.stubGlobal('fetch', stubFetch(conv, (body) => {
      talkCalls.push(body)
      return jsonResponse({ ok: true })
    }))
    const user = userEvent.setup()
    render(<AppLike initial={{ project: 'demo', issue: '7', nonce: 1 }} />)

    await screen.findByLabelText('需求讨论输入框')
    await user.click(await screen.findByTestId('canvas-open-detail'))
    await screen.findByTestId('ticket-detail')
    await waitFor(() => expect(screen.getByTestId('ticket-detail-goal')).toHaveTextContent('导出日历'))
    await user.click(screen.getByTestId('ticket-quote-question'))
    await user.click(screen.getByTestId('ticket-quote-ask-original'))
    await waitFor(() => expect(screen.queryByTestId('ticket-detail')).toBeNull())
    // The removable quote waits in the ORIGINAL conversation's composer —
    // the one associated with #7 by the server, not a new conversation.
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    await user.type(screen.getByLabelText('需求讨论输入框'), '就这个问题继续问')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(talkCalls).toHaveLength(1))
    expect(talkCalls[0]).toMatchObject({ text: '就这个问题继续问' })
  })

  it('the desk ticket entry reaches the second linked ticket through the association: detail with 返回原会话 instead of the source-less view', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }, { id: '7' }] })
    const links: ProjectRoute[] = []
    vi.stubGlobal('fetch', stubFetch(conv))
    const user = userEvent.setup()
    render(<AppLike initial={{ project: 'demo', issue: '42', nonce: 1 }} onLink={(l) => links.push(l)} />)
    await screen.findByLabelText('需求讨论输入框')

    // Narrow-screen compatible navigation: the rail's 待我处理 page lists
    // the desk item for the associated second ticket.
    await user.click(screen.getByRole('button', { name: /待我处理/ }))
    await user.click(await screen.findByTestId('todo-row-demo-7'))

    // #1145: the entry lands on the exact standalone ticket work page (no
    // intrusive modal); its address keeps naming issue 7, and the ticket
    // detail with 返回原会话 opens from the page's own detail entry.
    await waitFor(() => expect(links[links.length - 1]).toMatchObject({ kind: 'project', project: 'demo', page: 'issue', issueId: '7' }))
    await screen.findByRole('heading', { name: '#7 导出日历' })
    await user.click(screen.getByTestId('canvas-open-detail'))
    const dialog = await screen.findByTestId('ticket-detail')
    expect(dialog).toHaveTextContent('导出日历')
    expect(screen.getByTestId('ticket-detail-back')).toBeInTheDocument()
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    // The desk entry's issue keeps naming the address: openItem is an
    // explicit issue navigation, not a chat rewrite (#1135).
    await waitFor(() => expect(links[links.length - 1]).toMatchObject({ kind: 'project', project: 'demo', page: 'issue', issueId: '7' }))
  })

  it('the legacy external source-less entry is unchanged: no association, no 返回原会话', async () => {
    const conv = makeConv({ id: 'multi', issue_id: '42', issues: [{ id: '42' }] })
    vi.stubGlobal('fetch', stubFetch(conv))
    const user = userEvent.setup()
    render(<AppLike initial={{ project: 'demo', issue: '7', nonce: 1 }} />)
    // #7 is NOT among this conversation's verified associations and no
    // conversation binds it: the entry stays the legacy source-less direct
    // detail, which can only start a NEW conversation.
    const dialog = await screen.findByTestId('ticket-detail')
    expect(dialog).toHaveTextContent('导出日历')
    expect(screen.queryByTestId('ticket-detail-back')).toBeNull()
    await user.click(screen.getByTestId('ticket-quote-question'))
    expect(screen.getByTestId('ticket-quote-ask-new')).toBeInTheDocument()
    expect(screen.queryByTestId('ticket-quote-ask-original')).toBeNull()
  })
})
