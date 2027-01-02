import { isCredentialSelection, type CredentialSelectionView } from './usageRuntimeContract'

// Contract mirror and strict parser for the real /api/usage response
// (protocol.UsageReport / UsageRow / UsageDetail / usage.Fact, issue #646).
// Unknown or omitted fields stay unknown: nil token sums and nil cost
// amounts are never coerced to zero, and a payload that violates the
// contract is rejected so the view never presents malformed data as a
// complete empty report.

export interface UsageGapView {
  scope: string
  reason: string
  from?: string
  to?: string
}

/** One cost bucket inside an aggregate row. `amount` nil means unknown. */
export interface UsageCostRowView {
  currency?: string
  basis?: string
  pricing_version?: string
  source?: string
  amount?: number | null
  requests: number
}

/** One aggregate row — the exact dimensions /api/usage grouped on. */
export interface UsageRowView {
  date?: string
  project?: string
  issue?: string
  channel?: string
  role?: string
  agent?: string
  device?: string
  cli?: string
  provider?: string
  model?: string
  requests: number
  reported: number
  true_zero: number
  missing: number
  input_tokens?: number | null
  output_tokens?: number | null
  cache_read_tokens?: number | null
  cache_write_tokens?: number | null
  costs?: UsageCostRowView[] | null
  cost_unknown?: number
}

/** The per-request fact exactly as archived (usage.Fact). */
export interface UsageFactView {
  cli?: string
  native_session_id?: string
  request_id?: string
  message_id?: string
  index?: number
  origin?: string
  file?: string
  line?: number
  raw_usage?: unknown
  occurred_at?: string
  model?: string
  provider?: string
  api?: string
  stop_reason?: string
  is_error?: boolean | null
  error_kind?: string
  input_tokens?: number | null
  output_tokens?: number | null
  cache_read_tokens?: number | null
  cache_write_tokens?: number | null
  cost?: UsageFactCostView | null
  // Fallback switch facts (not delegation/attempt of a work item).
  attempt?: number
  previous_model?: string
  previous_provider?: string
  switch_reason?: string
}

export interface UsageFactCostView {
  amount?: number | null
  currency?: string
  basis?: string
  pricing_version?: string
  source?: string
}

/** One deduplicated request plus the archived record locator it came from. */
export interface UsageDetailView {
  date?: string
  project?: string
  issue?: string
  channel?: string
  role?: string
  agent?: string
  device?: string
  cli?: string
  record_channel?: string
  record_conversation?: string
  record_key?: string
  record_kind?: string
  call_kind?: string
  record_time?: string
  // Additive #646 anchors: absent on legacy/unproven records, never guessed.
  record_event_id?: string
  record_digest?: string
  record_rel?: string
  record_attempt?: number
  credential_selection?: string
  credential_attribution?: string
  credential_attribution_reason?: string
  plan_id?: string
  plan_name?: string
  fact: UsageFactView
}

export interface UsageReportView {
  generated?: string
  time_zone?: string
  rows: UsageRowView[]
  details: UsageDetailView[]
  gaps: UsageGapView[]
  selections?: CredentialSelectionView[]
}

function strVal(v: unknown): string | undefined {
  return typeof v === 'string' ? v : undefined
}

function numVal(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined
}

function tokenVal(v: unknown): number | null | undefined {
  if (v === null) return null
  if (typeof v === 'number' && Number.isFinite(v)) return v
  return undefined
}

function isObj(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function isCount(v: unknown): v is number {
  return typeof v === 'number' && Number.isInteger(v) && v >= 0
}

function normalizeCost(raw: unknown): UsageCostRowView | null | false {
  if (!isObj(raw)) return false
  if (!isCount(raw.requests)) return false
  const amount = raw.amount
  if (amount !== undefined && amount !== null && (typeof amount !== 'number' || !Number.isFinite(amount))) {
    return false
  }
  return {
    currency: strVal(raw.currency),
    basis: strVal(raw.basis),
    pricing_version: strVal(raw.pricing_version),
    source: strVal(raw.source),
    amount: amount === null ? null : numVal(amount),
    requests: raw.requests,
  }
}

function normalizeRow(raw: unknown): UsageRowView | null {
  if (!isObj(raw)) return null
  if (
    !isCount(raw.requests) ||
    !isCount(raw.reported) ||
    !isCount(raw.true_zero) ||
    !isCount(raw.missing)
  ) {
    return null
  }
  const costs: UsageCostRowView[] = []
  if (raw.costs !== undefined && raw.costs !== null) {
    if (!Array.isArray(raw.costs)) return null
    for (const c of raw.costs) {
      const norm = normalizeCost(c)
      if (!norm) return null
      costs.push(norm)
    }
  }
  const costUnknown = raw.cost_unknown
  if (costUnknown !== undefined && !isCount(costUnknown)) return null
  return {
    date: strVal(raw.date),
    project: strVal(raw.project),
    issue: strVal(raw.issue),
    channel: strVal(raw.channel),
    role: strVal(raw.role),
    agent: strVal(raw.agent),
    device: strVal(raw.device),
    cli: strVal(raw.cli),
    provider: strVal(raw.provider),
    model: strVal(raw.model),
    requests: raw.requests,
    reported: raw.reported,
    true_zero: raw.true_zero,
    missing: raw.missing,
    input_tokens: tokenVal(raw.input_tokens),
    output_tokens: tokenVal(raw.output_tokens),
    cache_read_tokens: tokenVal(raw.cache_read_tokens),
    cache_write_tokens: tokenVal(raw.cache_write_tokens),
    costs,
    cost_unknown: costUnknown,
  }
}

function normalizeFactCost(raw: unknown): UsageFactCostView | null | undefined {
  if (raw === null || raw === undefined) return undefined
  if (!isObj(raw)) return null
  return {
    amount: tokenVal(raw.amount),
    currency: strVal(raw.currency),
    basis: strVal(raw.basis),
    pricing_version: strVal(raw.pricing_version),
    source: strVal(raw.source),
  }
}

function normalizeFact(raw: unknown): UsageFactView | null {
  if (!isObj(raw)) return null
  const isError = raw.is_error
  if (isError !== undefined && isError !== null && typeof isError !== 'boolean') return null
  return {
    cli: strVal(raw.cli),
    native_session_id: strVal(raw.native_session_id),
    request_id: strVal(raw.request_id),
    message_id: strVal(raw.message_id),
    index: numVal(raw.index),
    origin: strVal(raw.origin),
    file: strVal(raw.file),
    line: numVal(raw.line),
    raw_usage: raw.raw_usage,
    occurred_at: strVal(raw.occurred_at),
    model: strVal(raw.model),
    provider: strVal(raw.provider),
    api: strVal(raw.api),
    stop_reason: strVal(raw.stop_reason),
    is_error: isError === null ? null : (isError as boolean | undefined),
    error_kind: strVal(raw.error_kind),
    input_tokens: tokenVal(raw.input_tokens),
    output_tokens: tokenVal(raw.output_tokens),
    cache_read_tokens: tokenVal(raw.cache_read_tokens),
    cache_write_tokens: tokenVal(raw.cache_write_tokens),
    cost: normalizeFactCost(raw.cost) as UsageFactCostView | null | undefined,
    attempt: numVal(raw.attempt),
    previous_model: strVal(raw.previous_model),
    previous_provider: strVal(raw.previous_provider),
    switch_reason: strVal(raw.switch_reason),
  }
}

function normalizeDetail(raw: unknown): UsageDetailView | null {
  if (!isObj(raw)) return null
  const fact = normalizeFact(raw.fact)
  if (!fact) return null
  const attempt = raw.record_attempt
  if (attempt !== undefined && !isCount(attempt)) return null
  return {
    date: strVal(raw.date),
    project: strVal(raw.project),
    issue: strVal(raw.issue),
    channel: strVal(raw.channel),
    role: strVal(raw.role),
    agent: strVal(raw.agent),
    device: strVal(raw.device),
    cli: strVal(raw.cli),
    record_channel: strVal(raw.record_channel),
    record_conversation: strVal(raw.record_conversation),
    record_key: strVal(raw.record_key),
    record_kind: strVal(raw.record_kind),
    call_kind: strVal(raw.call_kind),
    record_time: strVal(raw.record_time),
    record_event_id: strVal(raw.record_event_id),
    record_digest: strVal(raw.record_digest),
    record_rel: strVal(raw.record_rel),
    record_attempt: attempt as number | undefined,
    credential_selection: strVal(raw.credential_selection),
    credential_attribution: strVal(raw.credential_attribution),
    credential_attribution_reason: strVal(raw.credential_attribution_reason),
    plan_id: strVal(raw.plan_id),
    plan_name: strVal(raw.plan_name),
    fact,
  }
}

function normalizeGap(raw: unknown): UsageGapView | null {
  if (!isObj(raw)) return null
  if (typeof raw.scope !== 'string' || typeof raw.reason !== 'string') return null
  const from = strVal(raw.from)
  const to = strVal(raw.to)
  return { scope: raw.scope, reason: raw.reason, ...(from ? { from } : {}), ...(to ? { to } : {}) }
}

/**
 * Parse one /api/usage response. Returns null when the payload does not
 * satisfy the real contract so the view reports a malformed answer instead
 * of presenting missing fields as zero or a complete empty report.
 */
export function normalizeUsageReport(raw: unknown): UsageReportView | null {
  if (!isObj(raw)) return null
  if (!Array.isArray(raw.rows)) return null
  const rows: UsageRowView[] = []
  for (const r of raw.rows) {
    const row = normalizeRow(r)
    if (!row) return null
    rows.push(row)
  }
  const details: UsageDetailView[] = []
  if (raw.details !== undefined && raw.details !== null) {
    if (!Array.isArray(raw.details)) return null
    for (const d of raw.details) {
      const det = normalizeDetail(d)
      if (!det) return null
      details.push(det)
    }
  }
  const gaps: UsageGapView[] = []
  if (raw.gaps !== undefined && raw.gaps !== null) {
    if (!Array.isArray(raw.gaps)) return null
    for (const g of raw.gaps) {
      const gap = normalizeGap(g)
      if (!gap) return null
      gaps.push(gap)
    }
  }
  return {
    generated: strVal(raw.generated),
    time_zone: strVal(raw.time_zone),
    rows,
    details,
    gaps,
    selections: Array.isArray(raw.selections) ? raw.selections.filter(isCredentialSelection) : undefined,
  }
}

// Shared field-level normalizers reused by the team-detail runtime parser
// so a compact usage summary / detail / gap is validated by the exact same
// contract as the standalone usage view.
export const normalizeUsageRow = normalizeRow
export const normalizeUsageDetail = normalizeDetail
export const normalizeUsageGap = normalizeGap
