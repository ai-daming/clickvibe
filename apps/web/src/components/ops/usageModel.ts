// Shared model for the 模型用量 view (OpsUsage, issue #646).
//
// Mirrors the real /api/usage contract (protocol.UsageReport/UsageRow/
// UsageDetail/UsageQuery): aggregate rows compare requests, reported /
// true-zero / missing evidence, provider-semantic token sums and cost
// buckets across day, project, issue, channel, role, agent, device, CLI,
// provider and model; details drill one aggregate bucket down to each
// deduplicated request, its fallback switch and the archived record it
// cites. Nothing here fetches: OpsUsage passes query strings/aborts, and
// formatting keeps unknown (nil/absent) strictly distinct from a reported
// zero.

import type { LogLocate } from './locate'
import {
  normalizeUsageReport,
  type UsageCostRowView,
  type UsageDetailView,
  type UsageFactCostView,
  type UsageFactView,
  type UsageGapView,
  type UsageRowView,
} from './usageContract'

export { normalizeUsageReport }
export type {
  UsageCostRowView,
  UsageDetailView,
  UsageFactCostView,
  UsageFactView,
  UsageGapView,
  UsageReportView,
  UsageRowView,
} from './usageContract'

/** Query fields the view owns on top of the shell's shared project filter. */
export interface UsageFilters {
  issue: string
  channel: string
  conversation: string
  role: string
  agent: string
  device: string
  cli: string
  provider: string
  model: string
  state: string
  date: string
  timeZone: string
  limit: string
}

export const EMPTY_USAGE_FILTERS: UsageFilters = {
  issue: '',
  channel: '',
  conversation: '',
  role: '',
  agent: '',
  device: '',
  cli: '',
  provider: '',
  model: '',
  state: '',
  date: '',
  timeZone: '',
  limit: '',
}

export const USAGE_STATES = ['reported', 'true-zero', 'missing'] as const
export type UsageState = (typeof USAGE_STATES)[number]

export const USAGE_STATE_LABELS: Record<UsageState, string> = {
  reported: '已报告',
  'true-zero': '真实零',
  missing: '缺报',
}

export function stateLabel(state: UsageState): string {
  return USAGE_STATE_LABELS[state]
}

/** Serialize the exact /api/usage query parameters (protocol.UsageQuery). */
export function usageQueryString(project: string, filters: UsageFilters): string {
  const v = new URLSearchParams()
  const put = (key: string, raw: string) => {
    const val = raw.trim()
    if (val) v.set(key, val)
  }
  put('project', project)
  put('issue', filters.issue)
  put('channel', filters.channel)
  put('conversation', filters.conversation)
  put('role', filters.role)
  put('agent', filters.agent)
  put('device', filters.device)
  put('cli', filters.cli)
  put('provider', filters.provider)
  put('model', filters.model)
  put('state', filters.state)
  put('date', filters.date)
  put('time_zone', filters.timeZone)
  put('limit', filters.limit)
  return v.toString()
}

function validCalendarDate(raw: string): boolean {
  if (!/^\d{4}-\d{2}-\d{2}$/.test(raw)) return false
  const [y, m, d] = raw.split('-').map(Number)
  const at = new Date(Date.UTC(y, m - 1, d))
  return (
    at.getUTCFullYear() === y && at.getUTCMonth() === m - 1 && at.getUTCDate() === d
  )
}

function validTimeZone(raw: string): boolean {
  const fixed = /^([+-])(\d{2}):?(\d{2})$/.exec(raw)
  if (fixed) {
    const hh = Number(fixed[2])
    const mm = Number(fixed[3])
    return hh <= 23 && mm <= 59
  }
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: raw }).format(0)
    return true
  } catch {
    return false
  }
}

/**
 * Validate the query before issuing it. Mirrors protocol.UsageQuery.Validate
 * with local wording so an invalid value never reaches the server and its
 * raw body is never read or displayed.
 */
export function validateUsageFilters(filters: UsageFilters): string | null {
  const date = filters.date.trim()
  if (date && !validCalendarDate(date)) return 'date 需要 YYYY-MM-DD 格式'
  const tz = filters.timeZone.trim()
  if (tz && !validTimeZone(tz)) {
    return 'time_zone 需要 IANA 时区名或 UTC 偏移（如 +08:00）'
  }
  const state = filters.state.trim()
  if (state && !USAGE_STATES.includes(state as UsageState)) {
    return 'state 需要 reported、true-zero 或 missing'
  }
  const limit = filters.limit.trim()
  if (limit && !/^\d+$/.test(limit)) return 'limit 需要非负整数'
  return null
}

/** Human scope line for a failed query: where it came from, redacted. */
export function usageScopeText(project: string, filters: UsageFilters): string {
  const parts: string[] = []
  const add = (label: string, raw: string) => {
    const val = raw.trim()
    if (val) parts.push(`${label} ${val}`)
  }
  add('项目', project)
  add('工单', filters.issue)
  add('渠道', filters.channel)
  add('会话', filters.conversation)
  add('角色', filters.role)
  add('成员', filters.agent)
  add('设备', filters.device)
  add('CLI', filters.cli)
  add('供应商', filters.provider)
  add('模型', filters.model)
  add('日期', filters.date)
  add('时区', filters.timeZone)
  if (filters.state) parts.push(`状态 ${selectStateLabel(filters.state)}`)
  if (filters.limit.trim()) parts.push(`条数上限 ${filters.limit.trim()}`)
  return parts.length ? parts.join('，') : '全部记录'
}

function selectStateLabel(raw: string): string {
  return USAGE_STATE_LABELS[raw as UsageState] ?? raw
}
function isObj(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

const USAGE_LOCATE_KEYS = [
  'project',
  'issue',
  'channel',
  'conversation',
  'role',
  'agent',
  'device',
  'cli',
  'provider',
  'model',
  'state',
  'date',
  'timeZone',
  'limit',
] as const

const FILTER_LOCATE_KEYS = USAGE_LOCATE_KEYS.filter(
  (k) => k !== 'project',
) as readonly (keyof UsageFilters)[]

export interface LocatedUsageQuery {
  project: string
  filters: UsageFilters
  /** Locate keys actually applied to the query. */
  applied: string[]
  /** Locate keys present but not part of /api/usage (never guessed). */
  ignored: string[]
}

/**
 * Translate an incoming locate into the real /api/usage query fields.
 * Only protocol dimensions are mapped; any extra field is reported as
 * ignored rather than folded into a wrong parameter.
 */
export function locateToUsageQuery(locate: unknown): LocatedUsageQuery {
  const filters: UsageFilters = { ...EMPTY_USAGE_FILTERS }
  if (!isObj(locate)) return { project: '', filters, applied: [], ignored: [] }
  const applied: string[] = []
  let project = ''
  if (typeof locate.project === 'string' && locate.project.trim()) {
    project = locate.project.trim()
    applied.push('project')
  }
  for (const key of FILTER_LOCATE_KEYS) {
    const raw = locate[key]
    let val = ''
    if (typeof raw === 'string') val = raw.trim()
    else if (typeof raw === 'number' && Number.isFinite(raw)) val = String(raw)
    if (val) {
      filters[key] = val
      applied.push(key)
    }
  }
  const allowed = new Set<string>(USAGE_LOCATE_KEYS)
  const ignored = Object.keys(locate)
    .filter((k) => !allowed.has(k))
    .filter((k) => {
      const v = locate[k]
      return v !== undefined && v !== null && v !== ''
    })
    .sort()
  return { project, filters, applied, ignored }
}

/** Classify one fact by the same rule as usage.Fact.State. */
export function factState(f: UsageFactView): UsageState {
  let hasKnown = false
  for (const v of [f.input_tokens, f.output_tokens, f.cache_read_tokens, f.cache_write_tokens]) {
    if (typeof v !== 'number') continue
    hasKnown = true
    if (v !== 0) return 'reported'
  }
  return hasKnown ? 'true-zero' : 'missing'
}

export function isFallbackSwitch(f: UsageFactView): boolean {
  return Boolean(
    (f.attempt && f.attempt > 0) ||
      f.previous_model ||
      f.previous_provider ||
      f.switch_reason,
  )
}

export function rowKey(row: UsageRowView): string {
  return [
    row.date,
    row.project,
    row.issue,
    row.channel,
    row.role,
    row.agent,
    row.device,
    row.cli,
    row.provider,
    row.model,
  ]
    .map((v) => v ?? '')
    .join('\x1f')
}

/** Stable identity for one drill-down detail card. Same-name members and
 * repeated request ids can occur across projects, channels or archived
 * records, so every scope and locator field participates in the key. */
export function detailKey(d: UsageDetailView): string {
  return [
    d.date,
    d.project,
    d.issue,
    d.channel,
    d.role,
    d.agent,
    d.device,
    d.cli,
    d.fact.provider,
    d.fact.model,
    d.record_channel,
    d.record_conversation,
    d.record_key,
    d.record_event_id,
    d.record_digest,
    d.record_rel,
    d.fact.request_id,
    d.fact.message_id,
    d.fact.native_session_id,
    d.fact.origin,
    d.fact.file,
    typeof d.fact.line === 'number' ? String(d.fact.line) : '',
    typeof d.fact.index === 'number' ? String(d.fact.index) : '',
  ]
    .map((v) => v ?? '')
    .join('\x1f')
}

export interface UsageLocatorRange {
  project?: string
  issue?: string
  recordChannel?: string
  recordConversation?: string
  recordKey?: string
  recordKind?: string
  recordEventId?: string
  recordDigest?: string
  recordRel?: string
  factFile?: string
  factLine?: number
  occurredAt?: string
}

/** Describe only the locator fields actually recorded, so a missing precise
 * anchor shows the real locatable range instead of borrowing the currently
 * selected project or pretending nothing is known. */
export function usageLocatorRangeText(r: UsageLocatorRange): string {
  const parts: string[] = []
  const add = (label: string, raw?: string) => {
    const val = (raw ?? '').trim()
    if (val) parts.push(`${label} ${val}`)
  }
  add('项目', r.project)
  const issue = (r.issue ?? '').trim()
  add('工单', issue ? `#${issue}` : '')
  add('记录渠道', r.recordChannel)
  add('会话', r.recordConversation)
  add('记录键', r.recordKey)
  add('记录类型', r.recordKind)
  add('原件事件', r.recordEventId)
  add('原件摘要', r.recordDigest)
  add('原件文件', r.recordRel)
  if ((r.factFile ?? '').trim()) {
    const line = typeof r.factLine === 'number' && r.factLine > 0 ? `:${r.factLine}` : ''
    parts.push(`事实引用 ${(r.factFile ?? '').trim()}${line}`)
  }
  add('发生时间', r.occurredAt)
  return parts.length ? parts.join('，') : '未记录可定位范围'
}

export function detailLocatorRangeText(d: UsageDetailView): string {
  return usageLocatorRangeText({
    project: d.project,
    issue: d.issue,
    recordChannel: d.record_channel,
    recordConversation: d.record_conversation,
    recordKey: d.record_key,
    recordKind: d.record_kind,
    recordEventId: d.record_event_id,
    recordDigest: d.record_digest,
    recordRel: d.record_rel,
    factFile: d.fact.file,
    factLine: d.fact.line,
    occurredAt: d.fact.occurred_at,
  })
}

function dim(v: string | undefined): string {
  return v ?? ''
}

/** Exact dimension match from an aggregate row to its drill-down details. */
export function detailInRow(row: UsageRowView, d: UsageDetailView): boolean {
  return (
    dim(row.date) === dim(d.date) &&
    dim(row.project) === dim(d.project) &&
    dim(row.issue) === dim(d.issue) &&
    dim(row.channel) === dim(d.channel) &&
    dim(row.role) === dim(d.role) &&
    dim(row.agent) === dim(d.agent) &&
    dim(row.device) === dim(d.device) &&
    dim(row.cli) === dim(d.cli) &&
    dim(row.provider) === dim(d.fact.provider) &&
    dim(row.model) === dim(d.fact.model)
  )
}

export function selectedRowText(row: UsageRowView): string {
  return [
    dateText(row.date),
    [row.project, row.issue].filter(Boolean).join(' # ') || '项目/工单未记录',
    `角色 ${dimText(row.role)}`,
    `成员 ${dimText(row.agent)}`,
    `设备 ${dimText(row.device)}`,
    `模型 ${dimText(row.model)}`,
    `供应商 ${dimText(row.provider)}`,
  ].join(' · ')
}

export function dimText(v: string | undefined): string {
  const val = (v ?? '').trim()
  return val || '未记录'
}

export function dateText(v: string | undefined): string {
  const val = (v ?? '').trim()
  if (!val) return '未记录'
  return val === 'unknown' ? '未知时间' : val
}

export function tokenText(v: number | null | undefined): string {
  return typeof v === 'number' ? v.toLocaleString('en-US') : '未知'
}

export function basisText(v: string | undefined): string {
  const val = (v ?? '').trim()
  if (!val) return '依据未记录'
  if (val === 'actual') return '实际'
  if (val === 'estimated') return '估算'
  if (val === 'unknown') return '未知'
  return val
}

export function originText(v: string | undefined): string {
  const val = (v ?? '').trim()
  if (!val) return '来源未记录'
  if (val === 'native-session') return '原生会话'
  if (val === 'stdout-stream') return '标准输出流'
  if (val === 'terminal') return '终端结果'
  return val
}

export function costAmountText(cost: UsageFactCostView | UsageCostRowView): string {
  const amount = cost.amount
  const currency = (cost.currency ?? '').trim()
  if (typeof amount !== 'number') {
    return currency ? `金额未知（${currency}）` : '金额未知'
  }
  return `${amount}${currency ? ` ${currency}` : '（币种未记录）'}`
}

export function gapWindowText(g: UsageGapView): string {
  const from = g.from ?? ''
  const to = g.to ?? ''
  if (from && to) return `${from} ~ ${to}`
  if (!from && !to) return '时间范围未知'
  return from ? `${from} 起（终点未知）` : `${to} 止（起点未知）`
}

/**
 * Log locate hint for a Team journal record. Returns an exact digest
 * locate when the archived digest is proven, otherwise a body-search clue
 * using the serialized full session value (kind=journal narrows it). Never
 * stacks the outer event's unreliable agent/session/model fields.
 */
export interface UsageLogLocate extends LogLocate {
  q?: string
  digest?: string
  eventId?: string
}

export function teamRecordLogLocate(d: UsageDetailView): UsageLogLocate | null {
  if ((d.record_channel ?? '') !== 'team') return null
  if ((d.record_kind ?? '') !== 'journal') return null
  if (!d.project || !d.issue) return null
  if (d.record_digest) {
    return { project: d.project, issue: d.issue, digest: d.record_digest }
  }
  if (!d.record_key) return null
  return {
    project: d.project,
    issue: d.issue,
    kind: 'journal',
    q: JSON.stringify(d.record_key),
  }
}

export function recordLocatorText(d: UsageDetailView): string {
  const parts: string[] = []
  if (d.record_channel) parts.push(`记录渠道 ${d.record_channel}`)
  if (d.record_kind) parts.push(`记录类型 ${d.record_kind}`)
  if (d.call_kind) parts.push(`调用类型 ${d.call_kind}`)
  if (d.record_conversation) parts.push(`会话 ${d.record_conversation}`)
  if (d.record_key) parts.push(`记录键 ${d.record_key}`)
  if (typeof d.record_attempt === 'number' && d.record_attempt > 0) {
    parts.push(`启动尝试 ${d.record_attempt}`)
  }
  if (d.record_time) parts.push(`记录时间 ${d.record_time}`)
  return parts.length ? parts.join(' · ') : '归档记录定位信息未记录'
}

export function originalCitationText(f: UsageFactView): string {
  const file = f.file?.trim()
  const line = typeof f.line === 'number' && f.line > 0 ? `:${f.line}` : ''
  const origin = originText(f.origin)
  if (!file) return `${origin} · 原件文件未记录`
  return `${origin} · ${file}${line}`
}

export function rawUsageText(raw: unknown): string {
  if (raw === undefined || raw === null) return ''
  if (typeof raw === 'string') return raw
  try {
    return JSON.stringify(raw, null, 2)
  } catch {
    return String(raw)
  }
}

export function isIntakePrivateDetail(d: UsageDetailView): boolean {
  return (
    (d.record_channel ?? '') !== 'team' &&
    Boolean(d.record_conversation) &&
    Boolean(d.record_key)
  )
}
