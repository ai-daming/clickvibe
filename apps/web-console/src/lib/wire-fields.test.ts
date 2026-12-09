import { describe, expect, it } from 'vitest'
import { readAttentionRefs, readBranchMarker, readBranchName, readTaskBranches } from './wire-fields'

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
})

describe('readBranchMarker', () => {
  it('preserves plain branch names and the daemon producer’s redacted summaries', () => {
    // SummarizeDiagnostic(base_branch): a valid short ref passes unchanged.
    for (const marker of ['main', 'release/v2']) expect(readBranchMarker(marker)).toBe(marker)
    // Credential redaction and the summarizer's truncation ellipsis may only
    // appear on producer output; both stay acceptable branch markers.
    expect(readBranchMarker('release/[REDACTED]')).toBe('release/[REDACTED]')
    expect(readBranchMarker('[REDACTED]')).toBe('[REDACTED]')
    expect(readBranchMarker('release/[REDACTED]...')).toBe('release/[REDACTED]...')
  })

  it('preserves real 240-rune truncation prefixes of valid branches', () => {
    // The summarizer truncates at 240 runes and appends '...'. Git accepts a
    // branch of 239 a's plus '/b', whose stored marker ends in '/...' — the
    // ellipsis rides a slash and the bare prefix is not itself a valid ref.
    const slashMarker = 'a'.repeat(239) + '/...'
    expect(readBranchMarker(slashMarker)).toBe(slashMarker)
    // The same cutoff can land inside the '[REDACTED]' placeholder itself,
    // leaving only a partial span before the ellipsis.
    const partialMarker = 'a'.repeat(234) + '/rel/[REDACT...'
    expect(readBranchMarker(partialMarker)).toBe(partialMarker)
    // A mid-segment cutoff completes to a valid short ref directly.
    const midMarker = 'a'.repeat(240) + '...'
    expect(readBranchMarker(midMarker)).toBe(midMarker)
    expect(readAttentionRefs({ protected_branch: slashMarker, pause_cause_v2: 'kept' })).toEqual({
      protected_branch: slashMarker,
      pause_cause_v2: 'kept',
    })
  })

  it('rejects glob rules and other non-producer values as branch markers', () => {
    for (const invalid of ['release/*', 'release/**', '*', 'release/[REDACTED]*', 'release/*...', '', ' release/v2']) {
      expect(readBranchMarker(invalid)).toBeUndefined()
    }
    // Malformed full markers stay rejected even with a truncation ellipsis,
    // and the ellipsis alone is never a marker (a real cutoff keeps 240 runes).
    for (const invalid of ['release/**...', 'release/[BROKEN]...', 'release/v2.', '...']) {
      expect(readBranchMarker(invalid)).toBeUndefined()
    }
    expect(readBranchMarker(['integration'])).toBeUndefined()
    expect(readBranchMarker({ target: 'release/v2' })).toBeUndefined()
    expect(readBranchMarker(undefined)).toBeUndefined()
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
