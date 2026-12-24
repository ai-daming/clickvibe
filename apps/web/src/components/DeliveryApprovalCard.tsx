import { useLayoutEffect, useRef, useState } from 'react'
import type { Item } from '../api/types'
import type { ApprovalProps } from './ApproveButton'
import ApproveButton from './ApproveButton'
import ApprovalEvidence from './ApprovalEvidence'
import { chatIssueStatus, itemWaitId } from './chatIssueState'
import { safePRUrl } from '../lib/url'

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
  // Full target branch name from the project's status (PR.base is a baseline SHA).
  targetBranch?: string
  onOpenReview?: () => void
  // #847: entry to the project's rules/config page; the host records the
  // return-to-issue target, so the page can lead back here.
  onOpenProjectRules?: () => void
}

interface ApprovalCandidate {
  project: string
  issue: string
  head: string
  base: string
}

export default function DeliveryApprovalCard({ item, targetBranch, onOpenReview, onOpenProjectRules, ...approval }: Props) {
  // #843: a legacy approval status carrying a terminal outcome is history —
  // it must never offer 批准交付, matching the canvas gating.
  const approving = item.status === 'approval' && !item.outcome
  const head = typeof item.pr?.head === 'string' ? item.pr.head : ''
  const base = typeof item.pr?.base === 'string' ? item.pr.base : ''
  const branch = typeof targetBranch === 'string' ? targetBranch.trim() : ''
  const evidence = item.approval
  const evidenceHead = typeof evidence?.head === 'string' ? evidence.head : ''
  const evidenceBase = typeof evidence?.base === 'string' ? evidence.base : ''
  // Candidate binding: facts measured for another head or baseline never
  // apply to the candidate on screen. Prompt a re-read and keep the old
  // evidence isolated instead of presenting it as the current basis.
  const headMismatch = !!evidenceHead && evidenceHead !== head
  const baseMismatch = !!evidenceBase && evidenceBase !== base
  const staleEvidence = approving && (headMismatch || baseMismatch)
  const prUrl = safePRUrl(item.pr)
  const shortText = (value: string) => value.slice(0, 12)
  const short = (value: string) => <code className="rounded bg-surface px-1">{shortText(value)}</code>

  // Remember the candidate the operator already saw for this issue. A poll
  // that moves approval from A to B — even when only the baseline changed and
  // B's evidence matches B — must prompt a re-read and fold the new details.
  // The project and issue are part of the key so another project's same
  // issue number starts fresh.
  const [changedFrom, setChangedFrom] = useState<ApprovalCandidate | null>(null)
  const lastApprovalCandidate = useRef<ApprovalCandidate | null>(null)
  useLayoutEffect(() => {
    if (!approving) {
      setChangedFrom(null)
      return
    }
    const current = { project: item.project, issue: item.issue.id, head, base }
    const previous = lastApprovalCandidate.current
    if (!previous || previous.project !== current.project || previous.issue !== current.issue) {
      lastApprovalCandidate.current = current
      setChangedFrom(null)
      return
    }
    if (previous.head !== current.head || previous.base !== current.base) {
      lastApprovalCandidate.current = current
      setChangedFrom(previous)
    }
  }, [approving, item.project, item.issue.id, head, base])
  const candidateSwitch = approving ? changedFrom : null
  const showCandidateChanged = !!candidateSwitch || staleEvidence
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
      <p className="text-inkMuted">
        项目 {item.project} · Issue #{item.issue.id} ·{' '}
        <span data-testid="delivery-target-branch" className="[overflow-wrap:anywhere]">目标分支 {branch || '暂不可用'}</span>
      </p>
      {head && (
        <p>候选 head：{short(head)}</p>
      )}
      {showCandidateChanged && (
        <p
          role={staleEvidence ? 'alert' : 'status'}
          data-testid="candidate-changed"
          className="whitespace-pre-wrap text-danger [overflow-wrap:anywhere]"
        >
          {candidateSwitch && staleEvidence
            ? `审批候选已更新：旧候选 ${shortText(candidateSwitch.head || '未记录')} / 基线 ${shortText(candidateSwitch.base || '未记录')} → 当前候选 ${shortText(head || '未记录')} / 基线 ${shortText(base || '未记录')}。当前审批依据对应旧候选：候选 ${shortText(evidenceHead || '未记录')} / 基线 ${shortText(evidenceBase || '未记录')}，与当前候选不一致。旧依据不适用于当前候选，请刷新后重新核对；当前候选的旧依据已隔离。`
            : candidateSwitch
              ? `审批候选已更新：旧候选 ${shortText(candidateSwitch.head || '未记录')} / 基线 ${shortText(candidateSwitch.base || '未记录')} → 当前候选 ${shortText(head || '未记录')} / 基线 ${shortText(base || '未记录')}。旧依据不适用于当前候选，请重新核对当前候选的审批依据后再批准。`
              : `审批依据对应旧候选：候选 ${shortText(evidenceHead || '未记录')} / 基线 ${shortText(evidenceBase || '未记录')}，与当前候选 ${shortText(head || '未记录')} / 基线 ${shortText(base || '未记录')} 不一致。旧依据不适用于当前候选，请刷新后重新核对；当前候选的旧依据已隔离。`}
        </p>
      )}
      {approving && (
        <p className="whitespace-pre-wrap [overflow-wrap:anywhere]">
          待人工批准原因：{staleEvidence
            ? '暂不可用（审批依据对应旧候选，请刷新后重新核对）'
            : typeof evidence?.reason === 'string' && evidence.reason
              ? evidence.reason
              : '项目要求人工批准（审批依据暂不可用）'}
        </p>
      )}
      {approving && head && (
        <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-2">
          {/* Single approve entry: the exact candidate (head and baseline) on screen. */}
          <ApproveButton {...approval} project={item.project} issue={item.issue.id} head={head} base={base || undefined} waitId={itemWaitId(item) || undefined} />
          <span className="text-xs text-inkMuted">
            批准仅对当前候选 {head.slice(0, 10)} 生效；工单留言不会批准交付。
          </span>
          {onOpenProjectRules && (
            <button
              type="button"
              data-testid="open-project-rules"
              className="text-xs text-accent underline"
              onClick={onOpenProjectRules}
            >
              查看项目交付规则与试算
            </button>
          )}
        </div>
      )}
      {approving && (staleEvidence ? (
        <div className="mt-2 space-y-1 rounded-lg bg-surface p-3 text-xs" data-testid="stale-evidence">
          <p>旧候选的审批依据已隔离，未作为当前候选的变更、审查或 CI 依据展示。请刷新后重新核对当前候选。</p>
          {prUrl && (
            <p>
              <a href={prUrl} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                查看当前候选 PR
              </a>
            </p>
          )}
        </div>
      ) : (
        <details key={`${item.project}:${item.issue.id}:${head}:${base}`} className="mt-2">
          <summary className="cursor-pointer text-xs text-accent">展开审批依据（变更统计、逐文件变更、保护路径、审查与 CI）</summary>
          <ApprovalEvidence approval={evidence} pr={item.pr} onOpenReview={onOpenReview} />
        </details>
      ))}
    </section>
  )
}
