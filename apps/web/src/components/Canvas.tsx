import type { ConvView, Item } from '../api/types'
import type { ApprovalProps } from './ApproveButton'
import type { OpsLocateTarget } from './ops/contracts'
import { dependencyRefs, itemStatusLabel, stallLine, waitingRefs } from './ops/overviewModel'
import { knownName, MEMBER_STATE_NAMES, ROLE_NAMES } from './ops/runtimeModel'
import { safeHttpUrl, safePRUrl } from '../lib/url'
import { chatIssueStatus, currentQuestion } from './chatIssueState'
import { conversationIssueRecords } from './conversationGroups'
import TeamRail from './team/TeamRail'
import type { TeamDetailData, TeamMemberKey } from './team/contracts'

export interface CanvasTeamProps {
  data?: TeamDetailData | null
  loading?: boolean
  error?: string | null
  onRetry?: () => void
  onOpenTeam?: () => void
  onSelectMember?: (member: TeamMemberKey) => void
}

interface Props extends ApprovalProps {
  conv: ConvView
  item?: Item
  onLocate?: (target: OpsLocateTarget) => void
  /** Issue #841: team detail read shared with the standalone team dialog. */
  team?: CanvasTeamProps
  /** #953: open the standalone ticket detail for this bound issue. */
  onOpenDetail?: () => void
  /** #1145: false on a requirements conversation — the rail keeps the
   *  requirements summary plus read-only ticket records, never the
   *  issue execution canvas. True on the standalone ticket work page. */
  standalone?: boolean
  /** #1145: jump to the exact (project, issue) standalone ticket work page. */
  onOpenIssue?: (project: string, issue: string) => void
}

export default function Canvas(props: Props) {
  return (
    <aside aria-label="进展与详情" className="min-h-0 overflow-y-auto border-l border-line px-4 py-3">
      <CanvasBody {...props} />
    </aside>
  )
}

function CanvasBody({ conv, item, onLocate, team, onOpenDetail, standalone, onOpenIssue }: Props) {
  // #1145: a requirements conversation never mounts the issue execution
  // canvas — it keeps the requirements summary and, when the conversation
  // has produced or reused tickets, their read-only records with direct
  // jumps to the exact (project, issue) standalone ticket work page.
  if (!standalone || !conv.issue_id) {
    const draft = conv.drafts[conv.drafts.length - 1]
    const records = conversationIssueRecords(conv)
    return (
      <div className="space-y-3 text-sm" data-testid="canvas-discussing">
        <h2 className="text-base font-semibold">需求摘要</h2>
        {draft ? (
          <>
            <p>
              <span className="text-inkMuted">目标：</span>
              {draft.title}
            </p>
            <details>
              <summary className="cursor-pointer text-inkMuted">完整契约正文</summary>
              <pre className="mt-1 whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">{draft.body}</pre>
            </details>
          </>
        ) : (
          <p className="text-inkMuted">助手正在与你确认需求，草稿生成后会在这里展示目标与范围。</p>
        )}
        {records.length > 0 && (
          <section aria-label="已产出工单记录" data-testid="canvas-issue-records">
            <h2 className="font-semibold">已产出工单</h2>
            <ul className="mt-2 space-y-1 text-accent">
              {records.map((record) => (
                <li key={record.id}>
                  <button
                    type="button"
                    data-testid="canvas-issue-record"
                    onClick={() => onOpenIssue?.(conv.project, record.id)}
                    className="underline"
                    aria-label={`打开工单 #${record.id} 的独立工单页`}
                  >
                    #{record.id}
                  </button>
                </li>
              ))}
            </ul>
          </section>
        )}
      </div>
    )
  }

  const progress = item?.progress
  // #843: a terminal history outcome never offers 批准交付 — even when the
  // legacy status field still reads approval. 已交付 requires the
  // evidence-backed delivered outcome; a bare closed status (outcome absent
  // or closed/cancelled) never reads as delivered — the progress card keeps
  // showing the determinable state.
  const approving = !!item && item.status === 'approval' && !item.outcome
  const delivered = item?.outcome === 'delivered'
  const unclassifiedWait = item?.status === 'needs_input' && !currentQuestion(item)
  const pulse = unclassifiedWait ? item.result?.detail || item.detail : progress?.pulse || (item && stallLine(item))
  const members = Array.isArray(progress?.members) ? progress.members.filter((member) => member && member.id) : []
  const dependencies = item ? dependencyRefs(item) : []
  const waiting = item ? waitingRefs(item) : []
  const prUrl = safePRUrl(item?.pr) ?? safeHttpUrl(progress?.pr_url)
  const issueUrl = safeHttpUrl(item?.issue.url) ?? safeHttpUrl(progress?.issue_url)
  const locate = { project: conv.project, issue: conv.issue_id }
  return (
    <div className="space-y-3 text-sm" data-testid="canvas-issue">
      <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="canvas-progress">
        <h2 className="text-base font-semibold">业务进展</h2>
        <p className="mt-1 font-medium">{unclassifiedWait ? chatIssueStatus(item) : progress?.stage || (item ? chatIssueStatus(item) : '进展暂不可用')}</p>
        {progress?.needs_action && <p className="text-xs text-danger">需要你操作</p>}
        {pulse && <p className="mt-1 text-inkMuted">{pulse}</p>}
        {progress?.active_at && <p className="mt-1 text-xs text-inkMuted">最近活跃于 {progress.active_at}</p>}
      </section>
      {(approving || delivered) && item && (
        <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="canvas-delivery">
          <h2 className="text-base font-semibold">{delivered ? '已交付' : '交付与审查'}</h2>
          <p className="mt-1 text-inkMuted">Issue #{item.issue.id} · {itemStatusLabel(item)}</p>
          {item?.pr?.head && (
            <p className="mt-1">
              候选 head：<code className="rounded bg-surface px-1">{item.pr.head.slice(0, 12)}</code>
            </p>
          )}
          {/* Read-only summary: the single approve entry lives in the
              execution timeline (DeliveryApprovalCard in ChatTimeline). */}
        </div>
      )}
      {team ? (
        <>
          {members.length > 0 && !hasDetailedTeam(team.data) && (
            <LegacyTeamSummary members={members} />
          )}
          <TeamRail
            project={conv.project}
            issue={conv.issue_id}
            data={team.data}
            loading={team.loading}
            error={team.error}
            onRetry={team.onRetry}
            onOpenTeam={team.onOpenTeam ?? (() => {})}
            onSelectMember={team.onSelectMember}
            onLocate={onLocate}
          />
        </>
      ) : (
        <LegacyTeamSummary members={members} />
      )}
      {dependencies.length > 0 && (
        <details>
          <summary className="cursor-pointer font-semibold">依赖</summary>
          <ul className="mt-2 space-y-1">
            {dependencies.map((ref) => (
              <li key={ref}>
                <span>{ref.startsWith(conv.project + '#') ? ref.slice(conv.project.length) : ref}</span>
                {waiting.includes(ref) && <span className="ml-2 text-xs text-inkMuted">等待中</span>}
              </li>
            ))}
          </ul>
        </details>
      )}
      {(issueUrl || prUrl || onLocate) && (
        <section className="space-y-2">
          <h2 className="font-semibold">相关记录</h2>
          <ul className="space-y-1.5 text-accent">
            {issueUrl && <li><a href={issueUrl} target="_blank" rel="noopener noreferrer" className="underline">查看 GitHub Issue</a></li>}
            {prUrl && <li><a href={prUrl} target="_blank" rel="noopener noreferrer" className="underline">查看 PR</a></li>}
            {onOpenDetail && conv.issue_id && (
              <li>
                <button type="button" onClick={onOpenDetail} className="underline" data-testid="canvas-open-detail">工单详情</button>
              </li>
            )}
            {onLocate && (
              <>
                <li><button type="button" onClick={() => onLocate({ view: 'logs', locate })} className="underline">执行日志</button></li>
                <li><button type="button" onClick={() => onLocate({ view: 'usage', locate })} className="underline">模型用量</button></li>
              </>
            )}
          </ul>
        </section>
      )}
    </div>
  )
}

function hasDetailedTeam(data?: TeamDetailData | null): boolean {
  if (!data) return false
  if (Array.isArray(data.groups) && data.groups.some((group) => (group.members?.length ?? 0) > 0)) return true
  return (data.snapshot?.members?.length ?? 0) > 0
}

type LegacyMember = NonNullable<NonNullable<Item['progress']>['members']>[number]

function LegacyTeamSummary({ members }: { members: LegacyMember[] }) {
  return (
    <section className="border-b border-line pb-3">
      <h2 className="font-semibold">团队</h2>
      {members.length ? (
        <ul className="mt-2 space-y-2">
          {members.map((member, index) => (
            <li key={member.id + ':' + index}>
              <p>{knownName(ROLE_NAMES, member.role) || '成员'} <span className="text-inkMuted">{member.id}</span></p>
              <p className="text-xs text-inkMuted">
                {knownName(MEMBER_STATE_NAMES, member.state) || '状态未记录'}{member.activity && ' · ' + member.activity}
              </p>
            </li>
          ))}
        </ul>
      ) : (
        <p className="mt-1 text-inkMuted">暂无团队成员记录</p>
      )}
    </section>
  )
}
