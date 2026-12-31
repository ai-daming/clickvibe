import { transferableAbortController } from 'node:util'
import { expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from '../src/App'
import { resetPendingWritesForTest } from '../src/components/intakeOperation'

// All product requests reach the real HTTP handler (real Server, real
// Intake discussion, temporary local Git repository). Only the Team's
// claim/start/ask/finish calls are driven by the Go fixture.
//
// Scenarios (#953), one browser flow, repository facts checked by the Go
// test:
//   1. plain follow-up (发送) → only POST /api/conversations/talk, never
//      an issue comment;
//   2. explicit note (工单详情 · 给工单留言) → issue-branch talk; the
//      pending todo stays untouched;
//   3. explicit answer (答复问题) → POST /api/actions, clearing only the
//      todo it names;
//   4. lost response → the reconciled retry reuses the same request id.
const PAUSE_ANSWER = '导出 CSV'
const NOTE_TEXT = '记录：日志导出需要脱敏'
const LIVE_ANSWER = '每页五十条'
const PLAIN_FOLLOW_UP = '追问：脱敏规则如何配置？'

it('answers a paused ticket, leaves a ticket note, and keeps a plain follow-up private', async () => {
  const origin = process.env.WORKBENCH_SERVER!
  const realFetch = globalThis.fetch
  const lost = process.env.WORKBENCH_LOSS === 'true'
  let dropNext = false
  const ids: string[] = []
  const posts: string[] = []
  const failures: string[] = []
  const user = userEvent.setup()
  const timeout = { timeout: 8000 }
  let offsets = 0
  vi.stubGlobal('fetch', async (path: string, init: RequestInit = {}) => {
    if (init.method === 'POST') {
      posts.push(path)
      ids.push(JSON.parse(String(init.body)).request_id)
    }
    const headers = new Headers(init.headers)
    headers.set('Authorization', 'Basic ' + btoa('admin:pw'))
    try {
      // Bridge jsdom's signal to the native signal required by Node fetch.
      const controller = transferableAbortController()
      init.signal?.addEventListener('abort', () => controller.abort(init.signal?.reason), { once: true })
      const res = await realFetch(origin + path, { ...init, headers, signal: controller.signal })
      if (!res.ok) throw Error(path + ' ' + res.status + ' ' + await res.text())
      if (dropNext && init.method === 'POST') {
        dropNext = false
        await res.arrayBuffer()
        // The Server committed successfully but the browser got no response.
        return Promise.reject(new TypeError('connection lost'))
      }
      if (!path.startsWith('/api/conversations/') || init.method === 'POST') return res
      // Keep the instant, but represent confirmation in a different
      // zone from the conversation, regardless of the machine's TZ.
      const data = await res.json()
      for (const receipt of Object.values(data.confirms ?? {}) as { at: string }[]) {
        const west = receipt.at.endsWith('+08:00')
        const shifted = Date.parse(receipt.at) + (west ? -7 : 8) * 3600000
        receipt.at = new Date(shifted).toISOString().replace('Z', west ? '-07:00' : '+08:00')
        offsets++
      }
      return Response.json(data)
    } catch (err) {
      failures.push(String(err))
      throw err
    }
  })
  const advance = async (step: string) => {
    const res = await realFetch(origin + '/fixture/' + step, { method: 'POST' })
    if (!res.ok) throw Error(step + ': ' + await res.text())
  }
  const timeline = (after?: string, before = '请支持分页') => {
    const divider = screen.getAllByTestId('issue-divider')
    expect(divider).toHaveLength(1)
    expect(divider[0]).toHaveTextContent(/已创建 Issue #/)
    const chat = within(screen.getByRole('region', { name: '对话' }))
    const deepest = (text: string) => {
      const matches = within(chat.getByTestId('chat-flow')).getAllByText((_, el) =>
        !!el?.textContent?.includes(text))
      return matches[matches.length - 1]
    }
    // The intake conversation (default anchor 请支持分页) must keep the
    // pre-issue message before the divider; the standalone ticket page's
    // own channel starts at the divider, so every message follows it.
    if (before === '请支持分页') {
      expect(deepest(before).compareDocumentPosition(divider[0]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    } else {
      expect(divider[0].compareDocumentPosition(deepest(before)) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    }
    if (after) {
      expect(divider[0].compareDocumentPosition(deepest(after)) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    }
  }
  // Every remount restores the session from the semantic chat URL itself:
  // jsdom keeps window.location across unmounts, so App must reopen the
  // conversation directly from /projects/example/chats/<id> — no sidebar
  // re-selection may be involved. (The ticket work page navigation below
  // may have moved the address, so the chat URL is restored explicitly.)
  const reopen = async () => {
    app.unmount()
    window.history.pushState({}, '', chatPath)
    app = render(<App />)
    await waitFor(() => expect(window.location.pathname).toBe(chatPath), timeout)
    await screen.findByLabelText('需求讨论输入框', {}, timeout)
    expect(window.location.pathname).toBe(chatPath)
  }
  // #1145 split the requirements conversation from the standalone ticket
  // work page: the decision cards, ticket detail and explicit answer live
  // only on /projects/example/issues/<id>. The user reaches it from the
  // chat page through the conversation list's ticket record — the same
  // navigation this fixture follows.
  const openTicketPage = async () => {
    const side = within(await screen.findByRole('complementary', { name: '会话列表' }, timeout))
    const record = await side.findByRole('button', { name: /在独立工单页打开 / }, timeout)
    await user.click(record)
    await waitFor(() => expect(window.location.pathname).toMatch(/^\/projects\/example\/issues\/[^/]+$/), timeout)
    ticketPath = window.location.pathname
    await screen.findByLabelText('需求讨论输入框', {}, timeout)
  }
  let ticketPath = ''
  // Explicit answers go through 「答复问题」 on the composer (#950): plain
  // sends always stay in the conversation thread.
  const answerExplicitly = async (text: string) => {
    await user.type(screen.getByLabelText('需求讨论输入框'), text)
    expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(text)
    await user.click(screen.getByTestId('send-answer'))
    if (lost) {
      await screen.findByRole('alert', {}, timeout)
      expect(dropNext).toBe(false)
      expect(screen.getByLabelText('需求讨论输入框')).toHaveValue(text)
      expect(ids[0]).toBeTruthy()
      await user.click(screen.getByTestId('send-answer'))
    }
  }
  let app: ReturnType<typeof render> | undefined
  let chatPath = ''
  try {
    app = render(<App />)
    const projects = await screen.findByLabelText('选择项目', {}, timeout)
    await user.selectOptions(projects, await within(projects).findByRole('option', { name: 'example' }, timeout))
    await user.type(screen.getByLabelText('需求描述'), '请支持分页')
    await user.keyboard('{Control>}{Enter}{/Control}')
    await user.click(await screen.findByRole('button', { name: '确认建单' }, timeout))
    await screen.findByLabelText('需求讨论输入框', {}, timeout)
    await waitFor(() => timeline(), timeout)
    expect(offsets).toBeGreaterThan(0)
    expect(posts).toEqual(['/api/conversations/talk', '/api/conversations/confirm'])
    // The address bar is the authority for this conversation: the chat is
    // bound to an issue from here on, yet the path must stay a chat path.
    chatPath = window.location.pathname
    expect(chatPath).toMatch(/^\/projects\/example\/chats\/[^/]+$/)
    expect(chatPath).not.toMatch(/\/issues\//)

    // Step 1 — paused ticket: the team's question is a todo; the explicit
    // answer clears it, and the lost-response retry reconciles the same
    // request id into one effect.
    app.unmount()
    await advance('pause')
    await reopen()
    await openTicketPage()
    const waiting = await screen.findByTestId('decision-waiting', {}, timeout)
    expect(waiting).toHaveTextContent('Lead 有问题需要答复')
    expect(waiting).toHaveTextContent('需要哪种格式？')
    posts.length = ids.length = 0
    dropNext = lost
    await answerExplicitly(PAUSE_ANSWER)
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
      expect(screen.queryByTestId('decision-waiting')).toBeNull()
      timeline(PAUSE_ANSWER, '等待 Team 领取')
    }, timeout)
    expect(posts).toEqual(lost ? ['/api/actions', '/api/actions'] : ['/api/actions'])
    if (lost) expect(ids[1]).toBe(ids[0])
    await reopen()
    await openTicketPage()
    await waitFor(() => timeline(PAUSE_ANSWER, '等待 Team 领取'), timeout)
    expect(screen.queryByTestId('decision-waiting')).toBeNull()

    // Step 2 — live Lead question while running, and the explicit note.
    app.unmount()
    await advance('ask')
    await reopen()
    await openTicketPage()
    await waitFor(() => timeline('每页多少条？', '等待 Team 领取'), timeout)
    expect(await screen.findByTestId('decision-waiting', {}, timeout)).toHaveTextContent('每页多少条？')

    // 2a — explicit note from the ticket detail: separately edited, targets
    // exactly this ticket, and the pending todo stays untouched.
    posts.length = ids.length = 0
    await user.click(screen.getByRole('button', { name: '进展与详情面板' }))
    await user.click(screen.getByTestId('canvas-open-detail'))
    const detail = await screen.findByRole('dialog', { name: /工单详情 example #/ }, timeout)
    await waitFor(() => expect(detail).toHaveTextContent('分页导出'), timeout)
    await user.type(within(detail).getByLabelText('留言内容'), NOTE_TEXT)
    await user.click(within(detail).getByRole('button', { name: '发送留言' }))
    await waitFor(() => {
      expect(within(detail).getByLabelText('留言内容')).toHaveValue('')
      expect(screen.queryByTestId('ticket-note-error')).toBeNull()
    }, timeout)
    expect(posts).toEqual(['/api/conversations/talk'])
    expect(within(detail).getByTestId('ticket-note-target')).toHaveTextContent(/可见范围：/)
    // The address stays on the exact standalone ticket work page — the
    // note dialog never rewrites it.
    expect(window.location.pathname).toBe(ticketPath)
    // Back to the ticket work page; the todo is still pending and the
    // address bar keeps the ticket page's own semantic path.
    await user.click(within(detail).getByTestId('ticket-detail-back'))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /工单详情/ })).toBeNull(), timeout)
    expect(window.location.pathname).toBe(ticketPath)
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('每页多少条？')

    // 2b — the explicit answer clears only this todo; the note stays.
    posts.length = ids.length = 0
    dropNext = lost
    await answerExplicitly(LIVE_ANSWER)
    await waitFor(() => {
      expect(screen.queryByRole('alert')).toBeNull()
      expect(screen.queryByTestId('decision-waiting')).toBeNull()
      timeline(LIVE_ANSWER, '等待 Team 领取')
    }, timeout)
    expect(posts).toEqual(lost ? ['/api/actions', '/api/actions'] : ['/api/actions'])
    if (lost) expect(ids[1]).toBe(ids[0])

    // Step 3 — plain follow-up reaches only the conversation's assistant.
    // jsdom-only harness note: the module-global pending-write store keeps
    // the settled confirm across this fixture's unmount/remount cycles and
    // silently swallows the next send, which the real browser never does
    // (the identical send is delivered there; scenario 05 of
    // live/browser.workbench.mjs). Reset that store so jsdom exercises the
    // same send path as the real entry.
    // The plain follow-up goes to the requirements conversation, so the
    // user returns from the ticket work page to the same chat URL first.
    await reopen()
    resetPendingWritesForTest()
    posts.length = ids.length = 0
    await user.type(screen.getByLabelText('需求讨论输入框'), PLAIN_FOLLOW_UP)
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => {
      const alert = screen.queryByRole('alert')
      if (alert) throw Error('plain send alert: ' + alert.textContent)
      timeline(PLAIN_FOLLOW_UP)
    }, timeout)
    expect(posts).toEqual(['/api/conversations/talk'])

    await reopen()
    await waitFor(() => timeline(PLAIN_FOLLOW_UP), timeout)
    expect(screen.queryByTestId('decision-waiting')).toBeNull()
    expect(window.location.pathname).toBe(chatPath)

    expect(failures).toEqual([])
  } finally {
    if (failures.length) console.error(failures)
    vi.unstubAllGlobals()
    app?.unmount()
  }
})

// Cold-mount acceptance for a missing session: a real browser entry at
// /projects/example/chats/missing must open the conversation directly from
// the semantic chat URL, hit the real HTTP handler's 404, keep the exact
// pathname (no silent rewrite), surface the exact session read error with
// a retryable action — and the retry must re-read the same conversation
// over the same real HTTP route.
it('cold-mounts a missing chat, keeps the address, and offers the retryable session read error', async () => {
  const origin = process.env.WORKBENCH_SERVER!
  const realFetch = globalThis.fetch
  const timeout = { timeout: 8000 }
  const missingChatPath = '/projects/example/chats/missing'
  const missingReads: number[] = []
  vi.stubGlobal('fetch', async (path: string, init: RequestInit = {}) => {
    const headers = new Headers(init.headers)
    headers.set('Authorization', 'Basic ' + btoa('admin:pw'))
    // Bridge jsdom's signal to the native signal required by Node fetch.
    const controller = transferableAbortController()
    init.signal?.addEventListener('abort', () => controller.abort(init.signal?.reason), { once: true })
    const res = await realFetch(origin + path, { ...init, headers, signal: controller.signal })
    if (path === '/api/conversations/missing') missingReads.push(res.status)
    // Pure passthrough: even non-ok responses reach the product's real
    // error classification instead of the harness recording a failure.
    return res
  })
  const previousPath = window.location.pathname
  window.history.pushState({}, '', missingChatPath)
  let app: ReturnType<typeof render> | undefined
  try {
    app = render(<App />)
    await waitFor(() => {
      const alert = screen.getAllByRole('alert').find((a) => a.textContent.includes('读取 example 的会话失败'))
      expect(alert).toBeDefined()
      // The exact session read error for the real 403 (the Server answers
      // a missing conversation with existence-redacting 403, never 404).
      expect(alert!).toHaveTextContent('读取 example 的会话失败：没有执行此操作的权限')
      expect(within(alert!).getByRole('button', { name: '重试读取' })).toBeTruthy()
    }, timeout)
    // The original pathname is preserved — never silently rewritten.
    expect(window.location.pathname).toBe(missingChatPath)
    // The retry action re-reads the same conversation over real HTTP.
    expect(missingReads).toEqual([403])
    await userEvent.setup().click(screen.getAllByRole('alert').find((a) => a.textContent.includes('读取 example 的会话失败'))!.querySelector('button')!)
    await waitFor(() => expect(missingReads).toEqual([403, 403]), timeout)
    expect(window.location.pathname).toBe(missingChatPath)
  } finally {
    vi.unstubAllGlobals()
    app?.unmount()
    window.history.pushState({}, '', previousPath)
  }
})
