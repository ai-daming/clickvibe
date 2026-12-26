import type { ReplayMember, ReplayReport } from './contracts'
import { eventTimeMs, type ReplayLogEvent } from './logEvents'
import { describeTimelineEvent } from './timelineDescribe'

export interface CollaborationRecord {
  key: string
  event: ReplayLogEvent
  label: string
  parties: { id: string; session?: string }[]
  summary?: string
  missing?: boolean
}

const keyFor = (...parts: (string | undefined)[]) => JSON.stringify(parts)
export const participantKey = (id: string, session?: string) => keyFor(session, id)

function isMember(event: ReplayLogEvent) {
  return event.agent && event.agent !== 'team' && event.agent !== 'system' &&
    (event.role === 'lead' || event.role === 'worker' || event.role === 'reviewer' ||
      (!event.role && event.agent !== 'user' && event.agent !== 'operator'))
}

function describeRecord(event: ReplayLogEvent): CollaborationRecord | undefined {
  const { kind, agent, to, session } = event
  const parties = agent ? [{ id: agent, session }] : []
  let label: string
  switch (kind) {
    case 'message':
      if (!isMember(event) || to === 'team' || to === 'system') return undefined
      if (to === 'all') {
        // A broadcast names every member, not a private counterpart. Keep
        // the speaker so filtering by sender still finds it.
        label = '群发消息'
        break
      }
      label = '成员消息'
      if (to) parties.push({ id: to, session })
      break
    case 'assign':
    case 'stop':
      label = kind === 'stop' ? '结束派工' : event.delegation && event.delegation > 1 ? '返工派工' : '任务派工'
      if (to) parties.push({ id: to, session })
      break
    case 'comment':
      if (!isMember(event)) return undefined
      label = '成员反馈'
      break
    case 'done':
      label = '成果提交'
      break
    case 'artifact':
      label = '共享成果'
      break
    case 'adopt':
      label = '成果采纳'
      // A direct adoption of recovered work names the original member
      // instance. Continuations with a round belong to the current run.
      if (!event.delegation && event.worker_source) {
        parties.push({ id: event.worker_source.member, session: event.worker_source.session })
      } else if (to) {
        parties.push({ id: to, session })
      }
      break
    case 'review_invite':
      label = '发起独立审查'
      break
    case 'decision':
      if (event.role !== 'reviewer') return undefined
      label = '独立审查结论'
      break
    case 'delivery': {
      const { title } = describeTimelineEvent(event)
      label = to?.endsWith('/confirmed') ? title.replace('交付链 ', '交付回执 · ') : title
      break
    }
    default:
      return undefined
  }
  return { key: keyFor(session, event.id), event, label, parties }
}

export function collaborationRecords(report: ReplayReport, events: ReplayLogEvent[]) {
  const records = new Map<string, CollaborationRecord>()
  const members = new Map(report.members.map((m) => [participantKey(m.id, m.session), m]))
  for (const member of report.members) {
    const { session, id: agent, role = '' } = member
    for (const [i, msg] of (member.conversation ?? []).entries()) {
      const sender = members.get(participantKey(msg.from, session))
      // The server projects a message into both participants' conversation.
      // With no ID, prefer the sender's copy when that conversation exists.
      if (!msg.id && msg.from !== agent && sender?.conversation?.length) continue
      const row = describeRecord({
        id: msg.id ?? '', time: msg.time ?? '', kind: 'message', agent: msg.from,
        to: msg.to, role: sender?.role ?? '', session,
      })
      if (!row) continue
      const key = msg.id ? row.key : keyFor(session, agent, 'message', String(i))
      records.set(key, { ...row, key, missing: msg.missing || !msg.id })
    }
    for (const [i, action] of (member.actions ?? []).entries()) {
      // A sent-message action is the same conversation event. The action
      // list is intentionally bounded and also has non-collaboration kinds.
      if (action.kind === 'message') continue
      const row = describeRecord({
        id: action.id ?? '', time: action.time, kind: action.kind, agent, role,
        session, to: action.to, delegation: action.round,
      })
      if (!row) continue
      const key = action.id ? row.key : keyFor(session, agent, 'action', String(i))
      records.set(key, { ...row, key, summary: action.text })
    }
  }
  for (const event of events) {
    if ((event.project && event.project !== report.project) || (event.issue && event.issue !== report.issue)) continue
    // Server-side delivery has an explicit issue scope, independent of
    // Team runs. Never attach a shared system record to this issue.
    if (event.kind === 'delivery' && (!event.project || !event.issue)) continue
    const member = members.get(participantKey(event.agent, event.session))
    const row = describeRecord({ ...event, role: event.role || member?.role || '' })
    if (!row) continue
    const reported = records.get(row.key)
    records.set(row.key, { ...row, summary: reported?.summary, missing: reported?.missing })
  }
  return [...records.values()].sort((a, b) =>
    (eventTimeMs(a.event) ?? Infinity) - (eventTimeMs(b.event) ?? Infinity),
  )
}

export interface MessageCount {
  session?: string
  from: string
  to: string
  count: number
}

export function messageCounts(members: ReplayMember[], records: CollaborationRecord[]) {
  const directions = new Set(records.filter(({ event }) => event.kind === 'message')
    .map(({ event }) => keyFor(event.session, event.agent, event.to)))
  const counts = new Map<string, MessageCount>()
  for (const { id, session, messages } of members) {
    for (const link of messages ?? []) {
      // Broadcast traffic is not a private direction between two members.
      if (link.with === 'all') continue
      const sent = keyFor(session, id, link.with)
      const received = keyFor(session, link.with, id)
      // Prefer a sender's total when both copies exist.
      if (link.sent && !directions.has(sent)) counts.set(sent, { session, from: id, to: link.with, count: link.sent })
      if (link.received && !directions.has(received) && !counts.has(received)) {
        counts.set(received, { session, from: link.with, to: id, count: link.received })
      }
    }
  }
  return [...counts.values()]
}
