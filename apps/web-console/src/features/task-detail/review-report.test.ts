import { describe, expect, it } from 'vitest'

import { parseReviewReport } from './review-report'

// Fixtures mirror what review.go persists into ReviewReport: the reviewer's
// ORIGINAL raw parsed text — plain JSON or the exact ```json LF fence with
// outer whitespace — never a re-serialization. The parser only decides HOW
// the page renders the text; it never re-validates the daemon gates.
const VERDICT = {
  decision: 'APPROVE',
  baseline: '3f9c2a1b7d4e5a6b8c9d0e1f2a3b4c5d6e7f8091',
  breakerState: 'NORMAL',
  scopeAudit: 'COMPLETE',
  summary: '## Technical appendix\n\n- Scope audit: `COMPLETE`.',
  decisionBrief: '## Decision\n\n**Approve** at the frozen baseline.',
}

describe('parseReviewReport', () => {
  it('parses plain JSON, ignoring gate fields', () => {
    expect(parseReviewReport(JSON.stringify(VERDICT))).toEqual({
      summary: VERDICT.summary,
      decisionBrief: VERDICT.decisionBrief,
    })
  })

  it('parses the exact ```json LF fence with outer whitespace', () => {
    const raw = '\n```json\n' + JSON.stringify(VERDICT, null, 2) + '\n```\n  '
    expect(parseReviewReport(raw)).toEqual({ summary: VERDICT.summary, decisionBrief: VERDICT.decisionBrief })
  })

  it('keeps field whitespace verbatim without gating the decision value', () => {
    const raw = JSON.stringify({
      decision: ' WAIT ',
      baseline: ' abc ',
      summary: '  Kept.  ',
      decisionBrief: ' Brief. ',
    })
    expect(parseReviewReport(raw)).toEqual({ summary: '  Kept.  ', decisionBrief: ' Brief. ' })
  })

  it('treats omitted, null and blank decisionBrief as absent', () => {
    const { decisionBrief: _omitted, ...withoutBrief } = VERDICT
    expect(parseReviewReport(JSON.stringify(withoutBrief))).toEqual({ summary: VERDICT.summary })
    expect(parseReviewReport(JSON.stringify({ ...VERDICT, decisionBrief: null }))).toEqual({ summary: VERDICT.summary })
    expect(parseReviewReport(JSON.stringify({ ...VERDICT, decisionBrief: '  ' }))).toEqual({ summary: VERDICT.summary })
  })

  it('returns null for every fallback case', () => {
    const fallbacks = [
      '## Verdict\n\n**Approved** with two notes.\n', // legacy hand-written markdown
      '  {"decision": "APPROVE", broken\n ', // malformed JSON
      '```json\n' + JSON.stringify(VERDICT), // unclosed fence
      '\r\n```json\r\n' + JSON.stringify(VERDICT) + '\r\n```\r\n', // not the exact LF fence
      JSON.stringify({ baseline: VERDICT.baseline, summary: 's' }), // no decision
      JSON.stringify({ decision: '  ', baseline: VERDICT.baseline, summary: 's' }), // blank decision
      JSON.stringify({ decision: 'APPROVE', summary: 's' }), // no baseline
      JSON.stringify({ decision: 'APPROVE', baseline: ' ', summary: 's' }), // blank baseline
      JSON.stringify({ decision: 'APPROVE', baseline: VERDICT.baseline }), // no summary
      JSON.stringify({ decision: 'APPROVE', baseline: VERDICT.baseline, summary: '  ' }), // blank summary
      JSON.stringify({ decision: 'APPROVE', baseline: VERDICT.baseline, summary: 's', decisionBrief: 7 }), // brief mistype
      JSON.stringify([VERDICT]), // non-object payload
    ]
    for (const raw of fallbacks) expect(parseReviewReport(raw)).toBeNull()
  })
})
