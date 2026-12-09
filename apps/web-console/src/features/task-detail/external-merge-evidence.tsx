import { Requirements } from './review-evidence'
import type { ExternalMergeDetail, MergeEvidenceState } from './task-detail-model'

const evidenceLabels: Record<MergeEvidenceState, string> = {
  satisfied: 'Satisfied',
  missing: 'Missing',
  unknown: 'Unknown',
}

export function ExternalMergeEvidence({
  merge,
  reviewedSha,
}: {
  merge: ExternalMergeDetail
  reviewedSha: string | undefined
}) {
  return (
    <section
      className="flex flex-col gap-2 rounded-md border border-border p-3 text-sm"
      aria-label="External merge observed"
      data-testid="external-merge-evidence"
    >
      <h3 className="font-semibold">External merge observed</h3>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-2 gap-y-1 text-xs">
        <dt>Source</dt>
        <dd>GitHub (external)</dd>
        <dt>Merge commit</dt>
        <dd>
          <code className="wrap-anywhere">{merge.merge_commit_sha}</code>
        </dd>
        <dt>Merged candidate</dt>
        <dd>
          <code className="wrap-anywhere">{merge.candidate_sha}</code>
        </dd>
        <dt>Independent review</dt>
        <dd>{evidenceLabels[merge.independent_review]}</dd>
        <dt>Acceptance evidence</dt>
        <dd>{evidenceLabels[merge.acceptance_evidence]}</dd>
        {reviewedSha && (
          <>
            <dt>Recorded reviewed HEAD</dt>
            <dd>
              <code className="wrap-anywhere">{reviewedSha}</code>
              {reviewedSha !== merge.candidate_sha && (
                <span className="text-muted-foreground"> · differs from the merged candidate</span>
              )}
            </dd>
          </>
        )}
      </dl>
      <Requirements items={merge.requirements?.filter((item) => !item.complete) ?? null} />
    </section>
  )
}
