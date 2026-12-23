import type { ApprovalContext, ApprovalFileChange, ApprovalStats, PR } from '../api/types'
import { safePRUrl } from '../lib/url'

// ApprovalEvidence is the detailed Web Console view of the Server's single
// authoritative approval context. React renders every field as text, never
// HTML, so paths and reviewer prose cannot inject markup. Older persisted
// items may omit approval or stats; each missing field degrades to a clear
// placeholder without blocking the approve action.

function stringValue(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

function statsAvailable(stats: ApprovalStats | undefined | null): stats is ApprovalStats {
  return (
    !!stats &&
    typeof stats === 'object' &&
    [stats.files, stats.additions, stats.deletions].every((n) => Number.isSafeInteger(n) && n >= 0)
  )
}

function measuredZero(stats?: ApprovalStats | null): boolean {
  return statsAvailable(stats) && stats.files === 0 && stats.additions === 0 && stats.deletions === 0
}

export function approvalStatsText(stats?: ApprovalStats | null): string {
  return statsAvailable(stats)
    ? `${stats.files} 个文件，+${stats.additions} / −${stats.deletions}`
    : '暂不可用'
}

function ciStatusText(status: unknown): string {
  const value = stringValue(status)
  if (!value) return '暂不可用'
  return value === 'passed' ? '通过' : value
}

function fileChanges(approval?: ApprovalContext): ApprovalFileChange[] | null {
  const raw = approval?.files
  if (!Array.isArray(raw)) return null
  const valid = raw.every(
    (f) =>
      !!f && typeof f === 'object' && typeof f.path === 'string' &&
      [f.additions, f.deletions].every((n) => Number.isSafeInteger(n) && n >= 0),
  )
  return valid ? raw : null
}

export function fileChangeText(change: ApprovalFileChange): string {
  return change.binary ? `${change.path}（二进制文件，不计行数）` : `${change.path} +${change.additions} / −${change.deletions}`
}

function pathList(approval?: ApprovalContext): string[] {
  const raw = approval?.protected_paths
  if (!Array.isArray(raw)) return []
  return raw.map((path) => (typeof path === 'string' ? path : String(path ?? '')))
}

// onOpenReview exposes the collaboration review record entry; absent when
// the host view has no separate review tab to switch to.
export default function ApprovalEvidence({
  approval, pr, onOpenReview,
}: { approval?: ApprovalContext; pr?: PR; onOpenReview?: () => void }) {
  const reason = stringValue(approval?.reason) || '审批依据暂不可用'
  const source = stringValue(approval?.source) || '暂不可用'
  const reapproval = stringValue(approval?.reapproval_reason)
  const delivery = stringValue(approval?.delivery_summary) || '暂不可用'
  const review = stringValue(approval?.review_summary) || '暂不可用'
  const statsText = approvalStatsText(approval?.stats)
  const ciText = ciStatusText(approval?.ci_status)
  const paths = pathList(approval)
  const changes = fileChanges(approval)
  const prUrl = safePRUrl(pr)
  const label = `受保护路径（${paths.length} 个）`
  // Candidate binding: the facts above describe this exact head/base pair.
  // Legacy records omit it; the fresh ones let the operator verify that the
  // evidence belongs to the candidate they are about to approve.
  const head = stringValue(approval?.head)
  const base = stringValue(approval?.base)
  const hasRecord = !!approval && typeof approval === 'object'
  const detailCause = stringValue(approval?.detail_unavailable)
  // Go omits an empty Files slice. With all-zero stats, no failure reason and
  // a present record, that omission is a real measured zero-file candidate,
  // not missing detail.
  const knownChanges = changes ?? (
    !detailCause && hasRecord && measuredZero(approval?.stats) ? [] : null
  )

  return (
    <section
      data-testid="approval-evidence"
      aria-label="审批依据"
      className="mt-3 rounded-lg bg-surface p-3 text-sm [overflow-wrap:anywhere]"
    >
      <h3 className="text-sm font-semibold">审批依据</h3>
      <p className="mt-2 whitespace-pre-wrap">{`审批原因：${reason}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`候选来源：${source}`}</p>
      {head && <p className="mt-1">依据对应候选：<code className="rounded bg-surface px-1">{head.slice(0, 12)}{base && `（基线 SHA ${base.slice(0, 12)}）`}</code></p>}
      {reapproval && <p className="mt-1 whitespace-pre-wrap">{`再次审批原因：${reapproval}`}</p>}
      {paths.length > 0 && (
        <div className="mt-2">
          <h4 className="font-medium">{label}</h4>
          <ul tabIndex={0} aria-label={label} className="mt-1 max-h-56 list-disc overflow-auto pl-5 text-xs">
            {paths.map((path, i) => (
              <li key={i} className="whitespace-pre-wrap [overflow-wrap:anywhere]">
                {path}
              </li>
            ))}
          </ul>
        </div>
      )}
      <p className="mt-1">{`改动统计：${statsText}`}</p>
      {knownChanges !== null ? (
        <div className="mt-2">
          <h4 className="font-medium">{`当前候选逐文件变更（${knownChanges.length} 个文件）`}</h4>
          <ul tabIndex={0} aria-label="当前候选逐文件变更" className="mt-1 max-h-56 list-disc overflow-auto pl-5 text-xs">
            {knownChanges.map((change, i) => (
              <li key={i} className="whitespace-pre-wrap [overflow-wrap:anywhere]">{fileChangeText(change)}</li>
            ))}
          </ul>
        </div>
      ) : (
        // Failure path: without per-file detail, say why and keep the
        // summary stats and any usable PR link above.
        <p className="mt-1" data-testid="files-unavailable">
          {detailCause
            ? `逐文件变更：暂不可用（${detailCause}）`
            : hasRecord
              ? '逐文件变更：该记录未提供文件明细'
              : '逐文件变更：暂不可用'}
        </p>
      )}
      <p className="mt-1 whitespace-pre-wrap">{`交付摘要：${delivery}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`Reviewer 审查结论：${review}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`托管 CI：${ciText}`}</p>
      {prUrl ? (
        <p className="mt-2">
          <a href={prUrl} target="_blank" rel="noopener noreferrer" className="text-accent underline">
            查看候选 PR
          </a>
          {onOpenReview && (
            <button type="button" onClick={onOpenReview} className="ml-3 text-accent underline">
              查看审查记录
            </button>
          )}
        </p>
      ) : (
        <p className="mt-2">PR 链接：暂不可用{onOpenReview && <>　<button type="button" onClick={onOpenReview} className="text-accent underline">查看审查记录</button></>}</p>
      )}
    </section>
  )
}
