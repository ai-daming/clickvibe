import type { ApprovalContext, ApprovalStats, PR } from '../api/types'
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

function pathList(approval?: ApprovalContext): string[] {
  const raw = approval?.protected_paths
  if (!Array.isArray(raw)) return []
  return raw.map((path) => (typeof path === 'string' ? path : String(path ?? '')))
}

export default function ApprovalEvidence({ approval, pr }: { approval?: ApprovalContext; pr?: PR }) {
  const reason = stringValue(approval?.reason) || '审批依据暂不可用'
  const source = stringValue(approval?.source) || '暂不可用'
  const reapproval = stringValue(approval?.reapproval_reason)
  const delivery = stringValue(approval?.delivery_summary) || '暂不可用'
  const review = stringValue(approval?.review_summary) || '暂不可用'
  const statsText = approvalStatsText(approval?.stats)
  const ciText = ciStatusText(approval?.ci_status)
  const paths = pathList(approval)
  const prUrl = safePRUrl(pr)
  const label = `受保护路径（${paths.length} 个）`

  return (
    <section
      data-testid="approval-evidence"
      aria-label="审批依据"
      className="mt-3 rounded-lg bg-surface p-3 text-sm [overflow-wrap:anywhere]"
    >
      <h3 className="text-sm font-semibold">审批依据</h3>
      <p className="mt-2 whitespace-pre-wrap">{`审批原因：${reason}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`候选来源：${source}`}</p>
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
      <p className="mt-1 whitespace-pre-wrap">{`交付摘要：${delivery}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`Reviewer 审查结论：${review}`}</p>
      <p className="mt-1 whitespace-pre-wrap">{`托管 CI：${ciText}`}</p>
      {prUrl ? (
        <p className="mt-2">
          <a href={prUrl} target="_blank" rel="noopener noreferrer" className="text-accent underline">
            查看候选 PR
          </a>
        </p>
      ) : (
        <p className="mt-2">PR 链接：暂不可用</p>
      )}
    </section>
  )
}
