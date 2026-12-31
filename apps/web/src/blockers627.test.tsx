import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ConversationList from './components/ConversationList'
import Workspace from './components/Workspace'
import { openFixtureButton, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import type { ConvView, Item, Message } from './api/types'

// Regression tests for the two blockers found on recovered candidate
// e6e40416: (F1) a running desk with a live Lead question (question_id set,
// status still running) must show 等待你答复, not Team 开发中·无需操作;
// (F2) the bound timeline must surface the Lead's question and the issue
// side discussion from GET /api/issues/discussion, with late responses
// from a superseded conversation never crossing over.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('F1: running + question_id reads as 等待你答复', () => {
  const item: Item = makeItem({ status: 'running', question_id: 'q1', detail: '请确认部署范围' })

  it('labels the conversation list entry as waiting, pinned to the top', () => {
    const convs = [
      makeConv({ id: 'busy', issue_id: '42' }),
      makeConv({ id: 'other', issue_id: '43' }),
    ]
    const itemOf = (c: ConvView) => (c.issue_id === '42' ? item : makeItem({ issue: { id: '43', title: '别的工单', body: '' } }))
    render(
      <ConversationList
        conversations={convs}
        itemOf={itemOf}
        selectedId={null}
        onSelect={() => {}}
        modelEnabled={true}
      />,
    )
    const entries = screen.getAllByRole('listitem')
    expect(entries[0]).toHaveTextContent('#42 登录页记住我')
    expect(entries[0]).toHaveTextContent('置顶')
    expect(entries[0]).toHaveTextContent('等待你答复')
  })
})

describe('F2: bound timeline shows the issue discussion', () => {
  const item: Item = makeItem({ status: 'running', question_id: 'q1', detail: '请确认部署范围' })
  const conv = makeConv({ id: 'c1', issue_id: '42', messages: [{ at: '2025-01-01T00:00:00Z', role: 'user', text: '本地快照消息' }] })
  const discussion: Message[] = [
    { at: '2025-01-01T00:00:00Z', role: 'user', text: '最初的需求描述（Issue 评论）' },
    { at: '2025-01-01T01:00:00Z', role: 'lead', text: 'Lead 提问：部署到哪个环境？' },
  ]

  function stub(discussionBody: unknown | Promise<Response>) {
    return vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.startsWith('/api/issues/discussion')) {
        return typeof discussionBody === 'object' && discussionBody !== null && 'then' in (discussionBody as object)
          ? await (discussionBody as Promise<Response>)
          : jsonResponse({ messages: discussionBody, item: {
            ...item, result: { kind: 'needs_input', question: '请确认部署范围', wait_id: 'q1' },
          } })
      }
      throw new Error('unexpected fetch: ' + path)
    })
  }

  it('renders Lead questions and issue comments in the bound timeline', async () => {
    vi.stubGlobal('fetch', stub(discussion))
    // #1145: the issue discussion timeline lives on the exact (project,
    // issue) standalone ticket work page.
    render(<Workspace focusIssue={{ project: 'demo', issue: '42', nonce: 1 }} />)
    expect(await screen.findByText(/Lead 提问：部署到哪个环境？/)).toBeInTheDocument()
    expect(screen.getByText(/最初的需求描述（Issue 评论）/)).toBeInTheDocument()
    // The badge in the header reads the question as waiting on the user
    // (the pinned list entry carries the same label).
    expect(screen.getAllByText('等待你答复').length).toBeGreaterThan(0)
    // The decision card carries the Lead question detail.
    expect(screen.getByTestId('decision-waiting')).toHaveTextContent('请确认部署范围')
  })

  it('falls back to the snapshot timeline when the discussion read fails', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', stub(new Response('{"error":"boom"}', { status: 500 })))
    render(<Workspace />)
    await user.click(await openFixtureButton(/#42 登录页记住我/))
    expect(await screen.findByText('本地快照消息')).toBeInTheDocument()
    expect(screen.queryByText(/Lead 提问/)).not.toBeInTheDocument()
  })

  it('never lets a late discussion response cross into a switched conversation', async () => {
    let release!: (v: Response) => void
    const slow = new Promise<Response>((resolve) => {
      release = resolve
    })
    const convB = makeConv({ id: 'b', issue_id: '43', messages: [{ at: '', role: 'user', text: '会话B' }] })
    const itemB = makeItem({ issue: { id: '43', title: '工单B', body: '' } })
    const fetchMock = vi.fn(async (path: string) => {
      if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv, convB] })
      if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [item, itemB] })
      if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
      if (path.includes('/api/conversations/b')) return jsonResponse(convB)
      if (path.startsWith('/api/issues/discussion?project=demo&issue=42')) return await slow
      if (path.startsWith('/api/issues/discussion?project=demo&issue=43')) return jsonResponse([])
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click(await openFixtureButton(/#42 登录页记住我/))
    await user.click(await screen.findByRole('button', { name: /#43 工单B/ }))
    // Release the discussion of the abandoned conversation #42 after the
    // switch: it must not overwrite the current timeline.
    release(jsonResponse(discussion))
    expect(await screen.findByText('会话B')).toBeInTheDocument()
    expect(screen.queryByText(/Lead 提问/)).not.toBeInTheDocument()
  })
})
