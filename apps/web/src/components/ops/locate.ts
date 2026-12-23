// Shared locate (定位) model for the cross-entry navigation of issue #646.
// The global log list (OpsLogs), the single-issue collaboration replay
// (CollabView) and the model usage view (OpsUsage) all point at the same
// underlying records; this module is the single authoritative definition
// of "jump to these records" so the three entries never drift apart.
//
// Conventions:
// - A locate is a *request*, never a fetch. Views translate a locate into
//   their own query/filter state; nothing here calls the API.
// - `logLocateToQuery` maps only the exact keys /api/logs supports.
//   Field → query-key aliases are explicit below: `messageId` is sent as
//   `message_id` (the recorded event.audit.message_id, never guessed from
//   body text). `delegation` is the recorded delegation round (the
//   /api/logs `delegation` filter). `attempt` is the separate journal /
//   usage launch attempt — it is carried for display and must NOT be sent
//   as `delegation` or as an `attempt=` query key (the backend has no
//   such log filter). `digest` locates the recorded artifact/original
//   content digest; `candidate` stays the candidate SHA only — 原件 digest
//   and 候选 SHA are kept apart on purpose and never placed in each
//   other's key.
// - `q` is a substring authoritative-body search hint, never an exact-match
//   key — never claim a unique correspondence. When searching a team
//   journal session value, pair it with kind=journal and the FULL value
//   quoted (q=<JSON.stringify(value)>) to avoid substring false positives
//   (e.g. sess-2 matching sess-20). Prefer the exact keys above when one
//   exists; usage's JournalSummary.record_key fallback only uses this hint.
// - Drill-down never nests: a row inside LogList emits a locate through
//   its `onLocate` callback; the shell rerenders the ONE top level list
//   with new locate params. Recursion is forbidden by design.

/** Everything the entries can use to pin down the same records. */
export interface LogLocate {
  project?: string
  issue?: string
  /** Recorded delegation round (LogEventView.delegation); sent as the
   * /api/logs `delegation` filter. */
  delegation?: number
  /** Journal / usage launch attempt; display-only, never mapped to a
   * log query key (it is not the delegation round). */
  attempt?: number
  /** Candidate SHA — exactly the /api/logs `candidate=` filter value. */
  candidate?: string
  /** Original content digest — exactly the /api/logs `digest=` filter value. */
  digest?: string
  session?: string
  kind?: string
  to?: string
  agent?: string
  since?: string
  /** Exact call identifier (or legacy audit request ID). */
  call?: string
  /** Exact recorded model label. */
  model?: string
  /** Exact recorded provider label. */
  provider?: string
  /** Exact recorded result label. */
  result?: string
  /** Exact recorded PR identifier. */
  pr?: string
  /** Exact commit SHA (candidate or delivered commit). */
  commit?: string
  /** Scoped authoritative-body search text (the /api/logs `q=` filter);
   * substring hint semantics, see the module comment. */
  q?: string
  /** Source message id; sent as the /api/logs `message_id` filter
   * (recorded event.audit.message_id, never guessed from body text). */
  messageId?: string
}

/** Usage-side locate carrying the exact-match dimensions of /api/usage.
 * The type is the shared model only; mapping it into the /api/usage
 * query string stays in the usage view. `date` is YYYY-MM-DD and
 * `timeZone` an IANA name or UTC offset; `limit` mirrors the usage limit.
 */
export interface UsageLocate {
  project?: string
  issue?: string
  channel?: string
  conversation?: string
  role?: string
  agent?: string
  device?: string
  cli?: string
  provider?: string
  model?: string
  state?: string
  /** Usage day, YYYY-MM-DD. */
  date?: string
  /** IANA zone name or UTC offset string. */
  timeZone?: string
  limit?: string
}

/** Locate field → /api/logs query key, including the explicit aliases
 * (messageId→message_id). `attempt` is deliberately absent. Order is
 * stable for tests. */
const QUERY_MAP: [keyof LogLocate, string][] = [
  ['project', 'project'],
  ['issue', 'issue'],
  ['kind', 'kind'],
  ['to', 'to'],
  ['agent', 'agent'],
  ['session', 'session'],
  ['since', 'since'],
  ['call', 'call'],
  ['model', 'model'],
  ['provider', 'provider'],
  ['result', 'result'],
  ['pr', 'pr'],
  ['commit', 'commit'],
  ['candidate', 'candidate'],
  ['digest', 'digest'],
  ['delegation', 'delegation'],
  ['messageId', 'message_id'],
  ['q', 'q'],
]

/** Filter field name for a locate field, used by OpsLogs' form state.
 * The form keeps the locate field names for the aliases so the seeded
 * inputs stay human-readable (尝试 / 消息). */
const FILTER_MAP: [keyof LogLocate, string][] = [
  ['project', 'project'],
  ['issue', 'issue'],
  ['kind', 'kind'],
  ['to', 'to'],
  ['agent', 'agent'],
  ['session', 'session'],
  ['since', 'since'],
  ['call', 'call'],
  ['model', 'model'],
  ['provider', 'provider'],
  ['result', 'result'],
  ['pr', 'pr'],
  ['commit', 'commit'],
  ['candidate', 'candidate'],
  ['digest', 'digest'],
  ['delegation', 'delegation'],
  ['messageId', 'messageId'],
  ['q', 'q'],
]

/** Serialize a locate into the /api/logs query string. Only the exact
 * match keys above are emitted; a substring `q` rides along as its own hint. */
export function logLocateToQuery(locate: LogLocate): string {
  const v = new URLSearchParams()
  for (const [field, key] of QUERY_MAP) {
    const raw = locate[field]
    const val = typeof raw === 'string' ? raw.trim() : raw != null ? String(raw) : ''
    if (val) v.set(key, val)
  }
  return v.toString()
}

/** Seed log filter fields from a locate (used by OpsLogs on mount). */
export function locateToLogFilters(
  locate: LogLocate,
): Partial<Record<(typeof FILTER_MAP)[number][1], string>> {
  const out: Partial<Record<(typeof FILTER_MAP)[number][1], string>> = {}
  for (const [field, name] of FILTER_MAP) {
    const raw = locate[field]
    const val = typeof raw === 'string' ? raw.trim() : raw != null ? String(raw) : ''
    if (val) out[name] = val
  }
  return out
}

/** One-line human readable chip text for a locate, for banners and titles. */
export function describeLocate(locate: LogLocate | UsageLocate): string {
  const l = locate as Record<string, unknown>
  const str = (k: string) => (typeof l[k] === 'string' ? (l[k] as string).trim() : '')
  const parts: string[] = []
  const candidate = str('candidate')
  if (candidate) parts.push(`候选 ${candidate.slice(0, 12)}`)
  const digest = str('digest')
  if (digest) parts.push(`原件 ${digest.slice(0, 12)}`)
  if (typeof l.delegation === 'number') parts.push(`派工第 ${l.delegation} 轮`)
  if (typeof l.attempt === 'number') parts.push(`尝试 ${l.attempt}`)
  const messageId = str('messageId')
  if (messageId) parts.push(`消息 ${messageId}`)
  const call = str('call')
  if (call) parts.push(`调用 ${call}`)
  const q = str('q')
  if (q) parts.push(`正文 “${q}”`)
  const model = str('model')
  if (model) parts.push(`模型 ${model}`)
  const provider = str('provider')
  if (provider) parts.push(`供应商 ${provider}`)
  const result = str('result')
  if (result) parts.push(`结果 ${result}`)
  const pr = str('pr')
  if (pr) parts.push(`PR ${pr}`)
  const commit = str('commit')
  if (commit) parts.push(`提交 ${commit.slice(0, 12)}`)
  const project = str('project')
  const issue = str('issue')
  if (project) parts.push(issue ? `${project} #${issue}` : project)
  const session = str('session')
  if (session) parts.push(`session ${session}`)
  const kind = str('kind')
  if (kind) parts.push(kind)
  const to = str('to')
  if (to) parts.push(`目标 ${to}`)
  const agent = str('agent')
  if (agent) parts.push(agent)
  const since = str('since')
  if (since) parts.push(`自 ${since}`)
  return parts.join(' · ') || '全部记录'
}
