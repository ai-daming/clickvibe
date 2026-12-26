// Validation and normalisation of one GET /api/logs/collaboration payload.
// A malformed top-level report is rejected whole; a malformed optional
// section is withheld locally with a bounded note so the rest of the replay
// stays readable.
import { isCount, isRecord, isValidTeamSnapshot } from '../ops/runtimeModel'
import type {
  ReplayAdoption,
  ReplayArtifact,
  ReplayDelegation,
  ReplayMember,
  ReplayMilestone,
  ReplayMessageLink,
  ReplayProgress,
  ReplayProgressMember,
  ReplayRecap,
  ReplayReport,
  ReplayReview,
  ReplayReviewData,
  ReplayTeamChat,
  ReplayTeamChatMessage,
  ReplayWait,
} from './contracts'
import { parseRuntimeReport } from './parseRuntime'
import {
  bool,
  parseDelivery,
  parseFindings,
  parseLane,
  parseReview,
  str,
  strList,
} from './parseReview'

function parseWait(v: unknown, notes: string[]): ReplayWait | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('自动等待字段异常，已跳过')
    return undefined
  }
  const w: ReplayWait = {
    kind: str(v.kind),
    reason: str(v.reason),
    count: isCount(v.count) ? v.count : undefined,
    first: str(v.first),
    next: str(v.next),
    explicit_until: str(v.explicit_until),
    fault: bool(v.fault),
    approval: bool(v.approval),
    progress: str(v.progress),
    rewrite: bool(v.rewrite),
  }
  if (!Object.values(w).some((x) => x !== undefined)) {
    notes.push('自动等待字段为空或异常，已跳过')
    return undefined
  }
  return w
}

function parseTeamChat(v: unknown, notes: string[]): ReplayTeamChat | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v) || !Array.isArray(v.messages)) {
    notes.push('队内消息分区字段异常，已跳过')
    return undefined
  }
  const messages: ReplayTeamChatMessage[] = []
  let dropped = false
  let badMentions = false
  let badMeta = false
  for (const item of v.messages) {
    if (!isRecord(item)) {
      dropped = true
      continue
    }
    const from = str(item.from)
    const to = str(item.to)
    const text = str(item.text)
    if (!from || !to || !text) {
      dropped = true
      continue
    }
    // A mentions field that is present must be a string array without bad
    // elements; legacy events simply omit it (no note, no mentions).
    let mentions: string[] | undefined
    if (item.mentions !== undefined && item.mentions !== null) {
      if (Array.isArray(item.mentions)) {
        mentions = strList(item.mentions)
        if (item.mentions.some((x) => typeof x !== 'string' || (x as string).trim() === '')) {
          badMentions = true
        }
      } else {
        badMentions = true
      }
    }
    // Metadata beyond from/to/text is display-only: a present-but-typed-wrong
    // id/time/role/session falls back to missing with one bounded note.
    for (const key of ['id', 'time', 'role'] as const) {
      if (item[key] !== undefined && item[key] !== null && typeof item[key] !== 'string') badMeta = true
    }
    if (item.session !== undefined && item.session !== null && typeof item.session !== 'string') badMeta = true
    const msg: ReplayTeamChatMessage = {
      id: str(item.id),
      time: str(item.time),
      // Spec: session may legitimately be the empty string (unknown claim).
      session: typeof item.session === 'string' ? item.session : undefined,
      from,
      role: str(item.role),
      to,
      mentions,
      text,
    }
    messages.push(msg)
  }
  if (dropped) notes.push('部分队内消息字段异常，已跳过')
  if (badMentions) notes.push('部分队内消息提及信息异常，已按无提及处理')
  if (badMeta) notes.push('部分队内消息元信息异常，已按缺失处理')
  const total = isCount(v.total) ? v.total : messages.length
  if (v.total !== undefined && v.total !== null && !isCount(v.total)) {
    notes.push('队内消息总数字段异常，已按消息数处理')
  }
  const truncated = v.truncated === true
  if (v.truncated !== undefined && v.truncated !== null && typeof v.truncated !== 'boolean') {
    notes.push('队内消息截断标记异常，已按未截断处理')
  }
  return { messages, total, truncated }
}

function parseRecap(v: unknown, notes: string[]): ReplayRecap | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('耗时汇总字段异常，已跳过')
    return undefined
  }
  const recap: ReplayRecap = {}
  let bad = false
  if (isRecord(v.phase_ms)) {
    const src = v.phase_ms
    const phase: { lead?: number; worker?: number; reviewer?: number } = {}
    for (const role of ['lead', 'worker', 'reviewer'] as const) {
      const raw = src[role]
      if (raw === undefined || raw === null) continue
      if (isCount(raw)) phase[role] = raw
      else bad = true
    }
    if (Object.keys(phase).length) recap.phase_ms = phase
  } else if (v.phase_ms !== undefined && v.phase_ms !== null) {
    bad = true
  }
  for (const key of [
    'model_rounds',
    'watchdog_terminations',
    'context_rotations',
    'circuit_breaks',
    'queue_drifts',
  ] as const) {
    const raw = v[key]
    if (raw === undefined || raw === null) continue
    if (isCount(raw)) recap[key] = raw
    else bad = true
  }
  if (bad) notes.push('部分耗时/计数汇总字段异常，已按未记录处理')
  return Object.keys(recap).length ? recap : undefined
}

function parseProgress(v: unknown, notes: string[]): ReplayProgress | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('进展摘要字段异常，已跳过')
    return undefined
  }
  const stage = str(v.stage)
  const pulse = str(v.pulse)
  if (!stage || !pulse || typeof v.needs_action !== 'boolean') {
    notes.push('进展摘要缺少必需字段，已跳过')
    return undefined
  }
  const p: ReplayProgress = {
    stage,
    pulse,
    needs_action: v.needs_action,
    terminal: bool(v.terminal),
    active_at: str(v.active_at),
    issue_url: str(v.issue_url),
    pr_url: str(v.pr_url),
  }
  if (Array.isArray(v.members)) {
    const list: ReplayProgressMember[] = []
    let dropped = false
    for (const item of v.members) {
      if (!isRecord(item)) {
        dropped = true
        continue
      }
      const role = str(item.role)
      const id = str(item.id)
      const state = str(item.state)
      if (!role || !id || !state) {
        dropped = true
        continue
      }
      const m: ReplayProgressMember = {
        role,
        id,
        state,
        activity: str(item.activity),
        elapsed_seconds: isCount(item.elapsed_seconds) ? item.elapsed_seconds : undefined,
      }
      list.push(m)
    }
    if (dropped) notes.push('部分进展成员字段异常，已跳过')
    if (list.length) p.members = list
  }
  if (Array.isArray(v.milestones)) {
    const list: ReplayMilestone[] = []
    let dropped = false
    for (const item of v.milestones) {
      if (!isRecord(item)) {
        dropped = true
        continue
      }
      const at = str(item.at)
      const actor = str(item.actor)
      const summary = str(item.summary)
      if (!at || !actor || !summary) {
        dropped = true
        continue
      }
      list.push({ at, actor, summary })
    }
    if (dropped) notes.push('部分里程碑字段异常，已跳过')
    if (list.length) p.milestones = list
  }
  return p
}

function parseLatest(v: unknown): ReplayReport['latest_event'] | undefined {
  if (!isRecord(v)) return undefined
  const out = { time: str(v.time), agent: str(v.agent), kind: str(v.kind) }
  return Object.values(out).some((x) => x !== undefined) ? out : undefined
}

function parseDelegation(v: unknown): ReplayDelegation | null {
  if (!isRecord(v)) return null
  if (!isCount(v.round)) return null
  const out: ReplayDelegation = {
    round: v.round,
    assigned: bool(v.assigned),
    done: bool(v.done),
    task: str(v.task),
    summary: str(v.summary) ?? str(v.result),
    failures: isCount(v.failures) ? v.failures : undefined,
    stopped: bool(v.stopped),
    commands: isCount(v.commands) ? v.commands : undefined,
  }
  const commits = strList(v.commits)
  if (commits) out.commits = commits
  return out
}

function parseMember(v: unknown, notes: string[]): ReplayMember | null {
  if (!isRecord(v)) {
    notes.push('部分成员记录字段异常，已跳过')
    return null
  }
  const id = str(v.id)
  if (!id) {
    notes.push('部分成员记录缺少 ID，已跳过')
    return null
  }
  const m: ReplayMember = {
    id,
    session: str(v.session),
    role: str(v.role),
    specialist: str(v.specialist),
    name: str(v.name),
    version: str(v.version),
    active: bool(v.active),
  }
  if (v.rounds !== undefined && v.rounds !== null) {
    if (Array.isArray(v.rounds)) {
      const rounds: ReplayDelegation[] = []
      let dropped = false
      for (const item of v.rounds) {
        const r = parseDelegation(item)
        if (r) rounds.push(r)
        else dropped = true
      }
      if (dropped) notes.push(`成员 ${id} 的部分派工轮次记录异常，已跳过`)
      rounds.sort((a, b) => a.round - b.round)
      if (rounds.length) m.rounds = rounds
    } else {
      notes.push(`成员 ${id} 的派工轮次字段异常，已跳过`)
    }
  }
  if (Array.isArray(v.adoptions)) {
    const list: ReplayAdoption[] = []
    let dropped = false
    for (const item of v.adoptions) {
      if (!isRecord(item) || (!str(item.candidate) && !strList(item.commits))) {
        dropped = true
        continue
      }
      const a: ReplayAdoption = {
        round: isCount(item.round) ? item.round : undefined,
        candidate: str(item.candidate),
      }
      const commits = strList(item.commits)
      if (commits) a.commits = commits
      list.push(a)
    }
    if (dropped) notes.push(`成员 ${id} 的部分采纳记录异常，已跳过`)
    if (list.length) m.adoptions = list
  }
  if (Array.isArray(v.artifacts)) {
    const list: ReplayArtifact[] = []
    let dropped = false
    for (const item of v.artifacts) {
      if (!isRecord(item) || (!str(item.digest) && !str(item.file))) {
        dropped = true
        continue
      }
      list.push({
        file: str(item.file),
        digest: str(item.digest),
        round: isCount(item.round) ? item.round : undefined,
        status: str(item.status),
        artifact_status: str(item.artifact_status),
        artifact_pinned: bool(item.artifact_pinned),
      })
    }
    if (dropped) notes.push(`成员 ${id} 的部分共享原件记录异常，已跳过`)
    if (list.length) m.artifacts = list
  }
  if (Array.isArray(v.messages)) {
    const list: ReplayMessageLink[] = []
    let dropped = false
    for (const item of v.messages) {
      if (!isRecord(item) || !str(item.with)) {
        dropped = true
        continue
      }
      list.push({
        with: str(item.with) as string,
        sent: isCount(item.sent) ? item.sent : undefined,
        received: isCount(item.received) ? item.received : undefined,
      })
    }
    if (dropped) notes.push(`成员 ${id} 的部分消息往来记录异常，已跳过`)
    if (list.length) m.messages = list
  }
  if (Array.isArray(v.reviews)) {
    const reviews = v.reviews.filter((x): x is number => isCount(x))
    if (reviews.length !== v.reviews.length || reviews.some((n) => n < 1)) {
      notes.push(`成员 ${id} 的部分审查轮次关联异常，已跳过`)
    }
    const clean = reviews.filter((n) => n >= 1)
    if (clean.length) m.reviews = Array.from(new Set(clean)).sort((a, b) => a - b)
  }
  if (Array.isArray(v.conversation)) {
    m.conversation = v.conversation.flatMap((item) => {
      if (!isRecord(item)) return []
      const from = str(item.from)
      const to = str(item.to)
      if (!from || (id !== from && id !== to)) return []
      return [{ id: str(item.id), from, to, time: str(item.time), missing: bool(item.missing) }]
    })
  }
  if (Array.isArray(v.actions)) {
    m.actions = v.actions.flatMap((item) => {
      if (!isRecord(item)) return []
      const kind = str(item.kind)
      const time = str(item.time)
      if (!kind || !time) return []
      return [{
        id: str(item.id), kind, time, text: str(item.text), to: str(item.to),
        round: isCount(item.round) && item.round > 0 ? item.round : undefined,
      }]
    })
  }
  return m
}

/** Parse and normalise one GET /api/logs/collaboration payload for the exact scope. */
export function parseReplayReport(raw: unknown, project: string, issue: string): ReplayReport | null {
  if (!isRecord(raw)) return null
  if (raw.project !== project || raw.issue !== issue) return null
  if (!Array.isArray(raw.members)) return null
  const rv = raw.review
  if (!isRecord(rv) || !Array.isArray(rv.rounds) || typeof rv.ready !== 'boolean') return null
  const notes: string[] = []

  const rounds: ReplayReview[] = []
  let droppedRounds = false
  for (const item of rv.rounds) {
    const r = parseReview(item)
    if (r) rounds.push(r)
    else droppedRounds = true
  }
  if (droppedRounds) notes.push('部分正式审查轮次记录异常，已跳过')

  const review: ReplayReviewData = { rounds, ready: rv.ready }
  const reasons = strList(rv.reasons)
  if (reasons) review.reasons = reasons
  if (isCount(rv.approval) && rv.approval > 0) review.approval = rv.approval
  const findings = parseFindings(rv.findings, () => notes.push('部分受管发现记录异常，已跳过'))
  if (findings) review.findings = findings
  const stale = parseFindings(rv.stale_resets, () => notes.push('部分过期重置记录异常，已跳过'))
  if (stale) review.stale_resets = stale
  const legacy = bool(rv.legacy_delivery)
  if (legacy !== undefined) review.legacy_delivery = legacy

  const members: ReplayMember[] = []
  for (const item of raw.members) {
    const m = parseMember(item, notes)
    if (m) members.push(m)
  }

  const report: ReplayReport = { project, issue, members, review, notes }
  if (isCount(raw.unattributed) && raw.unattributed > 0) report.unattributed = raw.unattributed
  if (raw.archive_incomplete === true) report.archive_incomplete = true
  const active = str(raw.active_session)
  if (active) report.active_session = active
  const delivery = parseDelivery(raw.delivery, notes)
  if (delivery) report.delivery = delivery
  const progress = parseProgress(raw.progress, notes)
  if (progress) report.progress = progress
  const latest = parseLatest(raw.latest_event)
  if (latest) report.latest_event = latest
  if (raw.snapshot !== undefined && raw.snapshot !== null) {
    if (isValidTeamSnapshot(raw.snapshot)) report.snapshot = raw.snapshot
    else notes.push('运行状态快照字段异常，已跳过')
  }
  const recap = parseRecap(raw.recap, notes)
  if (recap) report.recap = recap
  const wait = parseWait(raw.wait, notes)
  if (wait) report.wait = wait
  const lane = parseLane(raw.lane, notes)
  if (lane) report.lane = lane
  const runtime = parseRuntimeReport(raw.runtime, notes)
  if (runtime) report.runtime = runtime
  const teamChat = parseTeamChat(raw.team_chat, notes)
  if (teamChat) report.team_chat = teamChat
  return report
}

// ---- display formatting -------------------------------------------------
