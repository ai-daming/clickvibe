import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ChatPane from './components/ChatPane'
import Workspace from './components/Workspace'
import { flushInitialLoad, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'
import { normalizeConvView } from './lib/derive'

// Regression tests pinning the production contracts flagged in
// delivery/accept-627: nullable API lists, real conversation read after
// creation, dev-talk addressing, and the real hold behind the
// waiting-for-reply decision card.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('nullable API lists', () => {
  it('normalizes null messages/drafts/confirms to plain arrays and objects', () => {
    const c = normalizeConvView(
      makeConv({ messages: null as never, drafts: null as never, confirms: null as never }),
    )
    expect(c.messages).toEqual([])
    expect(c.drafts).toEqual([])
    expect(c.confirms).toEqual({})
  })

  it('renders a conversation whose list fields arrive as JSON null', async () => {
    const conv = makeConv({ messages: null as never, drafts: null as never, confirms: null as never })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [conv] })
        if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
        if (path.includes('/api/conversations/c1')) return jsonResponse(conv)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await user.click((await flushInitialLoad(), screen.getByRole('button', { name: /（未输入内容）/ })))
    await screen.findByLabelText('需求讨论输入框')
    expect(screen.getByTestId('canvas-discussing')).toBeInTheDocument()
  })
})

describe('read the real conversation after creation', () => {
  it('fetches the created conversation snapshot and renders its real messages', async () => {
    const realConv = makeConv({
      id: 'new-1',
      messages: [{ at: '2025-01-01T01:00:00Z', role: 'assistant', text: '我理解你的需求是…' }],
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        if (path.endsWith('/api/projects')) return jsonResponse(projectsResponse())
        if (path.endsWith('/api/conversations')) return jsonResponse({ conversations: [] })
        if (path.endsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
        if (path === '/api/conversations/talk') {
          expect(init?.method).toBe('POST')
          return jsonResponse({ conversation_id: 'new-1', reply: '好的' })
        }
        if (path === '/api/conversations/new-1') return jsonResponse(realConv)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<Workspace />)
    await screen.findByLabelText('需求描述')
    await user.selectOptions(screen.getByLabelText('选择项目'), 'demo')
    await user.type(screen.getByLabelText('需求描述'), '做一个深色模式')
    await user.keyboard('{Control>}{Enter}{/Enter}')
    // The turn receipt alone is not trusted: the real snapshot is read and
    // its messages end up on screen.
    await screen.findByText('我理解你的需求是…')
  })
})

describe('waiting-for-reply uses the real hold', () => {
  it('shows the decision card for status needs_input without a question_id', () => {
    const item = makeItem({
      issue: { id: '42', title: 'x', body: '' },
      status: 'needs_input',
      result: { kind: 'needs_input', question: '请确认部署范围', wait_id: 'hold-a' },
    })
    const conv = makeConv({ issue_id: '42' })
    vi.stubGlobal('fetch', vi.fn())
    render(
      <ChatPane
        conv={conv}
        item={item}
        standalone
        modelEnabled={true}
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={vi.fn()}
        readIntakeSnapshot={vi.fn()}
      />,
    )
    const card = screen.getByTestId('decision-waiting')
    expect(card).toHaveTextContent('答复后等待领取')
    expect(card).toHaveTextContent('请确认部署范围')
  })

  it('answers a needs_input hold through the real reply action from the same composer', async () => {
    const item = makeItem({
      issue: { id: '42', title: 'x', body: '' },
      status: 'needs_input',
      result: { kind: 'needs_input', question: '请确认部署范围', wait_id: 'hold-a' },
    })
    const conv = makeConv({ issue_id: '42', messages: [] })
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      // The reply rides /api/actions (the old-console contract): it writes
      // the comment once and releases the hold — plain dev talk would
      // never clear needs_input.
      expect(path).toBe('/api/actions')
      const body = JSON.parse(String(init?.body))
      expect(body).toMatchObject({
        project: 'demo',
        issue: '42',
        action: 'reply',
        text: '部署范围仅限演示环境',
        expected_status: 'needs_input',
      })
      return jsonResponse({ ok: true })
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(
      <ChatPane
        conv={conv}
        item={item}
        standalone
        modelEnabled={true}
        actionBusy={false}
        onActionBusyChange={vi.fn()}
        approveIntent={{ current: null }}
        onConflict={vi.fn()}
        onApprovalError={vi.fn()}
        onRefresh={vi.fn()}
        readIntakeSnapshot={vi.fn()}
      />,
    )
    await user.type(screen.getByLabelText('需求讨论输入框'), '部署范围仅限演示环境')
    await user.click(screen.getByTestId('send-answer'))
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalled())
  })
})
