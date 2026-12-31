import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ApproveButton from './components/ApproveButton'
import type { ReactElement } from 'react'
import Workspace from './components/Workspace'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { Item } from './api/types'

// #845 Web approve operation and receipt verification, driven through the
// real workbench entry (and the ApproveButton contract for the optional
// candidate baseline):
// - only the explicit approve action writes; comments, body decisions and
//   viewing project rules never approve;
// - the request binds the candidate on screen (project+issue+head+base) and
//   a new head or baseline starts a fresh request identity;
// - a real {ok:true} receipt is announced only after a real success, while
//   queue/merged state comes from the ticket itself;
// - an unusable receipt keeps the request identity, re-reads the ticket,
//   never resends automatically, and does not contradict itself with retry
//   advice; a failed readback allows only a read-only check, never another
//   POST until the ticket has been read;
// - stale notices/identities never cross projects, conversations or
//   candidates.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  localStorage.clear()
  resetPendingWritesForTest()
})

function approvalItem(patch: Partial<Item> = {}): Item {
  const head = patch.pr?.head ?? 'abcd0123456789'
  const base = patch.pr?.base ?? 'base1111'
  return makeItem({
    ...patch,
    project: patch.project ?? 'demo',
    issue: patch.issue ?? { id: '42', title: '登录页记住我', body: '' },
    status: patch.status ?? 'approval',
    pr: {
      id: '656',
      branch: 'candidate',
      head,
      base,
      url: 'https://github.com/ai-daming/clickvibe/pull/656',
      ...patch.pr,
    },
    approval: {
      reason: '项目要求人工审批',
      head,
      base,
      stats: { files: 1, additions: 2, deletions: 1 },
      files: [{ path: 'AGENTS.md', additions: 2, deletions: 1 }],
      ...patch.approval,
    },
  })
}

function collaboration(issue = '42') {
  return { project: 'demo', issue, members: [], review: { rounds: [], ready: false } }
}

function stubWorkspace(
  item: () => Item,
  options: {
    onAction: (body: Record<string, unknown>, call: number) => Response | Promise<Response>
    failReads?: () => boolean
    onTalk?: () => void
  },
) {
  const conv = makeConv({ id: 'c1', issue_id: '42' })
  let actionCalls = 0
  const mock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
    if (path === '/api/actions') {
      actionCalls++
      return options.onAction(JSON.parse(String(init?.body)) as Record<string, unknown>, actionCalls)
    }
    if (options.failReads?.() && (
      path.startsWith('/api/items?project=demo') ||
      path.includes('/api/conversations/c1') ||
      path.startsWith('/api/issues/discussion')
    )) {
      return new Response('{"error":"read failed"}', { status: 503, headers: { 'Content-Type': 'application/json' } })
    }
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item()] })
    if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
    if (path.startsWith('/api/issues/discussion')) {
      const it = item()
      return jsonResponse({ ...conv, project: it.project, issue_id: it.issue.id, messages: [], item: it })
    }
    if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaboration())
    if (path === '/api/conversations/talk') {
      options.onTalk?.()
      return jsonResponse({ conversation_id: 'c1', reply: '' })
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', mock)
  return mock
}

// #1145: switching tickets means naming the exact project+issue again.
let approvalFocusRerender: ((ui: ReactElement) => void) | null = null
async function focusTicket(_user: ReturnType<typeof userEvent.setup>, _name: RegExp, project: string, nonce: number) {
  approvalFocusRerender?.(<Workspace focusIssue={{ project, issue: '42', nonce }} />)
  const approve = await screen.findAllByRole('button', { name: '批准交付' })
  return approve[0]
}

async function openDesk(user: ReturnType<typeof userEvent.setup>) {
  // #1145: ticket execution lives on the exact (project, issue) standalone
  // ticket work page.
  const view = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
  // The direct entry applies after the project list and the conversation
  // list have both loaded; on a loaded machine that can exceed the default
  // 1s query timeout, so give the fixture wait room without loosening it.
  const buttons = await screen.findAllByRole('button', { name: '批准交付' }, { timeout: 4000 })
  await user.click(buttons[0])
  // #1145: switch tickets by naming the exact project+issue again.
  return (project: string, issue = '42', nonce = 2) =>
    view.rerender(<Workspace focusIssue={{ project, issue, nonce }} />)
}

function reads(mock: ReturnType<typeof vi.fn>, part: string) {
  return mock.mock.calls.filter(([path]) => String(path).includes(part)).length
}

async function pause(ms = 30) {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, ms))
  })
}

describe('#845 real approval receipts distinguish approved, queued and merged', () => {
  it.each([
    { status: 'queue', merged: false, label: 'queued after approval' },
    { status: 'closed', merged: true, label: 'merged after approval' },
  ])('announces the real approval receipt while the ticket state reflects $label', async ({ status, merged }) => {
    const writes: Record<string, unknown>[] = []
    let current = approvalItem()
    stubWorkspace(
      () => current,
      {
        onAction: (body) => {
          writes.push(body)
          current = approvalItem({ status, pr: { ...current.pr, merged } })
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)

    const receipt = await screen.findByTestId('approval-notice')
    expect(receipt).toHaveTextContent('已收到批准回执')
    expect(receipt).toHaveTextContent('工单 #42')
    expect(receipt).toHaveTextContent('候选 abcd012345')
    expect(receipt).toHaveTextContent('已批准')
    expect(receipt).not.toHaveTextContent('未确认')
    expect(writes).toHaveLength(1)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    // The real ticket state is what removes the approve entry; no error is
    // invented for a successful approval.
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('keeps a real approval receipt scoped to its candidate and clears it on a new candidate', async () => {
    let current = approvalItem()
    const writes: Record<string, unknown>[] = []
    stubWorkspace(
      () => current,
      {
        onAction: (body) => {
          writes.push(body)
          current = approvalItem({ status: 'queue' })
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)
    await screen.findByTestId('approval-notice')
    // The same ticket gets a new candidate: the old approval receipt belongs
    // to the old candidate and must not be shown for the new one.
    current = approvalItem({ status: 'approval', pr: { ...current.pr, head: 'bbbb2222bbbb2222' } })
    await user.type(screen.getByLabelText('需求讨论输入框'), '核对新候选')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument())
    expect(writes).toHaveLength(1)
    expect(screen.getAllByRole('button', { name: '批准交付' }).length).toBeGreaterThan(0)
  })
})

describe('#845 unusable approval receipts', () => {
  it('re-reads the real status and never resends when a lost receipt actually landed', async () => {
    const writes: Record<string, unknown>[] = []
    let current = approvalItem()
    const mock = stubWorkspace(
      () => current,
      {
        onAction: (body) => {
          writes.push(body)
          // The server accepted and queued the approval, but the response
          // was lost.
          current = approvalItem({ status: 'queue' })
          return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        },
      },
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const itemsBefore = reads(mock, '/api/items')
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0])

    await waitFor(() => expect(writes).toHaveLength(1))
    await waitFor(() => expect(reads(mock, '/api/items')).toBeGreaterThan(itemsBefore))
    // The readback shows the queued ticket: the approve entry is gone and
    // the old uncertain warning does not stick after the real state is known.
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    // An unknown receipt must never be reported as an approval success.
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    await pause()
    expect(writes).toHaveLength(1)
  })

  it('keeps the request identity when the receipt is lost and did not land; a deliberate retry reconciles it', async () => {
    const writes: Record<string, unknown>[] = []
    let current = approvalItem()
    const mock = stubWorkspace(
      () => current,
      {
        onAction: (body, call) => {
          writes.push(body)
          if (call === 1) {
            return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
          }
          current = approvalItem({ status: 'queue' })
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const itemsBefore = reads(mock, '/api/items')
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[0])

    await waitFor(() => expect(writes).toHaveLength(1))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('批准结果未确认')
    expect(alert).toHaveTextContent('服务响应异常（500）')
    expect(alert).toHaveTextContent('已重新读取工单')
    expect(alert).not.toHaveTextContent('请勿重复批准')
    // No contradictory "retry" advice paired with "do not approve again".
    expect(alert).not.toHaveTextContent('请稍后重试')
    expect(alert).not.toHaveTextContent('请重试')
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    await waitFor(() => expect(reads(mock, '/api/items')).toBeGreaterThan(itemsBefore))
    await pause()
    expect(writes).toHaveLength(1)

    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].request_id).toBe(writes[0].request_id)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(await screen.findByTestId('approval-notice')).toHaveTextContent('已批准')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('treats an unusable 2xx receipt as unknown, not as an approval success', async () => {
    const writes: Record<string, unknown>[] = []
    stubWorkspace(approvalItem, {
      onAction: (body) => {
        writes.push(body)
        return new Response('<html>proxy page</html>', { status: 200, headers: { 'Content-Type': 'text/html' } })
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)
    await waitFor(() => expect(writes).toHaveLength(1))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('批准结果未确认')
    expect(alert).toHaveTextContent('服务回执无法解析')
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    await pause()
    expect(writes).toHaveLength(1)
  })

  it('treats a network loss as unknown and reports no contradictory retry wording', async () => {
    let dropped = false
    const writes: Record<string, unknown>[] = []
    stubWorkspace(approvalItem, {
      onAction: (body) => {
        writes.push(body)
        if (!dropped) {
          dropped = true
          throw new TypeError('Failed to fetch')
        }
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)
    await waitFor(() => expect(writes).toHaveLength(1))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('批准结果未确认（网络异常）')
    expect(alert).not.toHaveTextContent('请勿重复批准')
    expect(alert).not.toHaveTextContent('请重试')
    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].request_id).toBe(writes[0].request_id)
  })
})

describe('#845 readback timing and read failure', () => {
  it.each([
    ['success', () => jsonResponse({ ok: true }), 'approval-notice'],
    ['conflict', () => new Response('{"error":"conflict"}', { status: 409, headers: { 'Content-Type': 'application/json' } }), 'desk-notice'],
    ['unknown', () => new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } }), null],
  ] as const)('keeps the approve busy through a delayed %s readback so rapid clicks cannot POST twice', async (_kind, response, expected) => {
    const writes: Record<string, unknown>[] = []
    let holdReads = false
    let releaseReads: (() => void) | null = null
    let gate = new Promise<void>((resolve) => {
      releaseReads = resolve
    })
    let current = approvalItem()
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    const mock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path === '/api/actions') {
        writes.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
        holdReads = true
        return response()
      }
      if (holdReads && (
        path.startsWith('/api/items?project=demo') ||
        path.includes('/api/conversations/c1') ||
        path.startsWith('/api/issues/discussion')
      )) {
        await gate
      }
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [current] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) {
        return jsonResponse({ ...conv, project: 'demo', issue_id: '42', messages: [], item: current })
      }
      if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaboration())
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', mock)
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    // Two synchronous clicks before React can disable the button.
    fireEvent.click(buttons[0])
    fireEvent.click(buttons[0])
    await waitFor(() => expect(writes).toHaveLength(1))
    await waitFor(() => expect(buttons[0]).toBeDisabled())
    await pause()
    expect(writes).toHaveLength(1)

    await act(async () => {
      releaseReads!()
      await gate
    })
    await waitFor(() => expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeEnabled())
    expect(writes).toHaveLength(1)
    if (expected) expect(await screen.findByTestId(expected)).toBeInTheDocument()
    else expect(await screen.findByRole('alert')).toHaveTextContent('批准结果未确认')
  })

  it('locks approval after a failed readback and permits only read-only checks until one succeeds', async () => {
    const writes: Record<string, unknown>[] = []
    let failReads = false
    let current = approvalItem()
    stubWorkspace(
      () => current,
      {
        failReads: () => failReads,
        onAction: (body, call) => {
          writes.push(body)
          if (call === 1) {
            failReads = true
            return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
          }
          current = approvalItem({ status: 'queue' })
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)

    await waitFor(() => expect(writes).toHaveLength(1))
    const readCheck = await screen.findByTestId('approval-read-check')
    // The failed read leaves the approval locked: no approve POST is possible
    // while the ticket's real state is unknown.
    const lockedApprove = screen.getAllByRole('button', { name: '批准交付' })
    expect(lockedApprove[0]).toBeDisabled()
    fireEvent.click(lockedApprove[0])
    await pause()
    expect(writes).toHaveLength(1)
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    expect(await screen.findByRole('alert')).toHaveTextContent('读取工单最新状态失败')

    // Read-only check while the read still fails stays locked.
    await user.click(readCheck)
    await waitFor(() => expect(screen.getByTestId('approval-read-check')).toBeEnabled())
    expect(writes).toHaveLength(1)

    // Once the read succeeds the lock clears, the warning reconciles to the
    // real still-waiting state, and the same request identity is retained.
    failReads = false
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('已重新读取工单，当前仍待批准')
    expect(alert).not.toHaveTextContent('请勿重复批准')
    expect(alert).not.toHaveTextContent('请重试')
    const approve = screen.getAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(approve[0]).toBeEnabled())
    await user.click(approve[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].request_id).toBe(writes[0].request_id)
  })

  it('also unlocks the read-only check through the workspace retry-read path', async () => {
    const writes: Record<string, unknown>[] = []
    let failReads = false
    let current = approvalItem()
    stubWorkspace(
      () => current,
      {
        failReads: () => failReads,
        onAction: (body) => {
          writes.push(body)
          failReads = true
          return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    // The selected-read failure exposes the existing read-only retry entry.
    const retryRead = await screen.findByRole('button', { name: '重试读取' })
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()
    failReads = false
    await user.click(retryRead)
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('已重新读取工单，当前仍待批准')
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeEnabled()
    expect(writes).toHaveLength(1)
  })
})

describe('#845 approve binds the seen candidate and isolates candidates/projects', () => {
  it('sends the optional candidate base when seen and omits it for legacy callers', async () => {
    const bodies: Record<string, unknown>[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/actions')
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
        return jsonResponse({ ok: true })
      }),
    )
    const intent = { current: null as string | null }
    const callbacks = {
      onActionBusyChange: vi.fn(),
      onConflict: vi.fn(),
      onApprovalError: vi.fn(),
      onRefresh: vi.fn(),
      onApproved: vi.fn(),
    }
    const view = render(
      <ApproveButton
        project="demo"
        issue="42"
        head="abc123def456"
        base="base-sha-1"
        actionBusy={false}
        approveIntent={intent}
        {...callbacks}
      />,
    )
    fireEvent.click(screen.getByRole('button', { name: '批准交付' }))
    await waitFor(() => expect(bodies).toHaveLength(1))
    expect(bodies[0]).toMatchObject({
      project: 'demo',
      issue: '42',
      action: 'approve',
      expected_status: 'approval',
      head: 'abc123def456',
      base: 'base-sha-1',
    })
    expect(bodies[0].request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(intent.current).toBeNull()
    expect(callbacks.onRefresh).toHaveBeenCalled()
    expect(callbacks.onApproved).toHaveBeenCalledWith(expect.stringContaining('已收到批准回执'))
    view.unmount()

    for (const base of [undefined, '', '   ']) {
      bodies.length = 0
      const legacy = render(
        <ApproveButton
          project="demo"
          issue="42"
          head="abc123def456"
          base={base}
          actionBusy={false}
          approveIntent={{ current: null }}
          {...callbacks}
        />,
      )
      fireEvent.click(screen.getByRole('button', { name: '批准交付' }))
      await waitFor(() => expect(bodies).toHaveLength(1))
      expect(bodies[0]).not.toHaveProperty('base')
      legacy.unmount()
    }
  })

  it.each(['head', 'base'] as const)('isolates the old receipt notice and request identity when only the %s changes', async (kind) => {
    let current = approvalItem()
    const writes: Record<string, unknown>[] = []
    let nextCandidate: Item | null = null
    const mock = stubWorkspace(
      () => current,
      {
        onAction: (body, call) => {
          writes.push(body)
          if (call === 1) {
            return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
          }
          current = { ...(nextCandidate ?? current), status: 'queue' }
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await openDesk(user)
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(await screen.findByRole('alert')).toHaveTextContent('批准结果未确认')

    const next = kind === 'head'
      ? approvalItem({ pr: { ...current.pr, head: 'ffff9999ffff9999' } })
      : approvalItem({ pr: { ...current.pr, base: 'base2222' } })
    nextCandidate = next
    current = next
    const itemReadsBefore = reads(mock, '/api/items')
    // Trigger a real refresh through the existing composer (not an approve).
    await user.type(screen.getByLabelText('需求讨论输入框'), '核对当前候选')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(reads(mock, '/api/items')).toBeGreaterThan(itemReadsBefore))
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
    expect(writes).toHaveLength(1)

    const fresh = await screen.findAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(fresh[0]).toBeEnabled())
    await user.click(fresh[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toMatchObject({ project: 'demo', issue: '42', action: 'approve', head: next.pr.head })
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(await screen.findByTestId('approval-notice')).toHaveTextContent('已批准')
  })

  it('does not carry a late failure across projects even when both issues share the same number', async () => {
    const demoConv = makeConv({ id: 'cd', project: 'demo', issue_id: '42' })
    const betaConv = makeConv({ id: 'cb', project: 'beta', issue_id: '42' })
    const demo = approvalItem()
    const beta = approvalItem({
      project: 'beta',
      issue: { id: '42', title: 'Beta 工单', body: '' },
      pr: { id: '900', branch: 'candidate', head: 'bbbb2222bbbb2222', base: 'base2222' },
      approval: { reason: 'Beta 人工审批', head: 'bbbb2222bbbb2222', base: 'base2222' },
    })
    const writes: Record<string, unknown>[] = []
    let release!: (r: Response) => void
    const gate = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
        if (path.endsWith('/api/projects')) return jsonResponse({ projects: ['demo', 'beta'], model_enabled: true })
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [demoConv, betaConv] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [demo] })
        if (path.startsWith('/api/items?project=beta')) return jsonResponse({ items: [beta] })
        if (path.includes('/api/conversations/cd')) return jsonResponse(demoConv)
        if (path.includes('/api/conversations/cb')) return jsonResponse(betaConv)
        if (path.startsWith('/api/issues/discussion')) {
          const project = new URLSearchParams(path.split('?')[1] ?? '').get('project')
          const it = project === 'beta' ? beta : demo
          return jsonResponse({ ...(project === 'beta' ? betaConv : demoConv), project: it.project, issue_id: '42', messages: [], item: it })
        }
        if (path.startsWith('/api/logs/collaboration')) {
          const issue = new URLSearchParams(path.split('?')[1] ?? '').get('issue') ?? '42'
          const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? 'demo'
          return jsonResponse({ project, issue, members: [], review: { rounds: [], ready: false } })
        }
        if (path === '/api/actions') {
          const body = JSON.parse(String(init?.body)) as Record<string, unknown>
          writes.push(body)
          if (body.project === 'demo') return gate
          return jsonResponse({ ok: true })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    const openDeskView = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(writes).toHaveLength(1))

    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    openDeskView.rerender(<Workspace focusIssue={{ project: 'beta', issue: '42', nonce: 2 }} />)
    await screen.findAllByRole('button', { name: '批准交付' })
    // The demo failure arrives after the beta desk is on screen.
    await act(async () => {
      release(new Response('{"error":"forbidden"}', { status: 403, headers: { 'Content-Type': 'application/json' } }))
    })
    await pause()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    const betaButtons = await screen.findAllByRole('button', { name: '批准交付' })
    expect(betaButtons[0]).toBeEnabled()
    await user.click(betaButtons[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1]).toMatchObject({ project: 'beta', issue: '42', head: 'bbbb2222bbbb2222' })
    expect(writes[1].request_id).not.toBe(writes[0].request_id)
  })
})

describe('#845 non-approve actions never approve delivery', () => {
  it('ordinary comments on a waiting-approval ticket never send approve', async () => {
    const writes: Record<string, unknown>[] = []
    const mock = stubWorkspace(approvalItem, {
      onAction: (body) => {
        writes.push(body)
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findAllByRole('button', { name: '批准交付' })
    await user.type(screen.getByLabelText('需求讨论输入框'), '这个候选的测试结果如何？')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await waitFor(() => expect(reads(mock, '/api/conversations/talk')).toBe(1))
    expect(writes).toHaveLength(0)
    expect(screen.getAllByRole('button', { name: '批准交付' }).length).toBeGreaterThan(0)
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
  })

  it('adopting a body proposal uses the body decision entry and never approves delivery', async () => {
    const bodyWrites: Record<string, unknown>[] = []
    const actionWrites: Record<string, unknown>[] = []
    const current = makeItem({
      status: 'needs_input',
      proposal: { title: '改', body: '新正文', digest: 'd0', id: 'p9' },
      pr: { id: '656', branch: 'candidate', head: 'abcd0123456789', base: 'base1111' },
    })
    const conv = makeConv({ id: 'c1', issue_id: '42' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
        if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [current] })
        if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
        if (path.startsWith('/api/issues/discussion')) return jsonResponse({ ...conv, project: 'demo', issue_id: '42', messages: [], item: current })
        if (path.startsWith('/api/logs/collaboration')) return jsonResponse(collaboration())
        if (path === '/api/issues/body') {
          bodyWrites.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
          return jsonResponse({ ok: true })
        }
        if (path === '/api/actions') {
          actionWrites.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
          return jsonResponse({ ok: true })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    // dev moved the body decision into the issue-body tab; open it first.
    await user.click(await screen.findByRole('tab', { name: '工单正文' }))
    await user.click(await screen.findByRole('button', { name: '采纳修改' }))
    await waitFor(() => expect(bodyWrites).toHaveLength(1))
    expect(bodyWrites[0]).toMatchObject({ project: 'demo', issue: '42', digest: 'p9', accept: true })
    expect(actionWrites).toHaveLength(0)
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
  })

  it('viewing the project merge-queue rules never sends an approve action', async () => {
    const writes: Record<string, unknown>[] = []
    stubWorkspace(approvalItem, {
      onAction: (body) => {
        writes.push(body)
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    // #1145: enter the exact (project, issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(screen.getByRole('button', { name: '合并队列' }))
    await waitFor(() => expect(screen.getByRole('button', { name: '合并队列' })).toHaveAttribute('aria-current', 'true'))
    expect(writes).toHaveLength(0)
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
  })
})

describe('#845 approval receipts only succeed on {ok:true}', () => {
  it.each([
    ['missing ok', {}],
    ['ok false', { ok: false }],
    ['null receipt', null],
    ['wrong ok type', { ok: 'true' }],
    ['array receipt', []],
  ])('treats a 2xx JSON receipt with %s as unknown, reads back and keeps the request identity', async (_label, receipt) => {
    const writes: Record<string, unknown>[] = []
    let current = approvalItem()
    const mock = stubWorkspace(
      () => current,
      {
        onAction: (payload, call) => {
          writes.push(payload)
          if (call === 1) return jsonResponse(receipt)
          current = approvalItem({ status: 'queue' })
          return jsonResponse({ ok: true })
        },
      },
    )
    const user = userEvent.setup()
    render(<Workspace />)
    const itemsBefore = reads(mock, '/api/items')
    await openDesk(user)

    await waitFor(() => expect(writes).toHaveLength(1))
    await waitFor(() => expect(reads(mock, '/api/items')).toBeGreaterThan(itemsBefore))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('批准结果未确认（服务回执无法解析）')
    expect(alert).toHaveTextContent('已重新读取工单，当前仍待批准')
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    await pause()
    expect(writes).toHaveLength(1)

    const retry = await screen.findAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].request_id).toBe(writes[0].request_id)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(await screen.findByTestId('approval-notice')).toHaveTextContent('已批准')
  })
})

describe('#845 approval failure lock survives switching records', () => {
  it('keeps the same-candidate lock and request identity after switching to another collaboration record and back', async () => {
    const writes: Record<string, unknown>[] = []
    let failReads = false
    let current = approvalItem()
    const conv1 = makeConv({ id: 'c1', issue_id: '42' })
    const conv2 = makeConv({ id: 'c2', issue_id: '43' })
    const other = makeItem({
      issue: { id: '43', title: '另一条协作记录', body: '' },
      status: 'running',
      pr: { id: '', branch: '', head: '', base: '' },
    })
    const mock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv1, conv2] })
      if (path === '/api/actions') {
        writes.push(JSON.parse(String(init?.body)) as Record<string, unknown>)
        if (writes.length === 1) {
          failReads = true
          return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
        }
        current = approvalItem({ status: 'queue' })
        return jsonResponse({ ok: true })
      }
      if (failReads && (
        path.startsWith('/api/items?project=demo') ||
        path.includes('/api/conversations/') ||
        path.startsWith('/api/issues/discussion')
      )) {
        return new Response('{"error":"read failed"}', { status: 503, headers: { 'Content-Type': 'application/json' } })
      }
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [current, other] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv1)
      if (path.includes('/api/conversations/c2')) return jsonResponse(conv2)
      if (path.startsWith('/api/issues/discussion')) {
        const issue = new URLSearchParams(path.split('?')[1] ?? '').get('issue')
        const conv = issue === '43' ? conv2 : conv1
        const item = issue === '43' ? other : current
        return jsonResponse({ ...conv, project: 'demo', issue_id: issue, messages: [], item })
      }
      if (path.startsWith('/api/logs/collaboration')) {
        const issue = new URLSearchParams(path.split('?')[1] ?? '').get('issue') ?? '42'
        return jsonResponse(collaboration(issue))
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', mock)
    const user = userEvent.setup()
    const view = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)

    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(writes).toHaveLength(1))
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()

    failReads = false
    // #1145: switching records names the exact project+issue again.
    view.rerender(<Workspace focusIssue={{ project: 'demo', issue: '43', nonce: 2 }} />)
    await screen.findByRole('heading', { name: /另一条协作记录/ })
    view.rerender(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 3 }} />)
    await screen.findByRole('heading', { name: /登录页记住我/ })

    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    const lockedApprove = screen.getAllByRole('button', { name: '批准交付' })
    expect(lockedApprove[0]).toBeDisabled()
    fireEvent.click(lockedApprove[0])
    await pause()
    expect(writes).toHaveLength(1)

    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('已重新读取工单，当前仍待批准')
    const retry = screen.getAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(writes).toHaveLength(2))
    expect(writes[1].request_id).toBe(writes[0].request_id)
    expect(await screen.findByTestId('approval-notice')).toHaveTextContent('已批准')
  })
})

describe('#845 approval recovery survives project A→B→A switches (same issue number and candidate)', () => {
  function multiProjectDesk(options: {
    items: () => Record<'demo' | 'beta', Item>
    onAction: (body: Record<string, unknown>, counts: { demo: number; beta: number }) => Response | Promise<Response>
    failRead?: (project: 'demo' | 'beta') => boolean
    gateRead?: (path: string, project: 'demo' | 'beta') => Promise<void> | null
  }) {
    const demoConv = makeConv({ id: 'cd', project: 'demo', issue_id: '42' })
    const betaConv = makeConv({ id: 'cb', project: 'beta', issue_id: '42' })
    const counts = { demo: 0, beta: 0 }
    const mock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.endsWith('/api/status')) return jsonResponse({ projects: [] })
      if (path.endsWith('/api/projects')) return jsonResponse({ projects: ['demo', 'beta'], model_enabled: true })
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [demoConv, betaConv] })
      if (path === '/api/actions') {
        const body = JSON.parse(String(init?.body)) as Record<string, unknown>
        const project = body.project === 'beta' ? 'beta' : 'demo'
        counts[project]++
        return options.onAction(body, counts)
      }
      const project: 'demo' | 'beta' = path.includes('project=beta') || path.includes('/api/conversations/cb')
        ? 'beta'
        : 'demo'
      if (options.failRead?.(project)) {
        return new Response('{"error":"read failed"}', { status: 503, headers: { 'Content-Type': 'application/json' } })
      }
      const gate = options.gateRead?.(path, project)
      if (gate) await gate
      const items = options.items()
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [items.demo] })
      if (path.startsWith('/api/items?project=beta')) return jsonResponse({ items: [items.beta] })
      if (path.includes('/api/conversations/cd')) return jsonResponse(demoConv)
      if (path.includes('/api/conversations/cb')) return jsonResponse(betaConv)
      if (path.startsWith('/api/issues/discussion')) {
        const conv = project === 'beta' ? betaConv : demoConv
        return jsonResponse({ ...conv, project, issue_id: '42', messages: [], item: items[project] })
      }
      if (path.startsWith('/api/logs/collaboration')) {
        return jsonResponse({ project, issue: '42', members: [], review: { rounds: [], ready: false } })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', mock)
    return { mock, counts }
  }

  function candidate(project: 'demo' | 'beta', status: 'approval' | 'queue' = 'approval') {
    const title = project === 'demo' ? 'Demo 审批工单' : 'Beta 审批工单'
    return approvalItem({
      project,
      issue: { id: '42', title, body: '' },
      status,
      approval: { reason: `${title} 要求人工批准`, head: 'abcd0123456789', base: 'base1111' },
    })
  }

  it('keeps A read-only and its request id across A→B→A, while B approves independently', async () => {
    let demoStatus: 'approval' | 'queue' = 'approval'
    let betaStatus: 'approval' | 'queue' = 'approval'
    let failDemo = false
    const demoWrites: Record<string, unknown>[] = []
    const betaWrites: Record<string, unknown>[] = []
    multiProjectDesk({
      items: () => ({ demo: candidate('demo', demoStatus), beta: candidate('beta', betaStatus) }),
      failRead: (project) => project === 'demo' && failDemo,
      onAction: (body) => {
        if (body.project === 'demo') {
          demoWrites.push(body)
          if (demoWrites.length === 1) {
            failDemo = true
            return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
          }
          demoStatus = 'queue'
          return jsonResponse({ ok: true })
        }
        betaWrites.push(body)
        betaStatus = 'queue'
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    approvalFocusRerender = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />).rerender

    // A: unknown receipt and failed readback → read-only lock on the candidate.
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 1)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(demoWrites).toHaveLength(1))
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()

    // B has the same issue number and head/base, but is an independent project.
    failDemo = false
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await focusTicket(user, /#42 Beta 审批工单/, 'beta', 2)
    const betaApprove = await screen.findAllByRole('button', { name: '批准交付' })
    expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument()
    await waitFor(() => expect(betaApprove[0]).toBeEnabled())
    await user.click(betaApprove[0])
    await waitFor(() => expect(betaWrites).toHaveLength(1))
    expect(betaWrites[0].request_id).not.toBe(demoWrites[0].request_id)

    // Return to A through the ordinary conversation list: still locked.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 3)
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    const lockedApprove = screen.getAllByRole('button', { name: '批准交付' })
    expect(lockedApprove[0]).toBeDisabled()
    fireEvent.click(lockedApprove[0])
    await pause()
    expect(demoWrites).toHaveLength(1)
    expect(await screen.findByRole('alert')).toHaveTextContent('读取工单最新状态失败')

    // Explicit read-only check succeeds, then the next approve reuses the
    // original unconfirmed request identity.
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('已重新读取工单，当前仍待批准')
    const retry = screen.getAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(demoWrites).toHaveLength(2))
    expect(demoWrites[1].request_id).toBe(demoWrites[0].request_id)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(await screen.findByTestId('approval-notice')).toHaveTextContent('已批准')
  })

  it('cannot resubmit while A POST is in flight across A→B→A and keeps B independent', async () => {
    let releaseAction!: (response: Response) => void
    const pendingAction = new Promise<Response>((resolve) => {
      releaseAction = resolve
    })
    let demoStatus: 'approval' | 'queue' = 'approval'
    let betaStatus: 'approval' | 'queue' = 'approval'
    let failDemo = false
    const demoWrites: Record<string, unknown>[] = []
    const betaWrites: Record<string, unknown>[] = []
    multiProjectDesk({
      items: () => ({ demo: candidate('demo', demoStatus), beta: candidate('beta', betaStatus) }),
      failRead: (project) => project === 'demo' && failDemo,
      onAction: (body) => {
        if (body.project === 'demo') {
          demoWrites.push(body)
          return pendingAction
        }
        betaWrites.push(body)
        betaStatus = 'queue'
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    approvalFocusRerender = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />).rerender

    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 1)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(demoWrites).toHaveLength(1))

    // B approves independently while A's POST is still pending.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await focusTicket(user, /#42 Beta 审批工单/, 'beta', 2)
    const betaApprove = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(betaApprove[0])
    await waitFor(() => expect(betaWrites).toHaveLength(1))
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))

    // Back to A while the original POST is still in flight: no second POST.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 3)
    const pendingApprove = await screen.findAllByRole('button', { name: '批准交付' })
    expect(pendingApprove[0]).toBeDisabled()
    fireEvent.click(pendingApprove[0])
    await pause()
    expect(demoWrites).toHaveLength(1)

    // The old page's late failure still locks A for the new page.
    failDemo = true
    await act(async () => {
      releaseAction(new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } }))
    })
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()
    expect(demoWrites).toHaveLength(1)
  })

  it('cannot resubmit while A readback is in flight across A→B→A and keeps B independent', async () => {
    let demoStatus: 'approval' | 'queue' = 'approval'
    let betaStatus: 'approval' | 'queue' = 'approval'
    let holdDemoReads = false
    let allowNewDemoReads = false
    let readStarted = false
    let releaseReads!: () => void
    const gate = new Promise<void>((resolve) => {
      releaseReads = resolve
    })
    const demoWrites: Record<string, unknown>[] = []
    const betaWrites: Record<string, unknown>[] = []
    multiProjectDesk({
      items: () => ({ demo: candidate('demo', demoStatus), beta: candidate('beta', betaStatus) }),
      gateRead: (path, project) => {
        if (
          holdDemoReads && !allowNewDemoReads && project === 'demo' &&
          (path.includes('/api/conversations/cd') || path.startsWith('/api/items?project=demo') || path.startsWith('/api/issues/discussion'))
        ) {
          readStarted = true
          return gate
        }
        return null
      },
      onAction: (body) => {
        if (body.project === 'demo') {
          demoWrites.push(body)
          holdDemoReads = true
          return jsonResponse({ ok: true })
        }
        betaWrites.push(body)
        betaStatus = 'queue'
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    approvalFocusRerender = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />).rerender

    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 1)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(demoWrites).toHaveLength(1))
    await waitFor(() => expect(readStarted).toBe(true))

    // B approves independently while A's readback is still pending.
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await focusTicket(user, /#42 Beta 审批工单/, 'beta', 2)
    const betaApprove = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(betaApprove[0])
    await waitFor(() => expect(betaWrites).toHaveLength(1))
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))

    // New A reads are allowed again, but the old pending readback still keeps
    // the candidate busy so no second POST can be sent.
    allowNewDemoReads = true
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 3)
    const pendingApprove = await screen.findAllByRole('button', { name: '批准交付' })
    expect(pendingApprove[0]).toBeDisabled()
    fireEvent.click(pendingApprove[0])
    await pause()
    expect(demoWrites).toHaveLength(1)

    await act(async () => {
      demoStatus = 'queue'
      releaseReads()
      await gate
    })
    // The old page's late readback succeeded (ticket already queued), but it
    // is not the current page's own verification: approval stays read-only
    // while the real success receipt notice is preserved.
    await waitFor(() => expect(screen.getByTestId('approval-read-check')).toBeEnabled())
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()
    fireEvent.click(screen.getAllByRole('button', { name: '批准交付' })[0])
    await pause()
    expect(demoWrites).toHaveLength(1)
    expect(await screen.findByRole('alert')).toHaveTextContent('当前页面尚未核对最新状态')
    expect(screen.getByTestId('approval-notice')).toHaveTextContent('已收到批准回执')

    // The current page's explicit read-only check reconciles the queued
    // ticket: the approve entry is gone, the success notice stays and no
    // failure is invented.
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getByTestId('approval-notice')).toHaveTextContent('已收到批准回执')
    expect(demoWrites).toHaveLength(1)
  })

  it('keeps an unknown receipt pending until the current page verifies, even when an old page readback succeeds', async () => {
    let demoStatus: 'approval' | 'queue' = 'approval'
    let betaStatus: 'approval' | 'queue' = 'approval'
    let holdDemoReads = false
    let allowNewDemoReads = false
    let readStarted = false
    let releaseReads!: () => void
    const gate = new Promise<void>((resolve) => {
      releaseReads = resolve
    })
    const demoWrites: Record<string, unknown>[] = []
    multiProjectDesk({
      items: () => ({ demo: candidate('demo', demoStatus), beta: candidate('beta', betaStatus) }),
      gateRead: (path, project) => {
        if (
          holdDemoReads && !allowNewDemoReads && project === 'demo' &&
          (path.includes('/api/conversations/cd') || path.startsWith('/api/items?project=demo') || path.startsWith('/api/issues/discussion'))
        ) {
          readStarted = true
          return gate
        }
        return null
      },
      onAction: (body) => {
        if (body.project === 'demo') {
          demoWrites.push(body)
          if (demoWrites.length === 1) {
            holdDemoReads = true
            return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
          }
          demoStatus = 'queue'
          return jsonResponse({ ok: true })
        }
        betaStatus = 'queue'
        return jsonResponse({ ok: true })
      },
    })
    const user = userEvent.setup()
    approvalFocusRerender = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />).rerender

    // A: unknown receipt, readback held in flight.
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 1)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(demoWrites).toHaveLength(1))
    await waitFor(() => expect(readStarted).toBe(true))

    // Switch away and back while the old page's readback is still pending.
    allowNewDemoReads = true
    await user.selectOptions(screen.getByLabelText('选择项目'), 'beta')
    await focusTicket(user, /#42 Beta 审批工单/, 'beta', 2)
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 3)

    // The old page's readback succeeds and the ticket is still awaiting
    // approval, but that is not the current page's verification: the
    // candidate stays read-only and keeps the original request identity.
    await act(async () => {
      releaseReads()
      await gate
    })
    await waitFor(() => expect(screen.getByTestId('approval-read-check')).toBeEnabled())
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()
    fireEvent.click(screen.getAllByRole('button', { name: '批准交付' })[0])
    await pause()
    expect(demoWrites).toHaveLength(1)
    expect(await screen.findByRole('alert')).toHaveTextContent('当前页面尚未核对最新状态')

    // The current page's explicit read-only check reconciles the still
    // pending ticket, then a resubmit reuses the original request identity.
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    expect(await screen.findByRole('alert')).toHaveTextContent('已重新读取工单，当前仍待批准')
    const retry = screen.getAllByRole('button', { name: '批准交付' })
    await waitFor(() => expect(retry[0]).toBeEnabled())
    await user.click(retry[0])
    await waitFor(() => expect(demoWrites).toHaveLength(2))
    expect(demoWrites[1].request_id).toBe(demoWrites[0].request_id)
    await waitFor(() => expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0))
  })

  it('does not let an old page read-check unlock the current still-unverified A page', async () => {
    let demoStatus: 'approval' | 'queue' = 'approval'
    let betaStatus: 'approval' | 'queue' = 'approval'
    let failDemo = false
    let holdRecheckReads = false
    let allowNewDemoReads = false
    let readStarted = false
    let releaseReads!: () => void
    const gate = new Promise<void>((resolve) => {
      releaseReads = resolve
    })
    const demoWrites: Record<string, unknown>[] = []
    multiProjectDesk({
      items: () => ({ demo: candidate('demo', demoStatus), beta: candidate('beta', betaStatus) }),
      failRead: (project) => project === 'demo' && failDemo,
      gateRead: (path, project) => {
        if (
          holdRecheckReads && !allowNewDemoReads && project === 'demo' &&
          (path.includes('/api/conversations/cd') || path.startsWith('/api/items?project=demo') || path.startsWith('/api/issues/discussion'))
        ) {
          readStarted = true
          return gate
        }
        return null
      },
      onAction: (body) => {
        demoWrites.push(body)
        failDemo = true
        return new Response('{"error":"boom"}', { status: 500, headers: { 'Content-Type': 'application/json' } })
      },
    })
    const user = userEvent.setup()
    approvalFocusRerender = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />).rerender

    // Establish A's read-only lock.
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 1)
    await user.click((await screen.findAllByRole('button', { name: '批准交付' }))[0])
    await waitFor(() => expect(demoWrites).toHaveLength(1))
    expect(await screen.findByTestId('approval-read-check')).toBeInTheDocument()

    // Start a read-check on the old A page, then switch away while its
    // readback is pending.
    failDemo = false
    holdRecheckReads = true
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(readStarted).toBe(true))
    await focusTicket(user, /#42 Beta 审批工单/, 'beta', 2)

    // Return to A: the host lock is still in force while the old readback runs.
    allowNewDemoReads = true
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await focusTicket(user, /#42 Demo 审批工单/, 'demo', 3)
    const readCheck = await screen.findByTestId('approval-read-check')
    expect(readCheck).toBeDisabled()
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()

    // The old page's late readback succeeds, but must not unlock the new page.
    await act(async () => {
      releaseReads()
      await gate
    })
    await waitFor(() => expect(screen.getByTestId('approval-read-check')).toBeEnabled())
    expect(screen.getByTestId('approval-read-check')).toBeInTheDocument()
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeDisabled()
    expect(screen.queryByTestId('approval-notice')).not.toBeInTheDocument()
    expect(await screen.findByRole('alert')).toHaveTextContent('读取工单最新状态失败')

    // Only the current page's explicit read-only check clears the lock.
    await user.click(screen.getByTestId('approval-read-check'))
    await waitFor(() => expect(screen.queryByTestId('approval-read-check')).not.toBeInTheDocument())
    expect(await screen.findByRole('alert')).toHaveTextContent('已重新读取工单，当前仍待批准')
    expect(screen.getAllByRole('button', { name: '批准交付' })[0]).toBeEnabled()
    expect(demoWrites).toHaveLength(1)
  })
})
