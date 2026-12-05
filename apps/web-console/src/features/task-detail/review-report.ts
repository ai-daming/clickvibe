/**
 * Display-boundary parser for the persisted review report.
 *
 * `store.Task.ReviewReport` keeps the reviewer's ORIGINAL raw parsed text
 * verbatim (apps/daemon/internal/runner/review.go): plain JSON or the exact
 * ```json LF fence, both with possible outer whitespace. Returns the two
 * display fields for a minimally verdict-shaped object — string decision,
 * string baseline, non-blank summary, optional decisionBrief (omitted, null
 * or blank means absent; any other type is rejected) — or null for
 * malformed/unrecognized texts, which the caller renders verbatim. Field
 * values keep their original Markdown whitespace, and no daemon gate
 * (decision vocabulary, breaker/scope audit, findings) is re-validated.
 */
export interface ReviewReportVerdict {
  /** Present only when the optional field is a non-blank string. */
  decisionBrief?: string
  summary: string
}

/** Exact fence markers the daemon's `review.Parse` cuts, LF only. */
const JSON_FENCE_PREFIX = '```json\n'
const JSON_FENCE_SUFFIX = '\n```'

const nonBlank = (value: unknown): value is string => typeof value === 'string' && value.trim() !== ''

export function parseReviewReport(raw: string): ReviewReportVerdict | null {
  let candidate = raw.trim()
  if (candidate.startsWith(JSON_FENCE_PREFIX)) {
    const body = candidate.slice(JSON_FENCE_PREFIX.length)
    if (!body.endsWith(JSON_FENCE_SUFFIX)) return null
    candidate = body.slice(0, -JSON_FENCE_SUFFIX.length)
  }
  let parsed: unknown
  try {
    parsed = JSON.parse(candidate)
  } catch {
    return null
  }
  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null
  const { decision, baseline, summary, decisionBrief } = parsed as Record<string, unknown>
  if (!nonBlank(decision) || !nonBlank(baseline) || !nonBlank(summary)) return null
  if (decisionBrief !== undefined && decisionBrief !== null && typeof decisionBrief !== 'string') return null
  const verdict: ReviewReportVerdict = { summary }
  if (nonBlank(decisionBrief)) verdict.decisionBrief = decisionBrief as string
  return verdict
}
