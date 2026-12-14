import { describe, expect, it } from 'vitest'
import {
  readAttentionRefs,
  readBranchMarker,
  readBranchName,
  readDeliveryHistory,
  readExternalWait,
  readPartialDelivery,
  readTaskBranches,
} from './wire-fields'

describe('readBranchName', () => {
  it('accepts short refs and rejects globs, option-like, ref-like and dotted names', () => {
    for (const valid of ['main', 'release/v2', 'clickvibe/issue-270', 'a/b/c']) {
      expect(readBranchName(valid)).toBe(valid)
    }
    for (const invalid of [
      '',
      'release/*',
      'release/**',
      '-branch',
      'refs/heads/main',
      'bad..name',
      'name.lock',
      'has space',
      'release/@{x',
    ]) {
      expect(readBranchName(invalid)).toBeUndefined()
    }
    expect(readBranchName(42)).toBeUndefined()
    expect(readBranchName(null)).toBeUndefined()
  })
})

describe('readTaskBranches', () => {
  it('carries a valid snapshot default and degrades safely on invalid, empty or missing projections', () => {
    for (const [value, expected] of [
      ['release/v2', 'release/v2'],
      ['main', 'main'],
      ['', undefined],
      ['release/*', undefined],
      ['refs/heads/release', undefined],
      [42, undefined],
      [null, undefined],
      [undefined, undefined],
    ] as const) {
      expect(readTaskBranches({ default_base_branch: value }).default_base_branch).toBe(expected)
    }
  })

  it('keeps the existing bound-target and declaration behavior while carrying the default', () => {
    expect(
      readTaskBranches({
        branch: 'work/270',
        base_branch: 'release/requested',
        effective_base_branch: 'release/v2',
        default_base_branch: 'main',
      }),
    ).toEqual({
      branch: 'work/270',
      base_branch: 'release/requested',
      effective_base_branch: 'release/v2',
      default_base_branch: 'main',
      base_branch_error: undefined,
    })
    // A diagnostic blanks only the declaration; the default stays readable.
    expect(
      readTaskBranches({
        base_branch: 'release/requested',
        base_branch_error: 'rejected',
        default_base_branch: 'main',
      }),
    ).toEqual({
      branch: undefined,
      base_branch: '',
      effective_base_branch: undefined,
      default_base_branch: 'main',
      base_branch_error: 'rejected',
    })
  })

  it('rejects a declaration that targets the same task (F6)', () => {
    // runner.validateTargetBranch: the source and target must differ. A
    // declaration naming the bound head is locally invalid.
    expect(
      readTaskBranches({
        branch: 'work/270',
        issue_number: 270,
        base_branch: 'work/270',
        default_base_branch: 'release/v2',
      }),
    ).toEqual({
      branch: 'work/270',
      base_branch: '',
      effective_base_branch: undefined,
      default_base_branch: 'release/v2',
      base_branch_error: undefined,
    })
    // The daemon derives the head name from the issue number before the
    // source branch is even persisted: a queued task with an unbound branch
    // still cannot declare its own future head as the target.
    expect(readTaskBranches({ branch: '', issue_number: 274, base_branch: 'clickvibe/issue-274' }).base_branch).toBe('')
    expect(readTaskBranches({ issue_number: 274, base_branch: 'clickvibe/issue-274' }).base_branch).toBe('')
    // Different-task heads, the repo default and other names stay valid.
    for (const base_branch of ['release/requested', 'clickvibe/issue-271', 'integration']) {
      expect(readTaskBranches({ branch: 'work/270', issue_number: 270, base_branch }).base_branch).toBe(base_branch)
    }
    // The bound target is authoritative and never re-checked.
    expect(
      readTaskBranches({
        branch: 'work/270',
        issue_number: 270,
        base_branch: '',
        effective_base_branch: 'clickvibe/issue-270',
      }).effective_base_branch,
    ).toBe('clickvibe/issue-270')
    // Without a genuine issue number only the bound-head comparison applies;
    // the deterministic name cannot be formed.
    expect(readTaskBranches({ branch: 'work/270', base_branch: 'work/270' }).base_branch).toBe('')
    for (const issue_number of [0, -3, 1.5, Number.NaN, '270', null, undefined]) {
      expect(readTaskBranches({ issue_number, base_branch: 'clickvibe/issue-270' }).base_branch).toBe(
        'clickvibe/issue-270',
      )
    }
  })
})

describe('readBranchMarker', () => {
  it('preserves plain branch names and the daemon producer’s full redacted summaries', () => {
    // SummarizeDiagnostic(base_branch): a valid short ref passes unchanged.
    for (const marker of ['main', 'release/v2']) expect(readBranchMarker(marker)).toBe(marker)
    // Credential redaction may only appear on producer output; a full marker
    // stays an acceptable branch marker.
    expect(readBranchMarker('release/[REDACTED]')).toBe('release/[REDACTED]')
    expect(readBranchMarker('[REDACTED]')).toBe('[REDACTED]')
  })

  it('preserves real 240-code-point truncation prefixes of valid branches', () => {
    // The summarizer truncates to exactly 240 code points and appends '...'.
    // Git accepts a branch of 239 a's plus '/b', whose stored marker ends in
    // '/...' — the ellipsis rides a slash and the bare prefix is not itself a
    // valid ref.
    const slashMarker = 'a'.repeat(239) + '/...'
    expect(readBranchMarker(slashMarker)).toBe(slashMarker)
    // The same cutoff can land inside the '[REDACTED]' placeholder itself:
    // a summary of 228 a's + '/rel/[REDACTED]xyz' cuts to '[REDACT', leaving
    // a partial span before the ellipsis.
    const partialMarker = 'a'.repeat(228) + '/rel/[REDACT...'
    expect(partialMarker.length - 3).toBe(240)
    expect(readBranchMarker(partialMarker)).toBe(partialMarker)
    // A mid-segment cutoff completes to a valid short ref directly.
    const midMarker = 'a'.repeat(240) + '...'
    expect(readBranchMarker(midMarker)).toBe(midMarker)
    // A cut right after a whole redaction span keeps the full placeholder:
    // each '[REDACTED]' counts toward the original 240 code points.
    const spanMarker = 'a'.repeat(229) + '/[REDACTED]...'
    expect(readBranchMarker(spanMarker)).toBe(spanMarker)
    // Non-BMP characters count as one code point each, not two UTF-16 units.
    const astralMarker = 'a'.repeat(239) + '𝕏...'
    expect([...astralMarker.slice(0, -3)].length).toBe(240)
    expect(astralMarker.length - 3).toBe(241)
    expect(readBranchMarker(astralMarker)).toBe(astralMarker)
    expect(readAttentionRefs({ protected_branch: slashMarker, pause_cause_v2: 'kept' })).toEqual({
      protected_branch: slashMarker,
      pause_cause_v2: 'kept',
    })
  })

  it('rejects glob rules and other non-producer values as branch markers', () => {
    for (const invalid of ['release/*', 'release/**', '*', 'release/[REDACTED]*', 'release/*...', '', ' release/v2']) {
      expect(readBranchMarker(invalid)).toBeUndefined()
    }
    // Malformed full markers stay rejected even with a truncation ellipsis.
    for (const invalid of ['release/**...', 'release/[BROKEN]...', 'release/v2.']) {
      expect(readBranchMarker(invalid)).toBeUndefined()
    }
    expect(readBranchMarker(['integration'])).toBeUndefined()
    expect(readBranchMarker({ target: 'release/v2' })).toBeUndefined()
    expect(readBranchMarker(undefined)).toBeUndefined()
  })

  it('rejects implausibly short, overlong and miscounted truncation markers (F7)', () => {
    // A producer truncation always carries exactly 240 code points before
    // the '...' suffix — anything shorter never came from the summarizer.
    for (const invalid of ['release/v2...', '...', 'a'.repeat(238) + '𝕏...']) {
      expect(readBranchMarker(invalid)).toBeUndefined()
    }
    // The 'a'-astral cut has 240 UTF-16 units but only 239 code points.
    expect(('a'.repeat(238) + '𝕏...').length - 3).toBe(240)
    // Overlength cuts are not producer output either.
    expect(readBranchMarker('a'.repeat(241) + '...')).toBeUndefined()
    // A producer-sized cut still has to complete to a short ref.
    expect(readBranchMarker('a'.repeat(240) + '*...')).toBeUndefined()
  })
})

describe('readAttentionRefs', () => {
  it('keeps unrelated refs and valid protection evidence', () => {
    expect(
      readAttentionRefs({
        protected_branch: 'release/[REDACTED]',
        pause_cause_v2: 'target branch protected',
        protected_paths_v1: '["infra/deploy.yml"]',
      }),
    ).toEqual({
      protected_branch: 'release/[REDACTED]',
      pause_cause_v2: 'target branch protected',
      protected_paths_v1: '["infra/deploy.yml"]',
    })
    expect(readAttentionRefs({ protected_branch: 'release/v2' })).toEqual({ protected_branch: 'release/v2' })
  })

  it('drops glob rules as branch markers without losing the rest of the record', () => {
    expect(readAttentionRefs({ protected_branch: 'release/*', pause_cause_v2: 'kept' })).toEqual({
      pause_cause_v2: 'kept',
    })
    expect(readAttentionRefs({ protected_branch: ['integration'] })).toEqual({})
    expect(readAttentionRefs({ protected_branch: { target: 'release/v2' } })).toEqual({})
    expect(readAttentionRefs({ protected_branch: '' })).toEqual({})
  })

  it('returns an empty record for non-object payloads', () => {
    for (const invalid of [null, 'refs', ['protected_branch'], 42, undefined]) {
      expect(readAttentionRefs(invalid)).toEqual({})
    }
  })
})

describe('readExternalWait', () => {
  const WAIT = {
    phase: 'review',
    class: 'retryable',
    reason: 'review wait: transient reviewer outage',
    attempts: 2,
    first_failed_at: '2026-02-10T09:00:00Z',
    next_attempt_at: '2026-02-10T09:05:00Z',
  }

  it('accepts the exact producer shape with all six fields', () => {
    expect(readExternalWait(WAIT)).toEqual(WAIT)
    // attempts 0 (never failed yet) and an empty redacted cause stay valid:
    // they are real observations, not absent fields.
    expect(readExternalWait({ ...WAIT, attempts: 0, reason: '' })).toEqual({ ...WAIT, attempts: 0, reason: '' })
  })

  it('treats an absent overlay as absent', () => {
    expect(readExternalWait(undefined)).toBeUndefined()
  })

  it('drops malformed overlays so the task renders as plain queued', () => {
    const invalid = [
      null,
      42,
      'review',
      ['review'],
      {},
      // Every field must be present and typed: a missing or wrongly typed
      // producer field is not from that producer.
      { ...WAIT, phase: undefined },
      { ...WAIT, phase: '' },
      { ...WAIT, class: '' },
      { ...WAIT, class: 3 },
      { ...WAIT, reason: null },
      { ...WAIT, attempts: 1.5 },
      { ...WAIT, attempts: -1 },
      { ...WAIT, attempts: Number.MAX_SAFE_INTEGER + 1 },
      { ...WAIT, attempts: '2' },
      { ...WAIT, first_failed_at: '' },
      { ...WAIT, next_attempt_at: undefined },
      { ...WAIT, next_attempt_at: 42 },
      // Extra unknown fields ride along with a valid shape...
      { ...WAIT, future_field: true },
    ]
    expect(readExternalWait(invalid.at(-1))).toEqual(WAIT)
    for (const value of invalid.slice(0, -1)) {
      expect(readExternalWait(value)).toBeUndefined()
    }
  })
})

describe('readPartialDelivery (issue #478)', () => {
  const PARTIAL = {
    turn_id: 12,
    deferred: ['真实机构验收'],
    remaining: '- [ ] 真实第二家机构全链路端到端验收\n- [ ] 礼玥实际环境核心流程回归',
  }

  it('accepts the producer shape and keeps absent optional fields absent', () => {
    expect(readPartialDelivery(PARTIAL)).toEqual(PARTIAL)
    // deferred may be absent or empty; remaining is absent until the first
    // delivery. An empty remaining string is not an absent field on the wire,
    // but it carries nothing to display, so it degrades to absent.
    expect(readPartialDelivery({ turn_id: 3 })).toEqual({ turn_id: 3, deferred: undefined, remaining: undefined })
    expect(readPartialDelivery({ turn_id: 3, deferred: [] })).toEqual({
      turn_id: 3,
      deferred: [],
      remaining: undefined,
    })
    expect(readPartialDelivery({ ...PARTIAL, remaining: '' })).toEqual({ ...PARTIAL, remaining: undefined })
    // Extra unknown fields ride along with a valid shape.
    expect(readPartialDelivery({ ...PARTIAL, future_field: true })).toEqual(PARTIAL)
  })

  it('treats an absent record as absent', () => {
    expect(readPartialDelivery(undefined)).toBeUndefined()
  })

  it('drops malformed records so the task renders as the ordinary delivery', () => {
    const invalid = [
      null,
      12,
      'partial',
      ['partial'],
      {},
      { turn_id: '12' },
      { turn_id: 0 },
      { turn_id: -1 },
      { turn_id: 1.5 },
      { turn_id: Number.MAX_SAFE_INTEGER + 1 },
      { ...PARTIAL, deferred: '真实机构验收' },
      { ...PARTIAL, deferred: [42] },
      { ...PARTIAL, deferred: [''] },
      { ...PARTIAL, remaining: 42 },
      { ...PARTIAL, turn_id: undefined },
    ]
    for (const value of invalid) {
      expect(readPartialDelivery(value)).toBeUndefined()
    }
  })
})

describe('readDeliveryHistory (issue #478 second half)', () => {
  const ROUND1 = {
    round: 1,
    pr_number: 279,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/279',
    remaining: '- [ ] 真实第二家机构全链路端到端验收',
    deferred: ['真实机构验收'],
    merged_at: '2026-02-10T08:00:00Z',
  }
  const ROUND2 = {
    round: 2,
    pr_number: 301,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/301',
    remaining: '',
    deferred: [],
    merged_at: '2026-12-01T09:30:00Z',
  }

  it('accepts a well-formed array of finished rounds and keeps absent optional fields absent', () => {
    expect(readDeliveryHistory([ROUND1, ROUND2])).toEqual([ROUND1, { ...ROUND2, remaining: undefined }])
    // Extra unknown fields ride along with a valid shape.
    expect(readDeliveryHistory([{ ...ROUND1, future_field: true }])).toEqual([ROUND1])
    // The merge instant is an RFC 3339 date-time as the daemon writes it:
    // nanosecond precision and a zone offset are both fine.
    const fractional = '2026-12-01T09:30:00.123456789+08:00'
    expect(readDeliveryHistory([{ ...ROUND2, merged_at: fractional }])).toEqual([
      { ...ROUND2, merged_at: fractional, remaining: undefined },
    ])
    expect(readDeliveryHistory([{ ...ROUND2, merged_at: '0001-01-01T00:00:00Z' }])).toBeDefined()
  })

  it('treats an absent or empty history as absent', () => {
    for (const value of [undefined, null, []]) {
      expect(readDeliveryHistory(value)).toBeUndefined()
    }
  })

  // Every malformed round sits inside an array on purpose: a bare object is
  // "not a history" before any round is looked at, and would prove nothing
  // about the per-round checks.
  it('drops the whole array when one entry is malformed so history never renders half-truths', () => {
    const invalid = [
      42,
      'history',
      {},
      [ROUND1, 'not-a-round'],
      [ROUND1, null],
      [ROUND1, 42],
      [ROUND1, [ROUND2]],
      [ROUND1, { ...ROUND2, round: 0 }],
      [ROUND1, { ...ROUND2, round: -2 }],
      [ROUND1, { ...ROUND2, round: 1.5 }],
      [ROUND1, { ...ROUND2, round: Number.MAX_SAFE_INTEGER + 1 }],
      [ROUND1, { ...ROUND2, pr_number: '301' }],
      [ROUND1, { ...ROUND2, pr_number: 0 }],
      [ROUND1, { ...ROUND2, pr_number: 2.5 }],
      [ROUND1, { ...ROUND2, pr_url: '' }],
      [ROUND1, { ...ROUND2, pr_url: 42 }],
      [ROUND1, { ...ROUND2, pr_url: undefined }],
      [ROUND1, { ...ROUND2, merged_at: '' }],
      [ROUND1, { ...ROUND2, merged_at: 1701412300000 }],
      [ROUND1, { ...ROUND2, merged_at: undefined }],
      [ROUND1, { ...ROUND2, merged_at: 'yesterday' }],
      [ROUND1, { ...ROUND2, merged_at: '2026-12-01 09:30:00' }],
      [ROUND1, { ...ROUND2, merged_at: '2026-12-01' }],
      [ROUND1, { ...ROUND2, remaining: 42 }],
      [ROUND1, { ...ROUND2, deferred: '真实机构验收' }],
      [ROUND1, { ...ROUND2, deferred: null }],
      [ROUND1, { ...ROUND2, deferred: [''] }],
      [ROUND1, { ...ROUND2, deferred: [42] }],
      [ROUND1, { ...ROUND2, deferred: ['真实机构验收', null] }],
    ]
    for (const value of invalid) {
      expect(readDeliveryHistory(value)).toBeUndefined()
    }
    // A malformed round anywhere drops the well-formed rounds around it.
    expect(readDeliveryHistory([ROUND1, { ...ROUND2, round: 0 }, { ...ROUND1, round: 3 }])).toBeUndefined()
  })

  it('keeps an empty deferred list and an absent one apart', () => {
    expect(readDeliveryHistory([{ ...ROUND2, deferred: [] }])).toEqual([
      { ...ROUND2, deferred: [], remaining: undefined },
    ])
    expect(readDeliveryHistory([{ ...ROUND2, deferred: undefined }])).toEqual([
      { ...ROUND2, deferred: undefined, remaining: undefined },
    ])
  })
})
