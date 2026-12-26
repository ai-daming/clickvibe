import { ArrowLeft, Users } from 'lucide-react'
import type { Item, Message, TicketRecordRef } from '../api/types'
import { statusText } from '../lib/derive'
import type { OpsLocateTarget } from './ops/contracts'
import CollabView from './CollabView'
import SafeMarkdown from './SafeMarkdown'
import { todoKinds, todoTabLabel } from './todoModel'

// #953: the standalone ticket detail. It reuses the facts and reads the
// workbench already has — the desk item (goal, status, approval, PR
// result), the issue discussion (team questions and comments, read by the
// Workspace) and the collaboration replay (events, review rounds,
// delivery) — and adds no new storage or write path. A question asked from
// here carries a removable specific quote (TicketRecordRef); the chat side
// owns the composer.
export interface TicketQuote {
  ref: TicketRecordRef
  /** Human-readable chip text describing the quoted record. */
  label: string
}

interface Props {
  project: string
  issue: string
  // Current desk facts of this ticket (open list or the displayed
  // detail). Absent when only the collaboration replay knows the ticket.
  item?: Item
  // Issue-side discussion messages (team questions, user comments and
  // server notices) read by the Workspace; null keeps this section in its
  // loading/failed state wording.
  comments?: Message[] | null
  commentsError?: string | null
  onBack?: () => void
  // Ask about a specific record (or, without a locator, the ticket as a
  // whole). The Workspace routes this to the original conversation or a
  // new one, preserving drafts and position.
  onAsk?: (quote: TicketQuote) => void
  onOpenTeam?: (project: string, issue: string) => void
  onLocate?: (target: OpsLocateTarget) => void
}

function shortOid(oid: string | undefined): string {
  return oid && oid.length > 12 ? oid.slice(0, 12) : (oid ?? '')
}

export default function TicketDetail({ project, issue, item, comments, commentsError, onBack, onAsk, onOpenTeam, onLocate }: Props) {
  const title = item?.issue.title
  const todos = item ? todoKinds(item) : []
  const pr = item?.pr
  const approval = item?.approval
  // A quote locator names an existing record only; the PR head qualifies
  // as a progress source only as a full Git OID.
  const headQuote: TicketQuote | null =
    pr?.head && pr.head.length === 40
      ? { ref: { issue_id: issue, commit_oid: pr.head }, label: `候选提交 ${shortOid(pr.head)}` }
      : null
  return (
    <section className="flex min-h-0 min-w-0 flex-1 flex-col overflow-y-auto" data-testid="ticket-detail" aria-label={`工单详情 #${issue}`}>
      <div className="flex flex-wrap items-center gap-2 border-b border-line px-4 py-2">
        <button type="button" className="cv-icon" aria-label="返回对话" onClick={onBack}>
          <ArrowLeft size={16} aria-hidden="true" />
        </button>
        <h2 className="min-w-0 flex-1 truncate text-base font-semibold">
          #{issue}
          {title ? ` ${title}` : ''}
        </h2>
        {item && <span className="cv-badge">{statusText(item.status)}</span>}
        {todos.map((kind) => (
          <span key={kind} className="cv-badge" data-testid="detail-todo">
            {todoTabLabel[kind]}
          </span>
        ))}
        <button
          type="button"
          className="cv-button"
          data-testid="detail-ask"
          onClick={() => onAsk?.({ ref: { issue_id: issue }, label: title ? `#${issue} ${title}` : `#${issue}` })}
        >
          就此提问
        </button>
        {onOpenTeam && (
          <button type="button" className="cv-button" onClick={() => onOpenTeam(project, issue)}>
            <Users size={15} aria-hidden="true" /> 团队
          </button>
        )}
      </div>
      {item && (
        <div className="space-y-3 px-4 py-3 text-sm">
          <section aria-label="目标" data-testid="detail-goal">
            <h3 className="mb-1 text-sm font-semibold">目标</h3>
            {item.issue.body?.trim() ? <SafeMarkdown text={item.issue.body} /> : <p className="text-inkMuted">正文未随工单返回。</p>}
          </section>
          <section aria-label="审批与结果" data-testid="detail-result">
            <h3 className="mb-1 text-sm font-semibold">审批与 PR 结果</h3>
            {approval?.reason && <p>审批原因：{approval.reason}</p>}
            {approval?.delivery_summary && <p className="text-inkMuted">{approval.delivery_summary}</p>}
            {approval?.ci_status && <p className="text-inkMuted">CI：{approval.ci_status}</p>}
            {pr?.branch ? (
              <p className="text-inkMuted">
                PR：{pr.branch}
                {pr.head && ` · head ${shortOid(pr.head)}`}
                {pr.base && ` · base ${shortOid(pr.base)}`}
                {pr.merged === true && ' · 已合并'}
                {pr.closed === true && !pr.merged && ' · 已关闭'}
                {headQuote && (
                  <>
                    {' '}
                    <button
                      type="button"
                      className="text-accent underline"
                      data-testid="detail-quote-head"
                      onClick={() => onAsk?.(headQuote)}
                    >
                      就此候选提问
                    </button>
                  </>
                )}
              </p>
            ) : (
              <p className="text-inkMuted">尚无交付 PR 记录。</p>
            )}
            {item.result?.detail && item.status !== 'needs_input' && (
              <p className="text-inkMuted">最近结果：{item.result.detail}</p>
            )}
          </section>
        </div>
      )}
      <div className="border-t border-line px-4 py-3 text-sm" data-testid="detail-comments">
        <h3 className="mb-2 text-sm font-semibold">团队问题与评论</h3>
        {commentsError && (
          <p role="alert" className="cv-error">
            {commentsError}
          </p>
        )}
        {!commentsError && !comments && <p className="text-inkMuted">正在读取评论…</p>}
        {comments && comments.length === 0 && <p className="text-inkMuted">暂无评论。</p>}
        {comments && comments.length > 0 && (
          <ul className="space-y-2">
            {comments.map((m, index) => (
              <li key={m.id ?? `${m.at}:${index}`} className="rounded-lg bg-surfaceRaised px-3 py-2">
                <div className="mb-0.5 text-xs text-inkMuted">
                  {m.role === 'lead' ? '团队提问' : m.role === 'user' ? '我的评论' : m.role === 'server' ? '系统记录' : m.role}
                </div>
                <SafeMarkdown text={m.text} />
              </li>
            ))}
          </ul>
        )}
      </div>
      <div className="flex-1 border-t border-line px-4 py-3 text-sm">
        <CollabView project={project} issue={issue} onLocate={onLocate} />
      </div>
    </section>
  )
}
