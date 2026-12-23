import type { Item } from '../api/types'
import type { ApprovalProps } from './ApproveButton'
import ApproveButton from './ApproveButton'
import ApprovalEvidence from './ApprovalEvidence'
import { chatIssueStatus } from './chatIssueState'

// V4 scenario 13: the delivery approval lives in the execution timeline.
// First screen: project, issue, target branch, candidate, the reason a
// human must approve, and the single 批准交付 entry. Expanding reveals the
// layered evidence (stats, per-file changes, protected paths, review and
// CI facts, PR and review record entries). The same card keeps showing the
// delivery state afterwards — 等待合入 (queued), 已交付 (merged) or 已关闭
// — so approval, queue and merge receipts stay distinguishable.
export function isDeliveryPhase(item?: Item): boolean {
  return !!item && ['approval', 'queue', 'closed'].includes(item.status)
}

interface Props extends ApprovalProps {
  item: Item
  onOpenReview?: () => void
}

export default function DeliveryApprovalCard({ item, onOpenReview, ...approval }: Props) {
  const approving = item.status === 'approval'
  const head = typeof item.pr?.head === 'string' ? item.pr.head : ''
  const base = typeof item.pr?.base === 'string' ? item.pr.base : ''
  const evidence = item.approval
  // Candidate binding: facts measured for another head never apply to the
  // candidate on screen. Prompt a re-read instead of silently reusing them.
  const staleEvidence = !!approving && !!head && !!evidence?.head && evidence.head !== head
  const short = (value: string) => <code className="rounded bg-surface px-1">{value.slice(0, 12)}</code>
  return (
    <section
      data-testid="delivery-approval-card"
      aria-label="交付审批"
      className="space-y-1 rounded-lg border border-line p-3 text-sm"
    >
      <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-1">
        <h3 className="text-sm font-semibold">交付审批</h3>
        <span data-testid="delivery-status" className={approving ? 'font-medium text-accent' : 'text-inkMuted'}>
          {chatIssueStatus(item)}
        </span>
      </div>
      <p className="text-inkMuted">项目 {item.project} · Issue #{item.issue.id}{base && <> · 目标分支 {short(base)}</>}</p>
      {head && (
        <p>候选 head：{short(head)}</p>
      )}
      {staleEvidence && (
        <p role="alert" data-testid="candidate-changed" className="text-danger">
          审批依据对应旧候选 {short(evidence!.head!)}，当前候选已变化。请刷新后重新核对，旧依据不适用于当前候选。
        </p>
      )}
      {approving && (
        <p className="whitespace-pre-wrap [overflow-wrap:anywhere]">
          待人工批准原因：{typeof evidence?.reason === 'string' && evidence.reason ? evidence.reason : '项目要求人工批准（审批依据暂不可用）'}
        </p>
      )}
      {approving && head && (
        <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-2">
          {/* Single approve entry: the exact candidate on screen. */}
          <ApproveButton {...approval} project={item.project} issue={item.issue.id} head={head} />
          <span className="text-xs text-inkMuted">
            批准仅对当前候选 {head.slice(0, 10)} 生效；工单留言不会批准交付。
          </span>
        </div>
      )}
      {approving && (
        <details className="mt-2">
          <summary className="cursor-pointer text-xs text-accent">展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）</summary>
          <ApprovalEvidence approval={evidence} pr={item.pr} onOpenReview={onOpenReview} />
        </details>
      )}
    </section>
  )
}
