import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import { fireEvent } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import type { ApprovalContext, Item } from './api/types'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// A real macrotask yield that keeps working while fake timers are
// installed: React commits through the event loop, which vitest's
// fake-timer advance does not pump by itself.
const realYield = () =>
  new Promise<void>((resolve) => (globalThis as unknown as { setImmediate: (cb: () => void) => void }).setImmediate(resolve))

// #668 Web Console regression coverage through the real workbench entry:
// the issue discussion target (the same path used by an ops jump) renders
// the Server's approval decision facts, refreshes them with the item, and
// keeps the existing candidate-bound approve action intact.

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  vi.useRealTimers()
  localStorage.clear()
  resetPendingWritesForTest()
})

function setupIssueWorkspace(
  getItem: () => Item,
  options: {
    onAction?: (body: Record<string, unknown>) => Response | Promise<Response>
    onTalk?: (body: Record<string, unknown>) => void
    // #953: the explicit ticket note posts to the issue branch of talk
    // (project+issue+request_id, never conversation_id). Returning a
    // response lets a test settle the write; the default accepts it.
    onNote?: (body: Record<string, unknown>) => Response | Promise<Response>
  } = {},
) {
  const conv = makeConv({ id: 'issue:demo#668', project: 'demo', issue_id: '668' })
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
    if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [] })
    if (path.endsWith('/api/items')) return jsonResponse({ items: [getItem()] })
    if (path.startsWith('/api/issues/discussion')) {
      const item = getItem()
      return jsonResponse({ ...conv, project: 'demo', issue_id: item.issue.id, messages: [], item })
    }
    if (path.startsWith('/api/logs/collaboration')) {
      const issue = new URLSearchParams(path.split('?')[1] ?? '').get('issue') ?? '668'
      return jsonResponse({ project: 'demo', issue, members: [], review: { rounds: [], ready: false } })
    }
    if (path === '/api/conversations/talk') {
      const body = JSON.parse(String(init?.body)) as Record<string, unknown>
      if (typeof body.issue === 'string') {
        if (options.onNote) return options.onNote(body)
        return jsonResponse({ ok: true })
      }
      // The main input only reaches the conversation's assistant; a
      // source-less direct entry keeps its synthetic id echoed back.
      options.onTalk?.(body)
      return jsonResponse({ conversation_id: conv.id, reply: '' })
    }
    if (path === '/api/actions') {
      const body = JSON.parse(String(init?.body)) as Record<string, unknown>
      if (options.onAction) return options.onAction(body)
      return jsonResponse({ ok: true })
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

function approvalItem(approval?: ApprovalContext, url = 'https://github.com/ai-daming/clickvibe/pull/656', head = 'abcd0123456789') {
  const item = makeItem({
    project: 'demo',
    issue: { id: '668', title: '审批详情迁移', body: '' },
    status: 'approval',
    pr: { id: '656', branch: 'candidate', head, base: 'base', url },
  })
  if (approval) item.approval = approval
  return item
}

describe('#668 Web Console approval evidence', () => {
  it('renders complete approval facts and keeps long paths and markup as text', async () => {
    const markup = '<b>路径与审查文字</b>'
    const paths = Array.from({ length: 120 }, (_, i) => `.github/workflows/check-${i}.yml`)
    paths.push('docs/' + 'long-'.repeat(80) + markup)
    const item = approvalItem(
      {
        reason: '候选命中受保护路径',
        protected_paths: paths,
        source: '合并队列重验',
        reapproval_reason: '受保护路径的改动与原批准范围不同',
        stats: { files: 121, additions: 432, deletions: 123 },
        delivery_summary: '更新交付规则\n' + markup,
        review_summary: '独立审查通过\n' + '逐项核对结果。'.repeat(100) + markup,
        ci_status: 'passed',
      },
      'https://github.com/ai-daming/clickvibe/pull/656',
      'a31b2752242bbb3028f5d3867e10b88f1778c353',
    )
    setupIssueWorkspace(() => item)
    render(<Workspace focusIssue={{ project: 'demo', issue: '668', nonce: 1 }} />)

    const panel = await screen.findByTestId('approval-evidence')
    expect(within(screen.getByTestId('delivery-approval-card')).getByTestId('approval-evidence')).toBe(panel)
    const lines = Array.from(panel.querySelectorAll('p')).map((p) => p.textContent)
    expect(lines.slice(0, 8)).toEqual([
      '审批原因：候选命中受保护路径',
      '候选来源：合并队列重验',
      '再次审批原因：受保护路径的改动与原批准范围不同',
      '改动统计：121 个文件，+432 / −123',
      '逐文件变更：该记录未提供文件明细',
      '交付摘要：更新交付规则\n' + markup,
      'Reviewer 审查结论：独立审查通过\n' + '逐项核对结果。'.repeat(100) + markup,
      '托管 CI：通过',
    ])

    const list = within(panel).getByRole('list', { name: '受保护路径（121 个）' })
    expect(list).toHaveAttribute('tabindex', '0')
    expect(list).toHaveClass('max-h-56', 'overflow-auto')
    expect(Array.from(list.querySelectorAll('li')).map((li) => li.textContent)).toEqual(paths)
    expect(panel.querySelector('b')).toBeNull()
    expect(panel.querySelector('img')).toBeNull()
    expect(panel.querySelector('script')).toBeNull()

    const link = within(panel).getByRole('link', { name: '查看候选 PR' })
    expect(link).toHaveAttribute('href', 'https://github.com/ai-daming/clickvibe/pull/656')
    expect(link).toHaveAttribute('target', '_blank')
    expect(link).toHaveAttribute('rel', 'noopener noreferrer')
  })

  it.each([
    {
      name: 'legacy record with a valid PR link',
      approval: undefined,
      url: 'https://example.com/pull/656',
      stats: '暂不可用',
      reason: '审批依据暂不可用',
      linkVisible: true,
    },
    {
      name: 'missing stats and an unsafe javascript link',
      approval: { reason: '项目要求人工审批' },
      url: 'javascript:void(0)',
      stats: '暂不可用',
      reason: '项目要求人工审批',
      linkVisible: false,
    },
    {
      name: 'measured zeros and a credential-bearing link',
      approval: { reason: '项目要求人工审批', stats: { files: 0, additions: 0, deletions: 0 } },
      url: 'https://user:pass@example.com/pull/656',
      stats: '0 个文件，+0 / −0',
      reason: '项目要求人工审批',
      linkVisible: false,
    },
  ])('degrades safely and preserves approval binding: $name', async ({ approval, url, stats, reason, linkVisible }) => {
    const head = 'abcd0123456789'
    let current = approvalItem(approval, url, head)
    const writes: Record<string, unknown>[] = []
    setupIssueWorkspace(() => current, {
      onAction: (body) => {
        writes.push(body)
        current = { ...current, status: 'queue' }
        return jsonResponse({ ok: true })
      },
    })
    render(<Workspace focusIssue={{ project: 'demo', issue: '668', nonce: 1 }} />)

    const panel = await screen.findByTestId('approval-evidence')
    expect(panel).toHaveTextContent('改动统计：' + stats)
    expect(panel).toHaveTextContent('审批原因：' + reason)
    expect(panel).toHaveTextContent('托管 CI：暂不可用')
    expect(panel).not.toHaveTextContent('再次审批原因：')
    if (stats === '0 个文件，+0 / −0') {
      // Go omits files for zero files; measured all-zero stats stay 0 files.
      expect(panel).toHaveTextContent('当前候选逐文件变更（0 个文件）')
      expect(within(panel).queryByTestId('files-unavailable')).not.toBeInTheDocument()
    }

    const links = within(panel).queryAllByRole('link')
    if (linkVisible) {
      expect(links).toHaveLength(1)
      expect(links[0]).toHaveAttribute('href', url)
    } else {
      expect(links).toHaveLength(0)
      expect(panel).toHaveTextContent('PR 链接：暂不可用')
      const anchors = Array.from(document.querySelectorAll('a'))
      expect(anchors.some((a) => (a.getAttribute('href') ?? '').includes(url))).toBe(false)
    }

    const user = userEvent.setup()
    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    expect(buttons.length).toBeGreaterThan(0)
    await user.click(buttons[0])
    await vi.waitFor(() => expect(writes).toHaveLength(1))
    const { request_id, ...payload } = writes[0]
    expect(request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(payload).toEqual({
      project: 'demo',
      issue: '668',
      expected_status: 'approval',
      expected_wait_id: '',
      head,
      base: 'base',
      action: 'approve',
    })
    await vi.waitFor(() => expect(screen.queryByTestId('approval-evidence')).not.toBeInTheDocument())
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
  })

  it('refreshes approval evidence from the explicit detail note and clears it after approval', async () => {
    const head = 'feed1234'
    let current = approvalItem(
      {
        reason: '首次审批原因',
        source: '首次交付',
        protected_paths: ['AGENTS.md'],
        stats: { files: 1, additions: 2, deletions: 0 },
        ci_status: 'passed',
      },
      'https://github.com/ai-daming/clickvibe/pull/656',
      head,
    )
    const writes: Record<string, unknown>[] = []
    const notes: Record<string, unknown>[] = []
    const talks: Record<string, unknown>[] = []
    const fetchMock = setupIssueWorkspace(
      () => current,
      {
        onNote: (body) => {
          notes.push(body)
          return jsonResponse({ ok: true })
        },
        onTalk: (body) => {
          talks.push(body)
        },
        onAction: (body) => {
          writes.push(body)
          current = { ...current, status: 'queue' }
          return jsonResponse({ ok: true })
        },
      },
    )
    render(<Workspace focusIssue={{ project: 'demo', issue: '668', nonce: 1 }} />)

    const panel = await screen.findByTestId('approval-evidence')
    expect(panel).toHaveTextContent('审批原因：首次审批原因')
    expect(within(panel).getByRole('list', { name: '受保护路径（1 个）' })).toHaveTextContent('AGENTS.md')
    // The source-less direct entry opens the standalone ticket detail; the
    // explicit note lives there, the assistant input underneath is not the
    // ticket's comment channel.
    await screen.findByTestId('ticket-detail-title')

    current = approvalItem(
      {
        reason: '合并队列重验命中受保护路径',
        source: '合并队列重验',
        reapproval_reason: '受保护改动与原批准范围不同',
        protected_paths: ['AGENTS.md', '.github/workflows/ci.yml'],
        stats: { files: 2, additions: 5, deletions: 1 },
        delivery_summary: '新交付摘要',
        review_summary: '新审查结论',
        ci_status: 'passed',
      },
      'https://github.com/ai-daming/clickvibe/pull/656',
      head,
    )
    const discussionCalls = () =>
      fetchMock.mock.calls.filter(([path]) => String(path).startsWith('/api/issues/discussion')).length

    // The assistant input never publishes to the ticket (#953: dialogs
    // always reach the assistant, by the conversation's own id).
    const user = userEvent.setup()
    await user.type(screen.getByLabelText('需求讨论输入框'), '触发审批刷新')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await vi.waitFor(() => expect(talks).toHaveLength(1))
    expect(talks[0]).toMatchObject({ project: 'demo', conversation_id: 'issue:demo#668' })
    expect(talks[0].issue).toBeUndefined()
    expect(notes).toHaveLength(0)
    expect(writes).toHaveLength(0)

    // The real path: an explicit note from the standalone detail writes
    // only the named material to the ticket (issue branch, its own
    // request id, never a conversation id) and reads the ticket back.
    const beforeNote = discussionCalls()
    // #999: the original conversation's own note composer now also exists;
    // this test's note belongs to the standalone detail.
    const detailNote = () => within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容')
    await user.type(detailNote(), '触发审批刷新')
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await vi.waitFor(() => expect(notes).toHaveLength(1))
    const { request_id: noteRequestId, ...notePayload } = notes[0]
    expect(noteRequestId).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(notePayload).toEqual({
      project: 'demo',
      issue: '668',
      text: '触发审批刷新',
      attachments: [],
      // #876: the detail pins the current wait identity — approval carries
      // an explicit empty expectation and the Server verifies it.
      expected_wait_id: '',
    })
    await vi.waitFor(() => expect(discussionCalls()).toBeGreaterThan(beforeNote))

    const refreshed = await screen.findByTestId('approval-evidence')
    await vi.waitFor(() => expect(refreshed).toHaveTextContent('审批原因：合并队列重验命中受保护路径'))
    expect(refreshed).toHaveTextContent('再次审批原因：受保护改动与原批准范围不同')
    expect(within(refreshed).getByRole('list', { name: '受保护路径（2 个）' })).toHaveTextContent(
      '.github/workflows/ci.yml',
    )

    const buttons = await screen.findAllByRole('button', { name: '批准交付' })
    await user.click(buttons[buttons.length - 1])
    await vi.waitFor(() => expect(writes).toHaveLength(1))
    const { request_id, ...payload } = writes[0]
    expect(request_id).toMatch(/^[A-Za-z0-9_-]+$/)
    expect(payload).toEqual({
      project: 'demo',
      issue: '668',
      expected_status: 'approval',
      expected_wait_id: '',
      head,
      base: 'base',
      action: 'approve',
    })
    await vi.waitFor(() => expect(screen.queryByTestId('approval-evidence')).not.toBeInTheDocument())
    expect(screen.queryAllByRole('button', { name: '批准交付' })).toHaveLength(0)
  })

  it('keeps the detail read-back bounded and the note draft intact across parent re-renders', async () => {
    // The workspace callback handed to TicketDetail must stay identity-stable:
    // the detail's refresh depends on it and its [refresh] effect resets and
    // re-reads when it changes, so every parent re-render (its own successful
    // read-back write, a polling tick) would otherwise rebuild the callback
    // and loop the discussion read. Real entry: source-less direct issue jump.
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
    const current = approvalItem({
      reason: '首次审批原因',
      source: '首次交付',
      protected_paths: ['AGENTS.md'],
      stats: { files: 1, additions: 2, deletions: 0 },
      ci_status: 'passed',
    })
    const fetchMock = setupIssueWorkspace(() => current)
    render(<Workspace focusIssue={{ project: 'demo', issue: '668', nonce: 1 }} />)
    // React commits through the event loop, which vitest's fake-timer
    // advance does not pump; each settle also yields real macrotasks.
    const settle = async (ms = 0) => {
      // React schedules commits with (faked) timers while fetch responses
      // settle on real microtasks; alternate advancing and yielding so both
      // machines make progress.
      for (let round = 0; round < 6; round++) {
        await vi.advanceTimersByTimeAsync(ms > 0 ? Math.ceil(ms / 6) : 0)
        for (let i = 0; i < 5; i++) await realYield()
      }
    }
    await settle(50)

    expect(screen.getByTestId('ticket-detail-title')).toHaveTextContent('demo #668')
    const noteInput = () => within(screen.getByTestId('ticket-detail')).getByLabelText('留言内容') as HTMLTextAreaElement
    fireEvent.change(noteInput(), { target: { value: '父级重渲染草稿保留' } })
    expect(noteInput().value).toBe('父级重渲染草稿保留')

    const discussionCalls = () =>
      fetchMock.mock.calls.filter(([path]) => String(path).startsWith('/api/issues/discussion')).length
    const afterOpen = discussionCalls()
    // Settling the initial open adds no further reads: no loop already.
    await settle()
    await settle()
    expect(discussionCalls()).toBe(afterOpen)

    // A parent re-render from the 5s conversation poll must not rebuild the
    // detail's read-back: exactly one read (the poll's own), draft intact,
    // detail not remounted.
    await settle(5_000)
    const afterPoll = discussionCalls()
    expect(afterPoll).toBe(afterOpen + 1)
    await settle()
    expect(noteInput().value).toBe('父级重渲染草稿保留')
    expect(screen.getByTestId('ticket-detail-title')).toBeInTheDocument()
    await settle(5_000)
    expect(discussionCalls()).toBe(afterPoll + 1)

    // The explicit note's re-read is likewise bounded: exactly one read, and
    // the read-back's own parent re-render adds none.
    fireEvent.click(within(screen.getByTestId('ticket-detail')).getByRole('button', { name: '发送留言' }))
    await settle(50)
    expect(discussionCalls()).toBe(afterPoll + 2)
    expect(noteInput().value).toBe('')
    expect(screen.getByTestId('ticket-detail-title')).toBeInTheDocument()
  })
})
