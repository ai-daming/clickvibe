// Validation and local degradation for GET /api/logs/collaboration's
// shared runtime skeleton (#832). The Go projection is optional on older
// servers; a malformed optional piece is withheld with a bounded note while
// every verified sibling fact stays usable. Absence is never turned into a
// zero, a fabricated start or a current model.
import type {
  FirstStart,
  LatestModel,
  LogGapView,
  MemberFacts,
  RunFacts,
  RuntimeReport,
  RuntimeUsageReport,
  StartMissingReason,
} from '../../api/types'
import { isCount, isRFC3339, isRecord } from '../ops/runtimeModel'
import {
  normalizeUsageDetail,
  normalizeUsageRow,
  type UsageDetailView,
  type UsageRowView,
} from '../ops/usageContract'
import {
  MODEL_SOURCE_REPORTED,
  MODEL_SOURCE_SNAPSHOT,
  START_MISSING_ARCHIVE,
  START_MISSING_UNPROVEN,
  START_MISSING_UNSTARTED,
  START_QUEUE,
  START_TEAM,
} from '../team/contracts'
import { parseUsageGaps, parseUsageSummary } from '../team/usageFacts'
import { str } from './parseReview'

const START_MISSING = new Set<string>([
  START_MISSING_UNSTARTED,
  START_MISSING_UNPROVEN,
  START_MISSING_ARCHIVE,
])

function parseStartMissing(v: unknown): StartMissingReason | null {
  return typeof v === 'string' && START_MISSING.has(v) ? (v as StartMissingReason) : null
}

function parseFirstStart(v: unknown): FirstStart | null {
  if (!isRecord(v)) return null
  if (!isRFC3339(v.started_at)) return null
  if (v.kind !== START_TEAM && v.kind !== START_QUEUE) return null
  if (v.session !== undefined && v.session !== null && typeof v.session !== 'string') return null
  const session = typeof v.session === 'string' ? str(v.session) : undefined
  return {
    started_at: v.started_at,
    kind: v.kind,
    ...(session ? { session } : {}),
  }
}

function parseLatestModel(v: unknown): LatestModel | null {
  if (!isRecord(v)) return null
  const model = str(v.model)
  if (!model) return null
  if (v.source !== MODEL_SOURCE_SNAPSHOT && v.source !== MODEL_SOURCE_REPORTED) return null
  if (v.provider !== undefined && v.provider !== null && typeof v.provider !== 'string') return null
  if (v.occurred_at !== undefined && v.occurred_at !== null) {
    if (typeof v.occurred_at !== 'string') return null
    if (v.occurred_at !== '' && !isRFC3339(v.occurred_at)) return null
  }
  if (v.session !== undefined && v.session !== null && typeof v.session !== 'string') return null
  if (v.instance !== undefined && v.instance !== null && typeof v.instance !== 'string') return null
  const provider = typeof v.provider === 'string' ? str(v.provider) : undefined
  const occurredAt = typeof v.occurred_at === 'string' ? str(v.occurred_at) : undefined
  const session = typeof v.session === 'string' ? str(v.session) : undefined
  const instance = typeof v.instance === 'string' ? str(v.instance) : undefined
  return {
    model,
    source: v.source,
    ...(provider ? { provider } : {}),
    ...(occurredAt ? { occurred_at: occurredAt } : {}),
    ...(session ? { session } : {}),
    ...(instance ? { instance } : {}),
  }
}

function parseRunFacts(v: unknown, notes: string[]): RunFacts | null {
  if (!isRecord(v)) return null
  const out: RunFacts = {}
  let badField = false
  const readText = (key: 'session' | 'instance') => {
    const raw = v[key]
    if (raw === undefined || raw === null) return
    if (typeof raw !== 'string') {
      badField = true
      return
    }
    const value = str(raw)
    if (value) out[key] = value
  }
  readText('session')
  readText('instance')
  if (v.start !== undefined && v.start !== null) {
    const start = parseFirstStart(v.start)
    if (start) out.start = start
    else badField = true
  }
  if (v.start_missing !== undefined && v.start_missing !== null) {
    const reason = parseStartMissing(v.start_missing)
    if (reason) {
      if (!out.start) out.start_missing = reason
    } else {
      badField = true
    }
  }
  if (v.seconds !== undefined && v.seconds !== null) {
    if (isCount(v.seconds)) out.seconds = v.seconds
    else badField = true
  }
  if (badField) notes.push('部分运行轮次字段异常，已按未记录处理')
  return Object.keys(out).length ? out : null
}

function parseMemberFacts(v: unknown, notes: string[]): MemberFacts | null {
  if (!isRecord(v)) return null
  const id = str(v.id)
  if (!id) return null
  const out: MemberFacts = { id }
  let badField = false
  if (v.session !== undefined && v.session !== null) {
    if (typeof v.session !== 'string') return null
    const session = str(v.session)
    if (session) out.session = session
  }
  if (v.role !== undefined && v.role !== null) {
    if (typeof v.role !== 'string') badField = true
    else {
      const role = str(v.role)
      if (role) out.role = role
    }
  }
  if (v.seconds !== undefined && v.seconds !== null) {
    if (isCount(v.seconds)) out.seconds = v.seconds
    else badField = true
  }
  if (v.usage !== undefined && v.usage !== null) {
    const parsed = parseUsageSummary(v.usage)
    if (parsed.summary) out.usage = parsed.summary
    else notes.push(`成员 ${id} 的用量摘要字段异常，已跳过`)
    if (parsed.gapsDropped) notes.push(`成员 ${id} 的部分用量缺口字段异常，已跳过`)
  }
  if (v.latest_model !== undefined && v.latest_model !== null) {
    const model = parseLatestModel(v.latest_model)
    if (model) out.latest_model = model
    else notes.push(`成员 ${id} 的最近模型字段异常，已跳过`)
  }
  if (badField) notes.push(`成员 ${id} 的部分运行事实字段异常，已按未记录处理`)
  return out
}

function parseRuntimeUsage(v: unknown, notes: string[]): RuntimeUsageReport | null {
  if (!isRecord(v) || !Array.isArray(v.rows)) return null
  const rows: UsageRowView[] = []
  let droppedRows = 0
  for (const item of v.rows) {
    const row = normalizeUsageRow(item)
    if (row) rows.push(row)
    else droppedRows++
  }
  if (droppedRows > 0) notes.push('部分运行用量汇总行字段异常，已跳过')
  if (droppedRows > 0 && rows.length === 0) return null
  if (v.generated !== undefined && v.generated !== null && typeof v.generated !== 'string') {
    notes.push('运行用量生成时间字段异常，已忽略')
  }
  if (v.time_zone !== undefined && v.time_zone !== null && typeof v.time_zone !== 'string') {
    notes.push('运行用量时区字段异常，已忽略')
  }
  const details: UsageDetailView[] = []
  if (v.details !== undefined && v.details !== null) {
    if (!Array.isArray(v.details)) {
      notes.push('运行用量明细字段异常，已跳过')
    } else {
      let dropped = false
      for (const item of v.details) {
        const detail = normalizeUsageDetail(item)
        if (detail) details.push(detail)
        else dropped = true
      }
      if (dropped) notes.push('部分运行用量明细字段异常，已跳过')
    }
  }
  const gaps = parseUsageGaps(v.gaps)
  if (gaps.dropped) notes.push('部分运行用量缺口字段异常，已跳过')
  return {
    generated: typeof v.generated === 'string' ? v.generated : '',
    time_zone: typeof v.time_zone === 'string' ? v.time_zone : '',
    rows,
    ...(details.length ? { details } : {}),
    ...(gaps.gaps ? { gaps: gaps.gaps } : {}),
  }
}

/** Parse and locally degrade one optional RuntimeReport payload. */
export function parseRuntimeReport(v: unknown, notes: string[]): RuntimeReport | undefined {
  if (v === undefined || v === null) return undefined
  if (!isRecord(v)) {
    notes.push('运行数据字段异常，已跳过')
    return undefined
  }
  const startNotes = notes.length
  const out: RuntimeReport = {}
  if (v.first_start !== undefined && v.first_start !== null) {
    const first = parseFirstStart(v.first_start)
    if (first) out.first_start = first
    else notes.push('首次开始字段异常，已跳过')
  }
  if (v.start_missing !== undefined && v.start_missing !== null) {
    const reason = parseStartMissing(v.start_missing)
    if (reason) {
      if (!out.first_start) out.start_missing = reason
    } else {
      notes.push('开始缺失原因字段异常，已跳过')
    }
  }
  if (v.run_history_incomplete === true) out.run_history_incomplete = true
  if (v.runs !== undefined && v.runs !== null) {
    if (!Array.isArray(v.runs)) {
      notes.push('运行轮次字段异常，已跳过')
    } else {
      const runs: RunFacts[] = []
      let dropped = false
      for (const item of v.runs) {
        const run = parseRunFacts(item, notes)
        if (run) runs.push(run)
        else dropped = true
      }
      if (dropped) notes.push('部分运行轮次记录异常，已跳过')
      if (runs.length) out.runs = runs
    }
  }
  if (v.members !== undefined && v.members !== null) {
    if (!Array.isArray(v.members)) {
      notes.push('成员运行事实字段异常，已跳过')
    } else {
      const members: MemberFacts[] = []
      let dropped = false
      for (const item of v.members) {
        const member = parseMemberFacts(item, notes)
        if (member) members.push(member)
        else dropped = true
      }
      if (dropped) notes.push('部分成员运行事实记录异常，已跳过')
      if (members.length) out.members = members
    }
  }
  if (v.usage !== undefined && v.usage !== null) {
    const usage = parseRuntimeUsage(v.usage, notes)
    if (usage) out.usage = usage
    else notes.push('运行用量数据异常，已跳过')
  }
  if (v.gaps !== undefined && v.gaps !== null) {
    const gaps = parseUsageGaps(v.gaps)
    if (gaps.dropped) notes.push('部分运行记录缺口字段异常，已跳过')
    if (gaps.gaps) out.gaps = gaps.gaps as LogGapView[]
  }
  if (Object.keys(out).length === 0) {
    if (notes.length === startNotes) notes.push('运行数据字段为空或异常，已跳过')
    return undefined
  }
  return out
}
