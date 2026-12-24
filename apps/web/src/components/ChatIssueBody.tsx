import type { Item } from '../api/types'
import { safeHttpUrl } from '../lib/url'
import { proposalToken } from './chatIssueState'
import { dependencyRefs, waitingRefs } from './ops/overviewModel'
import SafeMarkdown from './SafeMarkdown'

export interface PendingBodyDecision {
  accept: boolean
  requestId: string
  refreshed: boolean
}

export interface BodyDecisionView {
  busy: boolean
  error: string | null
  notice: string | null
  settled: string | null
  decideBlocked: boolean
  acknowledge: 'ready' | 'waiting-read' | null
  needsReread: boolean
  pending: PendingBodyDecision | null
  onDecide: (accept: boolean) => void
  onAcknowledge: () => void
  onRetryRead: () => void
}

export default function ChatIssueBody({
  item,
  issueUrl,
  decision,
}: {
  item?: Item
  issueUrl?: string
  decision?: BodyDecisionView
}) {
  const url = safeHttpUrl(item?.issue.url || issueUrl)
  const waiting = item ? waitingRefs(item) : []
  const refs = item ? [...new Set([...dependencyRefs(item), ...waiting])] : []
  const proposal = item?.proposal
  const token = proposalToken(proposal)
  const blocked = !!proposal && (!decision || !token || decision.decideBlocked)

  return (
    <div className="min-w-0 space-y-4" data-testid="issue-body-page">
      <section aria-label="当前工单正文" className="min-w-0 space-y-2" data-testid="issue-body-current">
        {item?.issue.title && (
          <h2 className="break-words text-lg font-semibold [overflow-wrap:anywhere]">{item.issue.title}</h2>
        )}
        {item ? (
          item.issue.body?.trim() ? (
            <SafeMarkdown text={item.issue.body} />
          ) : (
            <p className="text-inkMuted">工单没有正文。</p>
          )
        ) : (
          <p className="text-inkMuted">暂未读取到工单正文。</p>
        )}
      </section>

      {decision && (decision.error || decision.notice) && (
        <div className="min-w-0 space-y-2" data-testid="body-decision-status">
          {decision.error && (
            <div role="alert" className="min-w-0 space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
              <p className="break-words [overflow-wrap:anywhere]">{decision.error}</p>
              {decision.pending && (
                <p className="break-words text-xs [overflow-wrap:anywhere]">
                  原操作：{decision.pending.accept ? '采纳修改' : '拒绝修改'} · 请求 ID {decision.pending.requestId}
                </p>
              )}
              {decision.pending && !decision.pending.refreshed && (
                <p className="break-words text-xs [overflow-wrap:anywhere]">
                  尚未成功重读本工单详情，暂不能解除保护。
                </p>
              )}
              <div className="flex flex-wrap items-center gap-3">
                {decision.acknowledge && (
                  <button
                    type="button"
                    disabled={decision.acknowledge !== 'ready'}
                    onClick={decision.onAcknowledge}
                    className="underline disabled:cursor-not-allowed disabled:opacity-50"
                  >
                    已核对，允许重新决定
                  </button>
                )}
                {decision.needsReread && (
                  <button type="button" onClick={decision.onRetryRead} className="underline">
                    重新读取工单
                  </button>
                )}
              </div>
            </div>
          )}
          {decision.notice && (
            <p role="status" className="min-w-0 break-words rounded-lg bg-ok/10 px-3 py-2 text-sm [overflow-wrap:anywhere]">
              {decision.notice}
            </p>
          )}
        </div>
      )}

      {proposal && (
        <section
          aria-label="正文修改提案"
          className="min-w-0 space-y-3 rounded-xl bg-surfaceRaised p-3 ring-1 ring-line"
          data-testid="decision-proposal"
        >
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="break-words text-base font-semibold [overflow-wrap:anywhere]">Lead 提议修改 Issue 正文</h3>
            <span className="cv-badge tone-approving">待决定</span>
          </div>
          <p className="break-words text-sm text-inkMuted [overflow-wrap:anywhere]">
            决定只作用于当前提案；采纳会更新工单标题和正文，不等同于批准交付，普通留言也不会代替这里的决定。
          </p>
          {proposal.reason && (
            <p className="break-words text-sm [overflow-wrap:anywhere]" data-testid="proposal-reason">
              <span className="font-medium">提案原因：</span>
              {proposal.reason}
            </p>
          )}
          <div className="grid min-w-0 gap-3 md:grid-cols-2">
            <section aria-label="当前标题和正文" className="min-w-0 space-y-1 rounded-lg bg-surface p-2">
              <h4 className="text-xs font-semibold text-inkMuted">当前内容</h4>
              <p className="break-words text-sm [overflow-wrap:anywhere]">
                <span className="text-xs text-inkMuted">标题：</span>
                {item.issue.title || '（空）'}
              </p>
              <pre className="max-h-none min-w-0 whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs [overflow-wrap:anywhere]">
                {item.issue.body || '（空）'}
              </pre>
            </section>
            <section aria-label="建议标题和正文" className="min-w-0 space-y-1 rounded-lg bg-surface p-2">
              <h4 className="text-xs font-semibold text-inkMuted">建议修改为</h4>
              <p className="break-words text-sm [overflow-wrap:anywhere]">
                <span className="text-xs text-inkMuted">标题：</span>
                {proposal.title || '（空）'}
              </p>
              <pre className="max-h-none min-w-0 whitespace-pre-wrap break-words rounded bg-surfaceRaised p-2 text-xs [overflow-wrap:anywhere]">
                {proposal.body || '（空）'}
              </pre>
            </section>
          </div>
          {!token && (
            <p role="status" className="text-xs text-danger">
              当前提案缺少版本标识，无法确认决定对象，请刷新工单后再核对。
            </p>
          )}
          {decision?.onDecide && (
            <div className="flex flex-wrap gap-2">
              <button
                type="button"
                disabled={blocked}
                onClick={() => decision.onDecide(true)}
                className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
              >
                采纳修改
              </button>
              <button
                type="button"
                disabled={blocked}
                onClick={() => decision.onDecide(false)}
                className="rounded-lg border border-line px-3 py-1 text-sm disabled:opacity-50"
              >
                拒绝修改
              </button>
            </div>
          )}
        </section>
      )}

      {refs.length > 0 && (
        <section aria-label="依赖工单" className="space-y-1 border-t border-line pt-3">
          <h2 className="font-semibold">依赖工单</h2>
          <ul className="list-inside list-disc space-y-1 break-words">
            {refs.map((ref) => {
              const link = safeHttpUrl(ref)
              return (
                <li key={ref}>
                  {link ? <a href={link} target="_blank" rel="noopener noreferrer" className="text-accent underline">{ref}</a> : ref}
                  {waiting.includes(ref) && <span className="ml-2 text-xs text-inkMuted">等待该依赖</span>}
                </li>
              )
            })}
          </ul>
        </section>
      )}
      {url && <a href={url} target="_blank" rel="noopener noreferrer" className="inline-block text-accent underline">查看 GitHub Issue</a>}
    </div>
  )
}
