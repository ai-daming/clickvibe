import { ApiError } from '../../api/client'
import type { LogsResponse } from '../../api/types'

// Pure query/diagnostic model for the raw-logs view: one snapshot of the
// exposed filters feeds both the index list and the NDJSON export, and the
// same snapshot produces the readable scope shown with results, failures
// and exports. Issue #848 keeps project observation and system source
// filtering on the same query keys so both scopes carry their source.

/** The text filters this view exposes on top of the shared project filter. */
export interface LogFilters {
  issue: string
  profile: string
  kind: string
  to: string
  agent: string
  session: string
  since: string
  until: string
  limit: string
  call: string
  model: string
  provider: string
  result: string
  pr: string
  commit: string
  candidate: string
  digest: string
  delegation: string
  messageId: string
  q: string
}

export const EMPTY_FILTERS: LogFilters = {
  issue: '',
  profile: '',
  kind: '',
  to: '',
  agent: '',
  session: '',
  since: '',
  until: '',
  limit: '',
  call: '',
  model: '',
  provider: '',
  result: '',
  pr: '',
  commit: '',
  candidate: '',
  digest: '',
  delegation: '',
  messageId: '',
  q: '',
}

/** One snapshot of the filters, serialized for both the list and the export. */
export function buildQuery(project: string, f: LogFilters): string {
  const v = new URLSearchParams()
  const put = (key: string, raw: string) => {
    const val = raw.trim()
    if (val) v.set(key, val)
  }
  put('project', project)
  put('issue', f.issue)
  put('profile', f.profile)
  put('kind', f.kind)
  put('to', f.to)
  put('agent', f.agent)
  put('session', f.session)
  put('since', f.since)
  put('until', f.until)
  put('limit', f.limit)
  put('call', f.call)
  put('model', f.model)
  put('provider', f.provider)
  put('result', f.result)
  put('pr', f.pr)
  put('commit', f.commit)
  put('candidate', f.candidate)
  put('digest', f.digest)
  put('delegation', f.delegation)
  put('message_id', f.messageId)
  put('q', f.q)
  return v.toString()
}

/** Local wording for a canceled or invalid read — never a fake-complete. */
export function readErrorText(err: unknown): string {
  if (err instanceof ApiError && err.status === 499) return '查询已取消，本页结果不完整，请重新查询'
  if (err instanceof ApiError && err.status === 400) {
    return '查询条件无效，请核对时间、工单或定位字段后重试'
  }
  return err instanceof Error ? err.message : '读取日志失败'
}

const SCOPE_LABELS: [keyof LogFilters, string][] = [
  ['issue', '工单'],
  ['profile', '档案'],
  ['kind', '类型'],
  ['to', '目标'],
  ['agent', '成员'],
  ['session', '运行'],
  ['since', '自'],
  ['until', '至'],
  ['limit', '条数'],
  ['call', '调用'],
  ['model', '模型'],
  ['provider', '供应商'],
  ['result', '结果'],
  ['pr', 'PR'],
  ['commit', '提交'],
  ['candidate', '候选'],
  ['digest', '原件'],
  ['delegation', '派工第'],
  ['messageId', '消息'],
  ['q', '正文'],
]

/** One-line readable scope of the current form for diagnostics/export. */
export function describeLogScope(project: string, f: LogFilters): string {
  const parts = [project ? `项目 ${project}` : '全部项目']
  for (const [key, label] of SCOPE_LABELS) {
    const value = f[key].trim()
    if (!value) continue
    if (key === 'delegation') parts.push(`${label} ${value} 轮`)
    else if (key === 'q') parts.push(`${label} “${value}”`)
    else if (key === 'issue') parts.push(`${label} #${value}`)
    else parts.push(`${label} ${value}`)
  }
  return parts.join(' · ')
}

/** Client-side checks that would otherwise only surface as a generic 400. */
export function validateLogFilters(project: string, f: LogFilters): string | null {
  const issue = f.issue.trim()
  if (f.q.trim() && !project && !issue) {
    return '搜索日志正文前，请先选择来源项目或填写工单号。'
  }
  const rfc3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/
  const since = f.since.trim()
  const until = f.until.trim()
  if (since && !rfc3339.test(since)) {
    return '起始时间需使用 RFC3339 格式，如 2025-01-01T00:00:00Z'
  }
  if (until && !rfc3339.test(until)) {
    return '截止时间需使用 RFC3339 格式，如 2025-01-01T00:00:00Z'
  }
  if (since && until && Date.parse(since) > Date.parse(until)) {
    return '截止时间不能早于起始时间，请调整时间范围。'
  }
  if (f.limit.trim() && !/^\d+$/.test(f.limit.trim())) {
    return '条数需填写非负整数。'
  }
  if (f.delegation.trim() && !/^[1-9]\d*$/.test(f.delegation.trim())) {
    return '派工轮次需填写正整数。'
  }
  return null
}

/** Derive the completeness state from one page, never forgetting an
 * earlier page's gap: once a result reported `complete=false`, a later
 * complete-looking page cannot make the accumulated result look complete. */
export function nextComplete(prev: boolean | null, page: LogsResponse): boolean | null {
  if (prev === false || page.complete === false) return false
  if ((page.incomplete?.length ?? 0) > 0) return false
  return typeof page.complete === 'boolean' ? page.complete : null
}

/** Locate fields that are display-only (no /api/logs filter key). */
export function unmappedLocate(locate: unknown): string[] {
  if (!locate || typeof locate !== 'object') return []
  const l = locate as Record<string, unknown>
  const out: string[] = []
  if (typeof l.attempt === 'number') out.push(`尝试 ${l.attempt}`)
  return out
}

/** Continuation request: the cursor replaces the explicit first-page marker. */
export function withCursor(query: string, cursor: string): string {
  const v = new URLSearchParams(query)
  v.delete('page')
  v.set('cursor', cursor)
  return v.toString()
}
