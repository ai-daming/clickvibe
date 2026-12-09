import { mergeTaskDetail } from './task-detail-fixture.mjs'

export const EXTERNAL_MERGE_TASK_ID = 'qa-external-merge'

const humanCandidate = 'c'.repeat(40)
const requirement = { kind: 'ci', name: 'console-ci' }

export function externalMergeTaskDetail() {
  return {
    ...mergeTaskDetail(),
    id: EXTERNAL_MERGE_TASK_ID,
    issue_key: 'ai-daming/clickvibe#355',
    issue_number: 355,
    title: 'Fixture: PR merged externally while the task was waiting',
    branch: 'clickvibe/issue-355',
    pr_number: 370,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/370',
    state: 'merged',
    steering: [],
    attention: null,
    run_tree: [],
    reviewed_sha: humanCandidate,
    review_report: JSON.stringify({
      decision: 'APPROVE',
      baseline: 'd'.repeat(40),
      breakerState: 'NORMAL',
      scopeAudit: 'COMPLETE',
      summary: 'Retained reviewer report',
      findings: [],
    }),
    human_review: {
      pr_number: 370,
      candidate_sha: humanCandidate,
      base_sha: 'e'.repeat(40),
      base_branch: 'dev',
      issue_digest: 'f'.repeat(64),
      attention_id: 15,
      revision: 3,
      verdict: 'pass',
      accepted: true,
      submitter_id: 1,
      manual_evidence: [],
      requirements: [{ ...requirement, complete: true }],
    },
    external_merge: {
      source: 'github_external',
      candidate_sha: 'a'.repeat(40),
      merge_commit_sha: 'b'.repeat(40),
      independent_review: 'missing',
      acceptance_evidence: 'missing',
      requirements: [
        {
          ...requirement,
          complete: false,
          deficit: 'requires a successful matching CI job on this candidate',
        },
      ],
    },
  }
}
