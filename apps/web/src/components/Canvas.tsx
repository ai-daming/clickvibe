import ApproveButton, { type ApprovalProps } from './ApproveButton'
import ApprovalEvidence from './ApprovalEvidence'
import type { ConvView, Item } from '../api/types'
import type { OpsLocateTarget } from './ops/contracts'
import CollabView from './CollabView'
import { statusText } from '../lib/derive'
import { safePRUrl } from '../lib/url'
// Canvas is the right-hand context pane that evolves with the phase:
// drafting shows a plain-language summary plus the collapsible full
// contract; development shows the progress card and collapsible
// engineering details; approval/delivery shows the delivery and review
// summary with the approve entry. Issue #646: `onLocate` is forwarded to
// the embedded CollabView so the workbench replay can jump back to the
// global logs / usage entries through the shell.
interface Props extends ApprovalProps {
  conv: ConvView
  item?: Item
  onLocate?: (target: OpsLocateTarget) => void
}

export default function Canvas(props: Props) {
  return (
    <aside aria-label="进展与详情" className="min-h-0 overflow-y-auto border-l border-line px-4 py-3">
      <CanvasBody {...props} />
    </aside>
  )
}

function CanvasBody({ conv, item, onLocate, ...approval }: Props) {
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
  const prUrl = safePRUrl(item?.pr)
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
          {prUrl && (
            <a href={prUrl} target="_blank" rel="noopener noreferrer" className="text-accent underline">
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
            <div className="mt-2">
              <ApproveButton {...approval} project={item.project} issue={item.issue.id} head={item.pr.head} />
            </div>
          )}
          {approving && <ApprovalEvidence approval={item?.approval} pr={item?.pr} />}
          <details className="mt-2">
            <summary className="cursor-pointer text-inkMuted">完整协作与审查记录</summary>
            <CollabView project={conv.project} issue={conv.issue_id} onLocate={onLocate} />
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
            <CollabView project={conv.project} issue={conv.issue_id} onLocate={onLocate} />
          </details>
        </>
      )}
    </div>
  )
}
