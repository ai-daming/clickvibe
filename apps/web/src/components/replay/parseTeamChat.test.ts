import { describe, expect, it } from 'vitest'
import { parseReplayReport } from './parse'

// Issue #948: the optional team_chat section must parse incrementally —
// legacy payloads without it keep working, missing mentions mean no
// mentions, empty session stays empty, and malformed fields are isolated
// into bounded notes without rejecting the whole report.

function raw(partial: Record<string, unknown>): Record<string, unknown> {
  return {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    ...partial,
  }
}

describe('parseReplayReport team_chat (#948)', () => {
  it('accepts a payload without team_chat (older server)', () => {
    const rep = parseReplayReport(raw({}), 'demo', '42')
    expect(rep).not.toBeNull()
    expect(rep!.team_chat).toBeUndefined()
    expect(rep!.notes).toEqual([])
  })

  it('parses group, @-mention and private messages with metadata', () => {
    const rep = parseReplayReport(
      raw({
        team_chat: {
          total: 3,
          truncated: true,
          messages: [
            {
              id: 'm1',
              time: '2026-01-01T00:00:00Z',
              session: 'sess-a',
              from: 'lead',
              role: 'lead',
              to: 'all',
              mentions: ['web-chat'],
              text: 'hi @web-chat',
            },
            {
              id: 'm2',
              time: '2026-01-01T00:01:00Z',
              session: '',
              from: 'web-chat',
              role: 'worker',
              to: 'review',
              text: 'done',
            },
            {
              id: 'm3',
              time: '2026-01-01T00:02:00Z',
              from: 'review',
              to: 'lead',
              text: 'legacy without mentions',
            },
          ],
        },
      }),
      'demo',
      '42',
    )
    expect(rep).not.toBeNull()
    const chat = rep!.team_chat!
    expect(chat.total).toBe(3)
    expect(chat.truncated).toBe(true)
    expect(chat.messages).toHaveLength(3)
    expect(chat.messages[0]).toMatchObject({ to: 'all', mentions: ['web-chat'], session: 'sess-a' })
    // Empty session is a legitimate unknown-claim value and is preserved.
    expect(chat.messages[1]!.session).toBe('')
    // Missing mentions on legacy events parse as no mentions.
    expect(chat.messages[2]!.mentions).toBeUndefined()
    expect(rep!.notes).toEqual([])
  })

  it('returns an empty message list for an empty team_chat section', () => {
    const rep = parseReplayReport(
      raw({ team_chat: { messages: [], total: 0, truncated: false } }),
      'demo',
      '42',
    )
    expect(rep!.team_chat).toEqual({ messages: [], total: 0, truncated: false })
    expect(rep!.notes).toEqual([])
  })

  it('isolates malformed entries as a note and drops only those entries', () => {
    const rep = parseReplayReport(
      raw({
        team_chat: {
          total: 2,
          truncated: false,
          messages: [
            { from: 'lead', to: 'all', text: 'ok' },
            { id: 'bad', from: 'lead', to: 'all' }, // no text
            'not-an-object',
          ],
        },
      }),
      'demo',
      '42',
    )
    expect(rep).not.toBeNull()
    expect(rep!.team_chat!.messages).toHaveLength(1)
    expect(rep!.notes).toContain('部分队内消息字段异常，已跳过')
  })

  it('withholds the whole section with a note when team_chat is not an object', () => {
    const rep = parseReplayReport(raw({ team_chat: 7 }), 'demo', '42')
    expect(rep!.team_chat).toBeUndefined()
    expect(rep!.notes).toContain('队内消息分区字段异常，已跳过')
  })

  it('withholds the section when messages is not an array', () => {
    const rep = parseReplayReport(
      raw({ team_chat: { messages: 'nope', total: 1, truncated: false } }),
      'demo',
      '42',
    )
    expect(rep!.team_chat).toBeUndefined()
    expect(rep!.notes).toContain('队内消息分区字段异常，已跳过')
  })

  it('falls back to the message count when total is not a number', () => {
    const rep = parseReplayReport(
      raw({ team_chat: { messages: [{ from: 'a', to: 'all', text: 'x' }], truncated: false } }),
      'demo',
      '42',
    )
    expect(rep!.team_chat!.total).toBe(1)
    expect(rep!.team_chat!.truncated).toBe(false)
  })
})
