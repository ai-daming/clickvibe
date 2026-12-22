import { useState } from 'react'
import { apiPost } from '../api/client'
import type { ConvView, Item } from '../api/types'
import CollabView from './CollabView'
import { statusText } from '../lib/derive'

// Canvas is the right-hand context pane that evolves with the phase:
// drafting shows a plain-language summary plus the collapsible full
// contract; development shows the progress card and collapsible
// engineering details; approval/delivery shows the delivery and review
// summary with the approve entry.
interface Props {
  conv: ConvView
  item?: Item
  // Shared desk-action in-flight state owned by Workspace (see ChatPane):
  // both approve entries disable together while one /api/actions request
  // is in flight.
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onRefresh: () => void
  onActionError: (message: string) => void
}

export default function Canvas({ conv, item, actionBusy, onActionBusyChange, onRefresh, onActionError }: Props) {
  return (
    <aside aria-label="进展与详情" className="min-h-0 overflow-y-auto border-l border-line px-4 py-3">
      <CanvasBody
        conv={conv}
        item={item}
        actionBusy={actionBusy}
        onActionBusyChange={onActionBusyChange}
        onRefresh={onRefresh}
        onActionError={onActionError}
      />
    </aside>
  )
}

function CanvasBody({ conv, item, actionBusy, onActionBusyChange, onRefresh, onActionError }: Props) {
  if (!conv.issue_id) {
    const draft = conv.drafts[conv.drafts.length - 1]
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
              <pre className="mt-1 whitespace-pre-wrap rounded bg-surfaceRaised p-2 text-xs ring-1 ring-line">{draft.body}</pre>
            </details>
          </>
        ) : (
          <p className="text-inkMuted">助手正在与你确认需求，草稿生成后会在这里展示目标与范围。</p>
        )}
      </div>
    )
  }

  const progress = item?.progress
  const approving = item?.status === 'approval'
  const delivered = item?.status === 'closed'
  return (
    <div className="space-y-3 text-sm" data-testid="canvas-issue">
      {approving || delivered ? (
        <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="canvas-delivery">
          <h2 className="text-base font-semibold">{delivered ? '已交付' : '交付与审查'}</h2>
          <p className="mt-1 text-inkMuted">
            Issue #{item?.issue.id} · {statusText(item?.status ?? '')}
          </p>
          {item?.pr?.head && (
            <p className="mt-1">
              候选 head：<code className="rounded bg-surface px-1">{item.pr.head.slice(0, 12)}</code>
            </p>
          )}
          {item?.pr?.url && (
            <a href={item.pr.url} target="_blank" rel="noopener noreferrer" className="text-accent underline">
              查看 PR
            </a>
          )}
          {item?.issue.url && (
            <p>
              <a href={item.issue.url} target="_blank" rel="noopener noreferrer" className="text-accent underline">
                查看 GitHub Issue
              </a>
            </p>
          )}
          {approving && item?.pr?.head && (
            <ApproveEntry
              project={item.project}
              issue={item.issue.id}
              head={item.pr.head}
              actionBusy={actionBusy}
              onActionBusyChange={onActionBusyChange}
              onRefresh={onRefresh}
              onActionError={onActionError}
            />
          )}
          <details className="mt-2">
            <summary className="cursor-pointer text-inkMuted">完整协作与审查记录</summary>
            <CollabView project={conv.project} issue={conv.issue_id} />
          </details>
        </div>
      ) : (
        <>
          <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="canvas-progress">
            <h2 className="text-base font-semibold">业务进展</h2>
            {progress ? (
              <>
                <p>
                  <strong>{progress.stage}</strong>
                  <span className={`ml-2 rounded px-1.5 py-0.5 text-xs ${progress.needs_action ? 'bg-danger/10 text-danger' : 'bg-ok/10 text-ok'}`}>
                    {progress.needs_action ? '需要你操作' : '无需你操作'}
                  </span>
                </p>
                <p className="mt-1 text-inkMuted">{progress.pulse}</p>
                {progress.active_at && <p className="text-xs text-inkMuted">最近活跃于 {progress.active_at}</p>}
              </>
            ) : (
              <p className="text-inkMuted">进展暂不可用，工单信息将在团队开始工作后更新。</p>
            )}
          </div>
          <details data-testid="engineering-details">
            <summary className="cursor-pointer text-inkMuted">展开工程细节</summary>
            <CollabView project={conv.project} issue={conv.issue_id} />
          </details>
        </>
      )}
    </div>
  )
}

interface ApproveProps {
  project: string
  issue: string
  head: string
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onRefresh: () => void
  onActionError: (message: string) => void
}

function ApproveEntry({ project, issue, head, actionBusy, onActionBusyChange, onRefresh, onActionError }: ApproveProps) {
  const [error, setError] = useState<string | null>(null)
  const approve = async () => {
    // The shared busy state covers the left decision card too: while one
    // approve request is in flight neither entry can issue a second one.
    if (actionBusy) return
    setError(null)
    onActionBusyChange(true)
    try {
      // Approval binds the exact candidate head the user is seeing.
      await apiPost('/api/actions', { project, issue, action: 'approve', head, expected_status: 'approval' })
      // The desk is already closed server-side; refresh immediately so
      // the stale approve entry and badge never linger for the user.
      onRefresh()
    } catch (err) {
      const message = err instanceof Error ? err.message : '批准失败，请稍后重试'
      setError(message)
      onActionError(message)
    } finally {
      onActionBusyChange(false)
    }
  }
  return (
    <div className="mt-2">
      <button type="button" disabled={actionBusy} onClick={() => void approve()} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
        {actionBusy ? '批准中…' : '批准交付'}
      </button>
      {error && (
        <div role="alert" className="mt-1 rounded bg-danger/10 px-2 py-1 text-xs text-danger">
          {error}
        </div>
      )}
    </div>
  )
}
