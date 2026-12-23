// Shared locate (定位) model for the cross-entry navigation of issue #646.
// The global log list (OpsLogs), the single-issue collaboration replay
// (CollabView) and the model usage view (OpsUsage) all point at the same
// underlying records; this module is the single authoritative definition
// of "jump to these records" so the three entries never drift apart.
//
// Conventions for this wave (skeleton only):
// - A locate is a *request*, never a fetch. Views translate a locate into
//   their own query/filter state; nothing here calls the API.
// - `logLocateToQuery` maps only the keys /api/logs already supports
//   (project/issue/kind/agent/session/since). Attempt, candidate (原件)
//   and message fields are carried in the locate and consumed by the
//   downstream drill-down waves; they are never silently dropped into a
//   wrong query key.
// - Drill-down never nests: a row inside LogList emits a locate through
//   its `onLocate` callback; the shell (OpsArea) rerenders the ONE top
//   level list with new locate params. Recursion is forbidden by design.

/** Everything the entries can use to pin down the same records. */
export interface LogLocate {
  project?: string
  issue?: string
  /** 尝试序号 (LogEventView.delegation); downstream drill-down wave. */
  attempt?: number
  /** 候选/原件 digest; consumed by the on-demand original wave. */
  candidate?: string
  session?: string
  kind?: string
  agent?: string
  since?: string
  /** Source message id, for jumping from a message to its records. */
  messageId?: string
}

/** Minimal usage-side locate shared with the future usage view. */
export interface UsageLocate {
  project?: string
  issue?: string
  agent?: string
  model?: string
  provider?: string
  since?: string
}

/** Which keys /api/logs accepts today; everything else stays in the locate. */
const QUERY_KEYS = ['project', 'issue', 'kind', 'agent', 'session', 'since'] as const

/**
 * Serialize a locate into the /api/logs query string. Unsupported locate
 * fields (attempt/candidate/messageId) are intentionally not emitted.
 */
export function logLocateToQuery(locate: LogLocate): string {
  const v = new URLSearchParams()
  for (const key of QUERY_KEYS) {
    const raw = locate[key]
    const val = typeof raw === 'string' ? raw.trim() : raw != null ? String(raw) : ''
    if (val) v.set(key, val)
  }
  return v.toString()
}

/** Seed log filter fields from a locate (used by OpsLogs drill-down). */
export function locateToLogFilters(locate: LogLocate): Partial<Record<(typeof QUERY_KEYS)[number], string>> {
  const out: Partial<Record<(typeof QUERY_KEYS)[number], string>> = {}
  for (const key of QUERY_KEYS) {
    const raw = locate[key]
    const val = typeof raw === 'string' ? raw.trim() : raw != null ? String(raw) : ''
    if (val) out[key] = val
  }
  return out
}

/** One-line human readable chip text for a locate, for banners and titles. */
export function describeLocate(locate: LogLocate | UsageLocate): string {
  const l = locate as Record<string, unknown>
  const str = (k: string) => (typeof l[k] === 'string' ? (l[k] as string).trim() : '')
  const parts: string[] = []
  const candidate = str('candidate')
  if (candidate) parts.push(`原件 ${candidate.slice(0, 12)}`)
  if (typeof l.attempt === 'number') parts.push(`尝试 ${l.attempt}`)
  const messageId = str('messageId')
  if (messageId) parts.push(`消息 ${messageId}`)
  const model = str('model')
  if (model) parts.push(`模型 ${model}`)
  const provider = str('provider')
  if (provider) parts.push(`供应商 ${provider}`)
  const project = str('project')
  const issue = str('issue')
  if (project) parts.push(issue ? `${project} #${issue}` : project)
  const session = str('session')
  if (session) parts.push(`session ${session}`)
  const kind = str('kind')
  if (kind) parts.push(kind)
  const agent = str('agent')
  if (agent) parts.push(agent)
  const since = str('since')
  if (since) parts.push(`自 ${since}`)
  return parts.join(' · ') || '全部记录'
}
