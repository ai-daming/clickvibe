import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { mergeTimeline } from './lib/derive'
import Workspace from './components/Workspace'
import { openFixtureButton, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// Regressions for candidate 1a31a436 findings:
// (G1) Workspace.openConv sets conv(B) before the discussion request for B
// completes, so discussion data left over from a successfully loaded A leaked
// into B while B's discussion request hung. Discussion data must be bound to
// the conversation/issue identity.
// (G2) GET /api/issues/discussion returns commentMessages(): issue comments
// plus the bound conversation's own server notices only — it never carries
// the pre-issue requirement chat. The snapshot's real bound shape also holds
// local attachment-only carrier messages (role=user, text='', request_id +
// attachments) that the discussion view merges onto the comment itself.
// Replacing the snapshot wholesale drops pre-issue history; merging must keep
// it, keep the divider, and avoid duplicating bound messages.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('G1/#1145: standalone discussion data is bound to the ticket identity', () => {
  it('never shows ticket A discussion while B page is open and B discussion hangs', async () => {
    const itemA = makeItem({ issue: { id: '42', title: '工单A', body: '' }, status: 'running' })
    const itemB = makeItem({ issue: { id: '43', title: '工单B', body: '' }, status: 'running' })
    const convA = makeConv({ id: 'a', issue_id: '42', messages: [{ at: '2025-01-01T00:00:00Z', role: 'user', text: 'A 快照消息' }] })
    const convB = makeConv({ id: 'b', issue_id: '43', messages: [{ at: '2025-01-01T00:00:00Z', role: 'user', text: 'B 快照消息' }] })
    const discussionA: Message[] = [
      { at: '2025-01-01T01:00:00Z', role: 'lead', text: 'A 的 Lead 提问：部署到哪个环境？' },
    ]
    let releaseB!: (v: Response) => void
    const hangingB = new Promise<Response>((resolve) => { releaseB = resolve })
    vi.stubGlobal('fetch', vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [convA, convB] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [itemA, itemB] })
      if (path.includes('/api/conversations/a')) return jsonResponse(convA)
      if (path.includes('/api/conversations/b')) return jsonResponse(convB)
      if (path.startsWith('/api/issues/discussion?project=demo&issue=42')) return jsonResponse({ ...convA, messages: discussionA, item: itemA })
      if (path.startsWith('/api/issues/discussion?project=demo&issue=43')) return await hangingB
      throw new Error('unexpected fetch: ' + path)
    }))
    const view = render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    // A loads fully, including its successful discussion read.
    expect(await screen.findByText(/A 的 Lead 提问/)).toBeInTheDocument()
    // Switch to B: B's discussion hangs, so only the desk shows; A's
    // delivered discussion must never leak into B's page.
    view.rerender(<Workspace focusIssue={{ project: 'demo', issue: '43', nonce: 2 }} />)
    // While B's discussion hangs, nothing of A may show.
    await new Promise((r) => setTimeout(r, 50))
    expect(screen.queryByText(/A 的 Lead 提问/)).not.toBeInTheDocument()
    // Even after B's discussion finally resolves late, only B's own
    // discussion content may appear.
    releaseB(jsonResponse({ ...convB, messages: [{ at: '2025-01-01T01:00:00Z', role: 'lead', text: 'B 的 Lead 提问' }], item: itemB }))
    expect(await screen.findByText('B 的 Lead 提问')).toBeInTheDocument()
    expect(screen.queryByText(/A 的 Lead 提问/)).not.toBeInTheDocument()
    expect(screen.queryByText('A 快照消息')).not.toBeInTheDocument()
  })
})

describe('G2: merged timeline keeps pre-issue history without duplicates', () => {
  // Real contract shape observed from engine.go convView + commentMessages:
  // - GET /api/conversations/{id} (bound) keeps pre-binding user/assistant
  //   messages, server notices (with request_id), and for bound uploads a
  //   local role=user carrier with text="" + request_id + attachments;
  //   bound text-only comments have no local message at all.
  // - GET /api/issues/discussion returns issue comments (user/lead) plus the
  //   bound conversation's local server notices verbatim (same at/role/text,
  //   no request_id), with local attachment bytes merged onto their comment.
  const shot = { name: 'shot.png', ref: '/api/conversations/c1/materials/m1', id: 'm1', content_type: 'image/png', size: 10 }
  const note = { name: 'note.txt', ref: '/api/conversations/c1/materials/m2', id: 'm2', content_type: 'text/plain', size: 6 }
  const conv: ConvView = makeConv({
    id: 'c1',
    issue_id: '42',
    confirms: { '1': { issue_id: '42', title: '登录页记住我', at: '2025-01-01T01:00:00Z' } },
    messages: [
      // Pre-binding requirement history — only ever local.
      { at: '2025-01-01T00:00:00Z', role: 'user', text: '帮我做登录页记住我' },
      { at: '2025-01-01T00:01:00Z', role: 'assistant', text: '好的，我整理需求草稿', draft_version: 1 },
      // Server notice appended at confirmation — echoed by the discussion.
      { at: '2025-01-01T01:00:01Z', role: 'server', text: '已创建 Issue #42。等待 Team 领取。', request_id: 'created-42' },
      // Later local server notice — also echoed by the discussion.
      { at: '2025-01-01T01:00:05Z', role: 'server', text: '工单已进入开发，Team 即刻开工', request_id: 'evt-1' },
      // Real bound upload carriers: empty text + request_id + attachments.
      { at: '2025-01-01T01:05:01Z', role: 'user', text: '', request_id: 'round-1', attachments: [shot] },
      { at: '2025-01-01T01:06:01Z', role: 'user', text: '', request_id: 'round-2', attachments: [note] },
    ],
  })
  const discussion: Message[] = [
    { at: '2025-01-01T01:00:01Z', role: 'server', text: '已创建 Issue #42。等待 Team 领取。' },
    { at: '2025-01-01T01:00:05Z', role: 'server', text: '工单已进入开发，Team 即刻开工' },
    { at: '2025-01-01T01:01:00Z', role: 'user', text: '补充说明' },
    { at: '2025-01-01T01:05:00Z', role: 'user', text: '补充截图', attachments: [shot] },
    { at: '2025-01-01T01:06:00Z', role: 'user', text: '[附件]', attachments: [note] },
    { at: '2025-01-01T02:00:00Z', role: 'lead', text: 'Lead 提问：测试账号用哪个？' },
  ]
  const item: Item = makeItem({ status: 'running' })

  function stub() {
    return vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) return jsonResponse({ messages: discussion })
      throw new Error('unexpected fetch: ' + path)
    })
  }

  // #1145: the requirements conversation keeps its own snapshot (pre-issue
  // history, mirrored notices, upload carriers) exactly once; the ticket's
  // discussion-only content (issue comments, Lead questions) lives on the
  // standalone (project, issue) ticket page, reached through the record.
  it('keeps pre-issue history in the intake conversation and the discussion on the ticket page', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', stub())
    render(<Workspace />)
    await user.click(await openFixtureButton(/#42 登录页记住我/))
    // Pre-issue history and the mirrored notices render exactly once.
    expect(await screen.findByText('帮我做登录页记住我')).toBeInTheDocument()
    expect(screen.getByText('好的，我整理需求草稿')).toBeInTheDocument()
    expect(screen.getAllByText('已创建 Issue #42。等待 Team 领取。')).toHaveLength(1)
    expect(screen.getAllByText('工单已进入开发，Team 即刻开工')).toHaveLength(1)
    // Bound uploads stay attached to their carriers once.
    expect(screen.getAllByLabelText('下载 shot.png')).toHaveLength(1)
    expect(screen.getAllByLabelText('下载 note.txt')).toHaveLength(1)
    // Discussion-only content is not pulled into the conversation view.
    expect(screen.queryByText('补充说明')).toBeNull()
    expect(screen.queryByText(/Lead 提问：测试账号用哪个？/)).toBeNull()
    // The creation divider still separates pre-binding history from the
    // post-confirmation flow inside the conversation.
    const container = screen.getByTestId('issue-divider').parentElement!.parentElement as HTMLElement
    const children = Array.from(container.children)
    const dividerIndex = children.findIndex((el) => el.querySelector('[data-testid="issue-divider"]'))
    const historyIndex = children.findIndex((el) => el.textContent?.includes('帮我做登录页记住我'))
    expect(historyIndex).toBeLessThan(dividerIndex)

    // The ticket's standalone page carries the discussion-only content.
    // (The source-less legacy entry also opens its ticket detail, which
    // repeats the comments in its own view; the flow itself renders each
    // discussion item exactly once.)
    await user.click(screen.getByRole('button', { name: '关联工单 #42，查看工单' }))
    const flow = within(await screen.findByTestId('chat-flow'))
    expect(flow.getAllByText('补充说明')).toHaveLength(1)
    expect(flow.getAllByText(/Lead 提问：测试账号用哪个？/)).toHaveLength(1)
    expect(flow.getAllByText('已创建 Issue #42。等待 Team 领取。')).toHaveLength(1)
    // (The standalone flow keeps the upload comments; their attachments
    // ride on the discussion's comment shape.)
    expect(flow.queryByText('帮我做登录页记住我')).toBeNull()
  })

  it('keeps identical text at different times and drops only mirrored copies (pure function)', () => {
    const local: Message[] = [
      { at: '2025-01-01T00:00:00Z', role: 'user', text: '建单前消息' },
      { at: '2025-01-01T01:00:00Z', role: 'server', text: '通知', request_id: 'evt-1' },
      { at: '2025-01-01T01:05:01Z', role: 'user', text: '', request_id: 'round-1', attachments: [shot] },
      // Same words at another time is a distinct message, not a duplicate.
      { at: '2025-01-01T01:10:00Z', role: 'user', text: '好的' },
    ]
    const disc: Message[] = [
      { at: '2025-01-01T01:00:00Z', role: 'server', text: '通知' }, // mirrored local notice
      { at: '2025-01-01T01:05:00Z', role: 'user', text: '带图', attachments: [shot] }, // mirrors carrier
      { at: '2025-01-01T01:20:00Z', role: 'user', text: '好的' }, // same text, later time
      { at: '2025-01-01T02:00:00Z', role: 'lead', text: '提问' },
    ]
    const merged = mergeTimeline(local, disc)
    expect(merged.map((m) => m.text)).toEqual(['建单前消息', '通知', '带图', '好的', '好的', '提问'])
    expect(merged.filter((m) => m.text === '带图')[0].attachments).toHaveLength(1)
    expect(mergeTimeline(local, null)).toBe(local)
    expect(mergeTimeline(local, [])).toBe(local)
  })
})
