import { describe, expect, it } from 'vitest'
import { collaborationRecords, messageCounts, type CollaborationRecord } from './collaborationRecords'
import type { ReplayLogEvent } from './logEvents'
import { describeTimelineEvent } from './timelineDescribe'
import type { ReplayMember, ReplayReport } from './contracts'

const member = (id: string, session: string, extra: Partial<ReplayMember> = {}): ReplayMember => ({
  id, session, role: 'worker', ...extra,
})

const report = (members: ReplayMember[]): ReplayReport => ({
  project: 'ai-daming/clickvibe',
  issue: '948',
  members,
  review: { rounds: [], ready: false },
  notes: [],
})

const logEvent = (over: Partial<ReplayLogEvent>): ReplayLogEvent => ({
  id: 'e1', time: '2026-01-01T00:00:00Z', kind: 'message',
  agent: 'web-chat', role: 'worker', ...over,
})

const broadcastEvent = () => logEvent({ id: 'e-broadcast', to: 'all', session: 's1' })
const privateEvent = () => logEvent({ id: 'e-private', to: 'review', session: 's1' })

function findRecord(records: CollaborationRecord[], id: string) {
  const row = records.find((r) => r.event.id === id)
  expect(row, `record ${id} should exist`).toBeTruthy()
  return row!
}

describe('collaborationRecords broadcast handling', () => {
  it('marks a raw-log broadcast as 群发消息 without an "all" party', () => {
    const rows = collaborationRecords(report([member('web-chat', 's1'), member('review', 's1')]), [broadcastEvent()])
    const row = findRecord(rows, 'e-broadcast')
    expect(row.label).toBe('群发消息')
    expect(row.parties.map((p) => p.id)).toEqual(['web-chat'])
    expect(row.parties.some((p) => p.id === 'all')).toBe(false)
  })

  it('still finds a broadcast when filtering by the real speaker', () => {
    const rows = collaborationRecords(report([member('web-chat', 's1'), member('review', 's1')]), [broadcastEvent()])
    const filtered = rows.filter((row) =>
      row.parties.some(({ id, session }) => session === 's1' && id === 'web-chat'),
    )
    expect(filtered.map((r) => r.event.id)).toContain('e-broadcast')
  })

  it('keeps both sides for a real private message', () => {
    const rows = collaborationRecords(report([member('web-chat', 's1'), member('review', 's1')]), [privateEvent()])
    const row = findRecord(rows, 'e-private')
    expect(row.label).toBe('成员消息')
    expect(row.parties.map((p) => p.id)).toEqual(['web-chat', 'review'])
  })

  it('treats a legacy conversation copy addressed to all as a broadcast', () => {
    const rows = collaborationRecords(
      report([member('web-chat', 's1', { conversation: [{ id: 'm-all', time: '2026-01-01T00:00:00Z', from: 'web-chat', to: 'all' }] })]),
      [],
    )
    const row = findRecord(rows, 'm-all')
    expect(row.label).toBe('群发消息')
    expect(row.parties.some((p) => p.id === 'all')).toBe(false)
  })

  it('never turns a broadcast link count into a private direction', () => {
    const rows = collaborationRecords(report([
      member('web-chat', 's1'),
      member('review', 's1', { messages: [{ with: 'all', sent: 3 }, { with: 'web-chat', received: 2 }] }),
    ]), [])
    expect(messageCounts([
      member('review', 's1', { messages: [{ with: 'all', sent: 3 }, { with: 'web-chat', received: 2 }] }),
    ], rows)).toEqual([{ session: 's1', from: 'web-chat', to: 'review', count: 2 }])
  })
})

describe('timelineDescribe broadcast handling', () => {
  it('labels a broadcast timeline row without a member arrow to "all"', () => {
    const row = describeTimelineEvent(broadcastEvent())
    expect(row.group).toBe('message')
    expect(row.title).toContain('群发')
    expect(row.title).not.toContain('→ all')
    expect(row.locate.to).toBe('all')
  })

  it('keeps the original arrow for a private message', () => {
    const row = describeTimelineEvent(privateEvent())
    expect(row.title).toBe('消息：web-chat → review')
  })
})
