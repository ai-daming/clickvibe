const binding = {
  pr_number: 299,
  candidate_sha: 'a'.repeat(40),
  base_sha: 'b'.repeat(40),
  base_branch: 'dev',
  issue_digest: 'c'.repeat(64),
}

const requirements = [
  { kind: 'ci', name: 'console-ci', complete: true },
  { kind: 'manual', name: 'Browser QA', command: 'pnpm test', complete: false, deficit: 'Missing manual evidence' },
]
const evidenceURL = 'https://example.com/browser-report'
export const freeTextDescription = '- Measure startup time and record the result.\n- Attach the measurement report.'
export const measuredCommand = './measure --startup'
export const measurementURL = 'https://example.com/measurement-report'
const freeTextRequirement = {
  kind: 'manual',
  name: 'free-text-verification-2',
  command_from_evidence: true,
  description: freeTextDescription,
  complete: false,
  deficit: 'Requires the actual command and a passing result with an HTTPS artifact',
}

export function createReviewTakeoverFixture({ freeText = false } = {}) {
  let checks = freeText ? [...requirements, freeTextRequirement] : requirements
  let revision = 11
  let state = 'needs_input'
  let audit
  let attempts = 0
  return {
    detail(detail) {
      return {
        ...detail,
        state,
        revision,
        reviewed_base_sha: binding.base_sha,
        runs: detail.runs.filter((run) => run.status !== 'running' && run.status !== 'starting'),
        reviewed_sha: audit?.accepted ? binding.candidate_sha : '',
        effective_base_branch: binding.base_branch,
        human_review: audit,
        attention:
          state === 'needs_input'
            ? {
                ...detail.attention,
                id: revision + 31,
                revision,
                kind: 'review_takeover',
                prompt_text: 'Review interrupted. Reply to Lead or take over.',
                review_takeover: { ...binding, run_id: 20, reason: 'Reviewer process stopped', requirements: checks },
              }
            : null,
      }
    },
    submit(input, idempotencyKey, forceStale) {
      attempts += 1
      if (
        Object.entries(binding).some(([key, value]) => input[key] !== value) ||
        input.revision !== revision ||
        input.attention_id !== revision + 31 ||
        !/^[a-f0-9-]{36}$/i.test(idempotencyKey)
      ) {
        return [400, { error: { code: 'fixture_binding', message: 'Unexpected frozen request binding' } }]
      }
      if (attempts === 1 && forceStale) {
        revision += 1
        return [409, { error: { code: 'review_stale', message: 'Refresh task details and verify the live PR' } }]
      }
      if (forceStale) {
        return [403, { error: { code: 'review_forbidden', message: 'Sign in with an administrator account' } }]
      }
      const { verdict, manual_evidence: evidence = [] } = input
      const expected = [['Browser QA', 'pnpm test', evidenceURL]]
      if (freeText) expected.push([freeTextRequirement.name, measuredCommand, measurementURL])
      const matches = evidence.every((item, index) => {
        const [name, command, evidenceURL] = expected[index] ?? []
        return (
          name !== undefined &&
          item.name === name &&
          item.command === command &&
          item.candidate_sha === binding.candidate_sha &&
          item.result === 'pass' &&
          item.evidence_url === evidenceURL
        )
      })
      const passed = verdict === 'pass' && matches && evidence.length === expected.length
      const allowed = ['pass', 'insufficient_evidence', 'changes_requested']
      const partial = freeText && verdict === 'pass' && matches && evidence.length === 1
      if (!allowed.includes(verdict) || (!passed && !partial && evidence.length > 0)) {
        return [400, { error: { code: 'fixture_verdict', message: 'Unexpected verdict or manual evidence' } }]
      }
      checks = checks.map((check, index) =>
        passed || (partial && index === 1) ? { ...check, complete: true, deficit: undefined } : check,
      )
      audit = {
        ...binding,
        attention_id: input.attention_id,
        revision,
        verdict: verdict === 'pass' && !passed ? 'insufficient_evidence' : verdict,
        requested_verdict: verdict,
        accepted: passed,
        submitter_id: 1,
        manual_evidence: evidence,
        requirements: checks,
      }
      revision += 1
      if (passed || verdict === 'changes_requested') {
        state = 'queued'
      }
      return [200, null]
    },
  }
}
