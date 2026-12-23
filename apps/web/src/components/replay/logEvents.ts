// Log page envelope and event normalisation for the replay timeline.
// Only bounded structured metadata is copied; event bodies (message,
// command/tool output, model text) are never read into the timeline model.
import type { LogCoverageView } from '../../api/types'
import { ApiError } from '../../api/client'
import { isCount, isRecord, isRFC3339 } from '../ops/runtimeModel'

export interface ReplayCIFailure {
  job?: string
  cause?: string
  url?: string
}

export interface ReplayLogAudit {
  source?: string
  entry?: string
  actor?: string
  request_id?: string
  message_id?: string
  version?: string
  outcome?: string
  reason?: string
  effect?: string
  ci?: { head?: string; note?: string; failed?: ReplayCIFailure[] }
}

export interface ReplayAttachment {
  digest: string
  kind?: string
  status?: string
  pinned?: boolean
}

export interface ReplayLogEvent {
  id: string
  time: string
  kind: string
  agent: string
  role: string
  to?: string
  project?: string
  issue?: string
  session?: string
  delegation?: number
  worker_source?: { session: string; member: string }
  commits?: string[]
  candidate?: string
  review_round?: number
  call?: string
  provider?: string
  model?: string
  result?: string
  pr?: string
  archive_phase?: string
  artifact_status?: string
  artifact_pinned?: boolean
  member?: { specialist?: string; name?: string; version?: string }
  audit?: ReplayLogAudit
  attachments?: ReplayAttachment[]
}

export interface ReplayLogGap {
  scope: string
  reason: string
  from?: string
  to?: string
}

export interface TimelinePage {
  events: ReplayLogEvent[]
  nextCursor?: string
  coverage?: LogCoverageView
  complete?: boolean
  incomplete?: ReplayLogGap[]
  dropped: number
  legacy: boolean
}

const optStr = (v: unknown): string | undefined => {
  if (typeof v !== 'string') return undefined
  const t = v.trim()
  return t ? t : undefined
}

const optStrList = (v: unknown): string[] | undefined => {
  if (!Array.isArray(v)) return undefined
  const out = v.filter((x): x is string => typeof x === 'string' && x.trim() !== '')
  return out.length ? out : undefined
}

function parseAudit(v: unknown): ReplayLogAudit | undefined {
  if (!isRecord(v)) return undefined
  const a: ReplayLogAudit = {
    source: optStr(v.source),
    entry: optStr(v.entry),
    actor: optStr(v.actor),
    request_id: optStr(v.request_id),
    message_id: optStr(v.message_id),
    version: optStr(v.version),
    outcome: optStr(v.outcome),
    reason: optStr(v.reason),
    effect: optStr(v.effect),
  }
  if (isRecord(v.ci)) {
    const ci: NonNullable<ReplayLogAudit['ci']> = { head: optStr(v.ci.head), note: optStr(v.ci.note) }
    if (Array.isArray(v.ci.failed)) {
      const failed: ReplayCIFailure[] = []
      for (const item of v.ci.failed) {
        if (!isRecord(item)) continue
        const f: ReplayCIFailure = {
          job: optStr(item.job),
          cause: optStr(item.cause),
          url: optStr(item.url),
        }
        if (f.job || f.cause || f.url) failed.push(f)
      }
      if (failed.length) ci.failed = failed
    }
    if (ci.head || ci.note || ci.failed) a.ci = ci
  }
  return Object.values(a).some((x) => x !== undefined) ? a : undefined
}

function parseAttachments(v: unknown): ReplayAttachment[] | undefined {
  if (!Array.isArray(v)) return undefined
  const out: ReplayAttachment[] = []
  for (const item of v) {
    if (!isRecord(item)) continue
    const digest = optStr(item.digest)
    if (!digest) continue
    out.push({
      digest,
      kind: optStr(item.kind),
      status: optStr(item.status),
      pinned: typeof item.pinned === 'boolean' ? item.pinned : undefined,
    })
  }
  return out.length ? out : undefined
}

function parseMember(v: unknown): ReplayLogEvent['member'] | undefined {
  if (!isRecord(v)) return undefined
  const out = { specialist: optStr(v.specialist), name: optStr(v.name), version: optStr(v.version) }
  return Object.values(out).some((x) => x !== undefined) ? out : undefined
}

function parseLogEvent(v: unknown): ReplayLogEvent | null {
  if (!isRecord(v)) return null
  const id = optStr(v.id)
  if (!id) return null
  const kind = optStr(v.kind)
  // A record without a kind cannot be classified, located or distinguished
  // from transport noise: skip it and let the caller count it as dropped
  // rather than rendering an unidentifiable row.
  if (!kind) return null
  const ev: ReplayLogEvent = {
    id,
    time: typeof v.time === 'string' ? v.time : '',
    kind,
    agent: optStr(v.agent) ?? '',
    role: optStr(v.role) ?? '',
    to: optStr(v.to),
    project: optStr(v.project),
    issue: optStr(v.issue),
    session: optStr(v.session),
    delegation: isCount(v.delegation) && v.delegation > 0 ? v.delegation : undefined,
    commits: optStrList(v.commits),
    candidate: optStr(v.candidate),
    review_round: isCount(v.review_round) && v.review_round > 0 ? v.review_round : undefined,
    call: optStr(v.call),
    provider: optStr(v.provider),
    model: optStr(v.model),
    result: optStr(v.result),
    pr: optStr(v.pr),
    archive_phase: optStr(v.archive_phase),
    artifact_status: optStr(v.artifact_status),
    artifact_pinned: typeof v.artifact_pinned === 'boolean' ? v.artifact_pinned : undefined,
    member: parseMember(v.member),
    audit: parseAudit(v.audit),
    attachments: parseAttachments(v.attachments),
  }
  if (isRecord(v.worker_source)) {
    const session = optStr(v.worker_source.session)
    const member = optStr(v.worker_source.member)
    if (session && member) ev.worker_source = { session, member }
  }
  return ev
}

/** Validate one GET /api/logs response envelope (index page or legacy full read). */
export function parseTimelinePage(raw: unknown): TimelinePage {
  if (!isRecord(raw) || !Array.isArray(raw.events)) {
    // ApiError so the timeline error path can display this local wording
    // directly (api/client.ts never puts server body content in messages).
    throw new ApiError(0, '日志时间线数据异常，未展示本次结果')
  }
  const events: ReplayLogEvent[] = []
  let dropped = 0
  for (const item of raw.events) {
    const ev = parseLogEvent(item)
    if (ev) events.push(ev)
    else dropped++
  }
  let complete: boolean | undefined
  if (typeof raw.complete === 'boolean') complete = raw.complete
  const legacy = complete === undefined
  const page: TimelinePage = { events, dropped, legacy }
  const next = optStr(raw.next_cursor)
  if (next) page.nextCursor = next
  if (complete !== undefined) page.complete = complete
  if (isRecord(raw.coverage)) {
    const snapshot = optStr(raw.coverage.snapshot)
    const through = optStr(raw.coverage.through)
    if (snapshot || through) page.coverage = { snapshot, through }
  }
  if (Array.isArray(raw.incomplete)) {
    const gaps: ReplayLogGap[] = []
    for (const item of raw.incomplete) {
      if (!isRecord(item)) continue
      const scope = optStr(item.scope)
      const reason = optStr(item.reason)
      if (!scope || !reason) continue
      gaps.push({ scope, reason, from: optStr(item.from), to: optStr(item.to) })
    }
    if (gaps.length) page.incomplete = gaps
  }
  return page
}

export function eventTimeMs(ev: ReplayLogEvent): number | null {
  if (!isRFC3339(ev.time)) return null
  const ms = Date.parse(ev.time)
  return Number.isNaN(ms) ? null : ms
}
