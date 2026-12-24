// Field parsers shared by the collaboration replay's optional sections:
// findings, review records, approval credentials, PR facts, delivery and
// queue lane facts. Every parser omits what is missing and withholds only
// the malformed piece it sees.
import type { PR } from '../../api/types'
import { isCount, isRecord } from '../ops/runtimeModel'
import type {
  ReplayApproval,
  ReplayAssignment,
  ReplayDelivery,
  ReplayFinding,
  ReplayLane,
  ReplayReview,
} from './contracts'

export const str = (v: unknown): string | undefined => {
  if (typeof v !== 'string') return undefined
  const t = v.trim()
  return t ? t : undefined
}

export const bool = (v: unknown): boolean | undefined => (typeof v === 'boolean' ? v : undefined)

export const strList = (v: unknown): string[] | undefined => {
  if (!Array.isArray(v)) return undefined
  const out = v.filter((x): x is string => typeof x === 'string' && x.trim() !== '')
  return out.length ? out : undefined
}

function parseFinding(v: unknown): ReplayFinding | null {
  if (!isRecord(v)) return null
  const f: ReplayFinding = {
    id: str(v.id),
    severity: str(v.severity),
    title: str(v.title),
    detail: str(v.detail),
    status: str(v.status),
    basis: str(v.basis),
  }
  const has = Object.values(f).some((x) => x !== undefined)
  return has ? f : null
}

export function parseFindings(v: unknown, note: () => void): ReplayFinding[] | undefined {
  if (v === undefined || v === null) return undefined
  if (!Array.isArray(v)) {
    note()
    return undefined
  }
  const out: ReplayFinding[] = []
  let dropped = false
  for (const item of v) {
    const f = parseFinding(item)
    if (f) out.push(f)
    else dropped = true
  }
  if (dropped) note()
  return out
}

function parseAssignment(v: unknown): ReplayAssignment | null {
  if (!isRecord(v)) return null
  const a: ReplayAssignment = {
    member: str(v.member),
    reviewer: str(v.reviewer),
    guidance: str(v.guidance),
    kind: str(v.kind),
    scope: str(v.scope),
  }
  return Object.values(a).some((x) => x !== undefined) ? a : null
}

export function parseReview(v: unknown): ReplayReview | null {
  if (!isRecord(v)) return null
  const decision = str(v.decision)
  if (!decision) return null
  const review: ReplayReview = {
    decision,
    message: str(v.message) ?? str(v.summary),
    summary: str(v.summary),
    head: str(v.head),
    base: str(v.base),
    digest: str(v.digest),
    round: isCount(v.round) ? v.round : undefined,
    reviewer: str(v.reviewer),
    member: str(v.member),
    guidance: str(v.guidance),
    kind: str(v.kind),
    scope: str(v.scope),
    assigned: str(v.assigned),
    invite: isCount(v.invite) && v.invite > 0 ? v.invite : undefined,
    acceptance: str(v.acceptance),
    object: str(v.object),
    object_digest: str(v.object_digest),
    evidence: str(v.evidence),
    architecture: str(v.architecture),
  }
  if (Array.isArray(v.findings)) {
    const fs: ReplayFinding[] = []
    for (const f of v.findings) {
      const p = parseFinding(f)
      if (p) fs.push(p)
    }
    if (fs.length) review.findings = fs
  }
  if (Array.isArray(v.assignments)) {
    const as: ReplayAssignment[] = []
    for (const a of v.assignments) {
      const p = parseAssignment(a)
      if (p) as.push(p)
    }
    if (as.length) review.assignments = as
  }
  return review
}

function parseApproval(v: unknown): ReplayApproval | null {
  if (!isRecord(v)) return null
  const a: ReplayApproval = {
    head: str(v.head),
    base: str(v.base),
    source: str(v.source),
    actor: str(v.actor),
    request_id: str(v.request_id),
    message_id: str(v.message_id),
  }
  return Object.values(a).some((x) => x !== undefined) ? a : null
}

function parsePR(v: unknown): PR | null {
  if (!isRecord(v)) return null
  const id = str(v.id)
  const branch = str(v.branch)
  const head = str(v.head)
  const base = str(v.base)
  if (!id && !branch && !head && !base) return null
  return {
    id: id ?? '',
    url: str(v.url),
    branch: branch ?? '',
    head: head ?? '',
    base: base ?? '',
    merged: bool(v.merged),
    closed: bool(v.closed),
  }
}

export function parseDelivery(v: unknown, notes: string[]): ReplayDelivery | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('交付记录字段异常，已跳过交付明细')
    return undefined
  }
  const d: ReplayDelivery = {
    hold: str(v.hold),
    partial: str(v.partial),
    pending: str(v.pending),
  }
  if (v.pr !== undefined && v.pr !== null) {
    const pr = parsePR(v.pr)
    if (pr) d.pr = pr
    else notes.push('PR 记录字段异常，已跳过 PR 明细')
  }
  if (v.review !== undefined && v.review !== null) {
    const r = parseReview(v.review)
    if (r) d.review = r
    else notes.push('交付所依据的审查记录字段异常，已跳过')
  }
  if (v.approval !== undefined && v.approval !== null) {
    const a = parseApproval(v.approval)
    if (a) d.approval = a
    else notes.push('当前审批凭据字段异常，已跳过')
  }
  if (v.approvals !== undefined && v.approvals !== null) {
    if (Array.isArray(v.approvals)) {
      const list: ReplayApproval[] = []
      let dropped = false
      for (const item of v.approvals) {
        const a = parseApproval(item)
        if (a) list.push(a)
        else dropped = true
      }
      if (dropped) notes.push('部分历史批准凭据字段异常，已跳过')
      if (list.length) d.approvals = list
    } else {
      notes.push('历史批准凭据字段异常，已跳过')
    }
  }
  return Object.values(d).some((x) => x !== undefined) ? d : undefined
}

export function parseLane(v: unknown, notes: string[]): ReplayLane | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('排队候选中继记录字段异常，已跳过')
    return undefined
  }
  const lane: ReplayLane = {
    stage: str(v.stage),
    note: str(v.note),
    head: str(v.head),
    base: str(v.base),
    branch: str(v.branch),
  }
  if (v.review !== undefined && v.review !== null) {
    const r = parseReview(v.review)
    if (r) lane.review = r
    else notes.push('排队候选的审查记录字段异常，已跳过')
  }
  if (v.approval !== undefined && v.approval !== null) {
    const a = parseApproval(v.approval)
    if (a) lane.approval = a
    else notes.push('排队候选的审批凭据字段异常，已跳过')
  }
  return Object.values(lane).some((x) => x !== undefined) ? lane : undefined
}
