import {
  isWishRunning,
  type LiveLogEntry,
  STATUS_META,
  type WishDetailData,
  type WishItem,
  workspaceBasename,
} from '../types.ts'
import { computeWishSteps, OrchestrationBody } from './orchestration-body.tsx'

interface WishDetailProps {
  wish: WishItem
  detail: WishDetailData | null
  liveLogs: LiveLogEntry[]
  busy: boolean
  onBack: () => void
  onSubmitDecisions: (answers: Record<string, string>) => Promise<void>
  onTriggerGrill: () => Promise<void>
  onStartExecute: () => Promise<void>
  onCancel: () => Promise<void>
  onRetry: () => Promise<void>
  onDelete: () => Promise<void>
  onDiscussInDsh: () => Promise<void>
}

export function WishDetail(props: WishDetailProps) {
  const { wish, detail, liveLogs, busy } = props
  const meta = STATUS_META[wish.status]
  const running = isWishRunning(wish.status)

  return (
    <>
      <div className="cv-card">
        <div className="cv-card-head">
          <button type="button" className="cv-icon-btn" onClick={props.onBack}>
            ← 返回列表
          </button>
          <span className={`cv-pill cv-pill-${meta.tone}`}>
            {running ? <span className="cv-pulse-dot" /> : null}
            {meta.label}
          </span>
        </div>

        <div style={{ fontSize: 14.5, fontWeight: 700, lineHeight: 1.35 }}>{wish.title}</div>

        <div className="cv-wish-meta">
          <span className="cv-tag">本地事项</span>
          <span title={wish.workspace}>{workspaceBasename(wish.workspace)}</span>
          <span>·</span>
          <span>{wish.packId === 'software-delivery' ? '软件交付' : '通用 DAG'}</span>
          {wish.contract ? (
            <>
              <span>·</span>
              <span className="cv-mono">#{wish.contract.fingerprint.slice(0, 8)}</span>
            </>
          ) : null}
        </div>

        <div className="cv-stepper" aria-label="事项交付进度">
          {computeWishSteps(wish).map((step) => (
            <div key={step.label} className="cv-step" data-state={step.state}>
              <div className="cv-step-bar" />
              <span>{step.label}</span>
            </div>
          ))}
        </div>

        <div className="cv-row-wrap" style={{ paddingTop: 2 }}>
          <button
            type="button"
            className="cv-btn cv-btn-sm"
            disabled={busy}
            onClick={() => void props.onDiscussInDsh()}
          >
            在对话中讨论
          </button>

          {wish.status === 'draft' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onTriggerGrill()}
            >
              启动 Planner 调研
            </button>
          ) : null}

          {wish.status === 'contract_locked' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onStartExecute()}
            >
              启动无人值守执行
            </button>
          ) : null}

          {running ? (
            <button
              type="button"
              className="cv-btn cv-btn-danger cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onCancel()}
            >
              停止运行
            </button>
          ) : null}

          {wish.status === 'blocked' || wish.status === 'cancelled' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onRetry()}
            >
              重试 / 恢复
            </button>
          ) : null}

          {!running ? (
            <button
              type="button"
              className="cv-btn cv-btn-danger cv-btn-sm"
              style={{ marginLeft: 'auto' }}
              disabled={busy}
              onClick={() => void props.onDelete()}
            >
              删除
            </button>
          ) : null}
        </div>

        <details className="cv-details">
          <summary>事项原始描述</summary>
          <div className="cv-question-body" style={{ whiteSpace: 'pre-wrap' }}>
            {wish.prompt}
          </div>
        </details>
      </div>

      <OrchestrationBody
        wish={wish}
        runs={detail?.runs ?? []}
        liveLogs={liveLogs}
        busy={busy}
        onSubmitDecisions={props.onSubmitDecisions}
        onRetry={props.onRetry}
        onDiscussInDsh={props.onDiscussInDsh}
      />
    </>
  )
}
