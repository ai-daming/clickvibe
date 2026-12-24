// Shared usage-fact helpers for the V4 team detail data layer. They reuse
// the standalone usage view's field normalizers so the team detail, the
// issue list and /api/usage agree on one payload contract: missing token
// sums and cost amounts stay unknown (never zero), and a partial gap list
// degrades locally without discarding the verified row it accompanies.
import type { LogGapView, UsageSummary } from '../../api/types'
import {
  normalizeUsageGap,
  normalizeUsageRow,
  type UsageCostRowView,
  type UsageRowView,
} from '../ops/usageContract'

export interface ParsedUsageGaps {
  gaps?: LogGapView[]
  dropped: boolean
}

/** Validate one bounded gap list, dropping only the malformed entries. */
export function parseUsageGaps(raw: unknown): ParsedUsageGaps {
  if (raw === undefined || raw === null) return { dropped: false }
  if (!Array.isArray(raw)) return { dropped: true }
  const gaps: LogGapView[] = []
  let dropped = false
  for (const item of raw) {
    const gap = normalizeUsageGap(item)
    if (gap) gaps.push(gap)
    else dropped = true
  }
  return gaps.length ? { gaps, dropped } : { dropped }
}

export interface ParsedUsageSummary {
  summary?: UsageSummary
  invalid: boolean
  gapsDropped: boolean
}

/** Validate one compact UsageSummary (issue item or member runtime fact). */
export function parseUsageSummary(raw: unknown): ParsedUsageSummary {
  const row = normalizeUsageRow(raw)
  if (!row) return { invalid: true, gapsDropped: false }
  const gaps = parseUsageGaps((raw as Record<string, unknown>).gaps)
  const summary: UsageSummary = { ...row }
  if (gaps.gaps) summary.gaps = gaps.gaps
  return { summary, invalid: false, gapsDropped: gaps.dropped }
}

function sumToken(rows: UsageRowView[], field: keyof UsageRowView): number | undefined {
  let seen = false
  let total = 0
  for (const row of rows) {
    const value = row[field]
    if (typeof value !== 'number') continue
    seen = true
    total += value
  }
  return seen ? total : undefined
}

interface CostBucket {
  currency?: string
  basis?: string
  pricing_version?: string
  source?: string
  amount?: number
  hasAmount: boolean
  requests: number
}

/**
 * Fold the issue usage report's aggregate rows into the same compact
 * UsageSummary shape /api/items serves, for callers without an Item. Rows
 * are disjoint aggregation buckets, so counts, token sums and cost buckets
 * add up directly; unknown sums stay absent.
 */
export function summarizeUsageRows(rows: UsageRowView[], gaps?: LogGapView[]): UsageSummary {
  let requests = 0
  let reported = 0
  let trueZero = 0
  let missing = 0
  let costUnknown = 0
  const buckets = new Map<string, CostBucket>()
  const order: string[] = []
  for (const row of rows) {
    requests += row.requests
    reported += row.reported
    trueZero += row.true_zero
    missing += row.missing
    costUnknown += row.cost_unknown ?? 0
    for (const cost of row.costs ?? []) {
      const key = [
        cost.currency ?? '',
        cost.basis ?? '',
        cost.pricing_version ?? '',
        cost.source ?? '',
      ].join('\x1f')
      let bucket = buckets.get(key)
      if (!bucket) {
        bucket = {
          currency: cost.currency,
          basis: cost.basis,
          pricing_version: cost.pricing_version,
          source: cost.source,
          hasAmount: false,
          requests: 0,
        }
        buckets.set(key, bucket)
        order.push(key)
      }
      bucket.requests += cost.requests
      if (typeof cost.amount === 'number') {
        bucket.amount = (bucket.amount ?? 0) + cost.amount
        bucket.hasAmount = true
      }
    }
  }
  const costs: UsageCostRowView[] = order.map((key) => {
    const bucket = buckets.get(key) as CostBucket
    const out: UsageCostRowView = { requests: bucket.requests }
    if (bucket.currency !== undefined) out.currency = bucket.currency
    if (bucket.basis !== undefined) out.basis = bucket.basis
    if (bucket.pricing_version !== undefined) out.pricing_version = bucket.pricing_version
    if (bucket.source !== undefined) out.source = bucket.source
    if (bucket.hasAmount) out.amount = bucket.amount
    return out
  })
  const summary: UsageSummary = {
    requests,
    reported,
    true_zero: trueZero,
    missing,
    cost_unknown: costUnknown,
  }
  const input = sumToken(rows, 'input_tokens')
  const output = sumToken(rows, 'output_tokens')
  const cacheRead = sumToken(rows, 'cache_read_tokens')
  const cacheWrite = sumToken(rows, 'cache_write_tokens')
  if (input !== undefined) summary.input_tokens = input
  if (output !== undefined) summary.output_tokens = output
  if (cacheRead !== undefined) summary.cache_read_tokens = cacheRead
  if (cacheWrite !== undefined) summary.cache_write_tokens = cacheWrite
  if (costs.length) summary.costs = costs
  if (gaps?.length) summary.gaps = gaps
  return summary
}
