import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import CollabTeamChat from './CollabTeamChat'
import type { ReplayReport, ReplayTeamChat } from './contracts'

// Issue #948: the read-only team chat section must distinguish group
// messages from A → B private ones, highlight @member mentions, keep
// claim rounds visible, offer 全部/群聊/私聊 filters, and state
// truncation explicitly — all without breaking on legacy data.

function chat(partial: Partial<ReplayTeamChat>): ReplayTeamChat {
  return { messages: [], total: 0, truncated: false, ...partial }
}

function report(chatData: ReplayTeamChat | undefined): ReplayReport {
  return {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    notes: [],
    team_chat: chatData,
  }
}

const MESSAGES = [
  {
    id: 'm1',
    time: '2026-01-01T00:00:00Z',
    session: 'sess-a',
    from: 'lead',
    role: 'lead',
    to: 'all',
    mentions: ['web-chat'],
    text: '请关注 @web-chat 的进度',
  },
  {
    id: 'm2',
    time: '2026-01-01T00:01:00Z',
    session: 'sess-a',
    from: 'web-chat',
    role: 'worker',
    to: 'review',
    text: '私聊：已完成实现',
  },
  {
    id: 'm3',
    time: '2026-01-01T00:02:00Z',
    session: '',
    from: 'review',
    role: 'reviewer',
    to: 'all',
    text: '群发言：通过',
  },
]

describe('CollabTeamChat (#948)', () => {
  it('renders nothing when the section is absent (older server)', () => {
    const { container } = render(<CollabTeamChat report={report(undefined)} />)
    expect(container.querySelector('[data-testid="team-chat-section"]')).toBeNull()
  })

  it('shows group and private messages with claim rounds and mention highlight', () => {
    render(<CollabTeamChat report={report(chat({ messages: MESSAGES, total: 3 }))} />)
    const items = screen.getAllByTestId('team-chat-message')
    expect(items).toHaveLength(3)
    const groupBadges = screen.getAllByText('群发言')
    expect(groupBadges).toHaveLength(2)
    expect(screen.getByTestId('team-chat-direct')).toHaveTextContent('web-chat → review')
    expect(screen.getAllByText('认领轮次 sess-a')).toHaveLength(2)
    expect(screen.getByText('认领轮次未记录')).toBeInTheDocument()
    const mention = screen.getByTestId('team-chat-mention')
    expect(mention).toHaveTextContent('@web-chat')
    expect(screen.getByText(/共 3 条/)).toBeInTheDocument()
  })

  it('filters 群聊 and 私聊 independently of 全部', async () => {
    const user = userEvent.setup()
    render(<CollabTeamChat report={report(chat({ messages: MESSAGES, total: 3 }))} />)
    await user.click(screen.getByTestId('team-chat-filter-group'))
    let items = screen.getAllByTestId('team-chat-message')
    expect(items).toHaveLength(2)
    expect(screen.getAllByText('群发言')).toHaveLength(2)
    expect(screen.queryByTestId('team-chat-direct')).not.toBeInTheDocument()
    await user.click(screen.getByTestId('team-chat-filter-direct'))
    items = screen.getAllByTestId('team-chat-message')
    expect(items).toHaveLength(1)
    expect(screen.getByTestId('team-chat-direct')).toHaveTextContent('web-chat → review')
    await user.click(screen.getByTestId('team-chat-filter-all'))
    expect(screen.getAllByTestId('team-chat-message')).toHaveLength(3)
  })

  it('states truncation with the retained window and the full total', () => {
    render(
      <CollabTeamChat
        report={report(chat({ messages: [MESSAGES[0]!], total: 250, truncated: true }))}
      />,
    )
    const note = screen.getByTestId('team-chat-truncated')
    expect(note).toHaveTextContent('已截断')
    expect(note).toHaveTextContent('最近 1 条')
    expect(note).toHaveTextContent('共 250 条')
  })

  it('renders legacy messages without mentions and an empty chat list gracefully', () => {
    const { rerender } = render(
      <CollabTeamChat
        report={report(
          chat({ messages: [{ from: 'lead', to: 'all', text: '旧事件无 mentions' }], total: 1 }),
        )}
      />
    )
    expect(screen.getByText('旧事件无 mentions')).toBeInTheDocument()
    expect(screen.queryByTestId('team-chat-mention')).not.toBeInTheDocument()
    rerender(<CollabTeamChat report={report(chat({}))} />)
    expect(screen.getByText('暂无对应类型的队内消息')).toBeInTheDocument()
    expect(screen.queryByTestId('team-chat-truncated')).not.toBeInTheDocument()
  })

  it('renders a @member marker from structured mentions even when the text has no inline @', () => {
    render(
      <CollabTeamChat
        report={report(
          chat({
            messages: [
              {
                id: 'm9',
                from: 'lead',
                role: 'lead',
                to: 'all',
                mentions: ['web-chat', 'review'],
                text: '正文完全没有 @ 字样，仅结构化提及',
              },
            ],
            total: 1,
          }),
        )}
      />,
    )
    const mentions = screen.getAllByTestId('team-chat-mention')
    expect(mentions).toHaveLength(2)
    expect(mentions[0]).toHaveTextContent('@web-chat')
    expect(mentions[1]).toHaveTextContent('@review')
    // Unlisted @tokens stay plain text.
    expect(screen.getByText(/完全没有/)).toBeInTheDocument()
  })
})
