import {
  formatRelativeTime,
  type GitHubIssueDetailPayload,
  isWishRunning,
  type LiveLogEntry,
  STATUS_META,
  type WishItem,
} from '../types.ts'
import { computeWishSteps, OrchestrationBody } from './orchestration-body.tsx'

interface GitHubIssueDetailViewProps {
  repoKey: string
  data: GitHubIssueDetailPayload | null
  linkedWish: WishItem | null
  loading: boolean
  liveLogs: LiveLogEntry[]
  busy: boolean
  onBack: () => void
  onSelectIssueNumber: (num: number) => void
  onStartGrill: () => Promise<void>
  onSubmitDecisions: (wishId: string, answers: Record<string, string>) => Promise<void>
  onStartExecute: (wishId: string) => Promise<void>
  onCancel: (wishId: string) => Promise<void>
  onRetry: (wishId: string) => Promise<void>
  onPublishToGitHub: (wishId: string) => Promise<void>
  onDiscussInDsh: () => Promise<void>
}

export function GitHubIssueDetailView(props: GitHubIssueDetailViewProps) {
  const { data, linkedWish, loading, liveLogs, busy } = props

  if (loading && !data) {
    return (
      <div className="cv-card">
        <div className="cv-card-head">
          <button type="button" className="cv-icon-btn" onClick={props.onBack}>
            ← 返回项目
          </button>
        </div>
        <div className="cv-hint">正在加载 GitHub Issue 详情…</div>
      </div>
    )
  }

  if (!data) {
    return (
      <div className="cv-card">
        <div className="cv-card-head">
          <button type="button" className="cv-icon-btn" onClick={props.onBack}>
            ← 返回项目
          </button>
        </div>
        <div className="cv-hint">未能读取该 GitHub Issue，请返回重试。</div>
      </div>
    )
  }

  const issue = data.issue
  const wish = linkedWish ?? data.linkedWish ?? null
  const wishMeta = wish ? STATUS_META[wish.status] : null
  const running = wish ? isWishRunning(wish.status) : false
  const canPublish = Boolean(wish && (wish.decisionPackage || wish.contract || wish.reviewVerdicts.length > 0))

  return (
    <>
      <div className="cv-card">
        <div className="cv-card-head">
          <button type="button" className="cv-icon-btn" onClick={props.onBack}>
            ← 返回项目
          </button>
          <div className="cv-row">
            <a href={issue.url} target="_blank" rel="noreferrer" className="cv-gh-link cv-mono">
              #{issue.number} ↗
            </a>
            {wishMeta ? (
              <span className={`cv-pill cv-pill-${wishMeta.tone}`}>
                {running ? <span className="cv-pulse-dot" /> : null}
                {wishMeta.label}
              </span>
            ) : (
              <span className={`cv-pill cv-pill-${issue.state === 'OPEN' ? 'success' : 'muted'}`}>{issue.state}</span>
            )}
          </div>
        </div>

        <div style={{ fontSize: 14.5, fontWeight: 700, lineHeight: 1.35 }}>{issue.title}</div>

        <div className="cv-wish-meta">
          <span className="cv-mono">{props.repoKey}</span>
          {issue.milestone ? (
            <>
              <span>·</span>
              <span>里程碑：{issue.milestone.title}</span>
            </>
          ) : null}
          {issue.assignees.length > 0 ? (
            <>
              <span>·</span>
              <span>@{issue.assignees.join(', @')}</span>
            </>
          ) : null}
          <span>·</span>
          <span>{formatRelativeTime(issue.updatedAt)}</span>
        </div>

        {issue.labels.length > 0 ? (
          <div className="cv-row-wrap">
            {issue.labels.map((label) => (
              <span key={label} className="cv-tag">
                {label}
              </span>
            ))}
          </div>
        ) : null}

        {issue.blockedBy.length > 0 ? (
          <div className="cv-row-wrap">
            <span className="cv-hint">前置依赖：</span>
            {issue.blockedBy.map((dep) => (
              <button
                key={dep.number}
                type="button"
                className={`cv-pill cv-pill-${dep.state === 'CLOSED' ? 'success' : 'warn'}`}
                style={{ border: 'none', cursor: 'pointer' }}
                title={dep.title || `#${dep.number}`}
                onClick={() => props.onSelectIssueNumber(dep.number)}
              >
                #{dep.number} {dep.state === 'CLOSED' ? '✓' : '待完成'}
              </button>
            ))}
          </div>
        ) : null}

        {wish ? (
          <div className="cv-stepper" aria-label="交付阶段进度">
            {computeWishSteps(wish).map((step) => (
              <div key={step.label} className="cv-step" data-state={step.state}>
                <div className="cv-step-bar" />
                <span>{step.label}</span>
              </div>
            ))}
          </div>
        ) : null}

        <div className="cv-row-wrap" style={{ paddingTop: 2 }}>
          <button
            type="button"
            className="cv-btn cv-btn-sm"
            disabled={busy}
            onClick={() => void props.onDiscussInDsh()}
          >
            在对话中讨论
          </button>

          {!wish || wish.status === 'cancelled' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onStartGrill()}
            >
              {busy ? '正在启动调研…' : '启动 Planner 调研 (Grill)'}
            </button>
          ) : null}

          {wish?.status === 'contract_locked' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onStartExecute(wish.id)}
            >
              启动无人值守执行
            </button>
          ) : null}

          {wish && running ? (
            <button
              type="button"
              className="cv-btn cv-btn-danger cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onCancel(wish.id)}
            >
              停止运行
            </button>
          ) : null}

          {wish?.status === 'blocked' ? (
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onRetry(wish.id)}
            >
              重试 / 恢复
            </button>
          ) : null}

          {wish && canPublish ? (
            <button
              type="button"
              className="cv-btn cv-btn-sm"
              disabled={busy}
              title="将当前决策/契约/审查简报以评论形式发布到此 GitHub Issue"
              onClick={() => void props.onPublishToGitHub(wish.id)}
            >
              同步结论到 GitHub
            </button>
          ) : null}
        </div>

        <details className="cv-details" open={!wish}>
          <summary>Issue 正文</summary>
          <div className="cv-question-body" style={{ whiteSpace: 'pre-wrap' }}>
            {issue.body || '（该 Issue 无正文描述）'}
          </div>
        </details>

        {issue.comments.length > 0 ? (
          <details className="cv-details">
            <summary>GitHub 讨论评论 ({issue.comments.length})</summary>
            <div className="cv-task-list">
              {issue.comments.map((c) => (
                <div key={c.id} className="cv-task-item">
                  <div className="cv-task-head">
                    <span className="cv-task-title">@{c.author}</span>
                    <span className="cv-hint">{formatRelativeTime(c.createdAt)}</span>
                  </div>
                  <div className="cv-question-body" style={{ whiteSpace: 'pre-wrap' }}>
                    {c.body}
                  </div>
                </div>
              ))}
            </div>
          </details>
        ) : null}
      </div>

      {wish ? (
        <OrchestrationBody
          wish={wish}
          runs={data.runs}
          liveLogs={liveLogs}
          busy={busy}
          onSubmitDecisions={(answers) => props.onSubmitDecisions(wish.id, answers)}
          onRetry={() => props.onRetry(wish.id)}
          onDiscussInDsh={props.onDiscussInDsh}
        />
      ) : null}
    </>
  )
}
