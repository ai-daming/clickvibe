import { useEffect, useRef } from 'react'
import {
  formatDuration,
  isWishRunning,
  type LiveLogEntry,
  type StageRun,
  TASK_STATUS_LABEL,
  type WishItem,
} from '../types.ts'
import { DecisionCard } from './decision-card.tsx'

export type StepState = 'pending' | 'active' | 'done' | 'warn' | 'error'

export function computeWishSteps(wish: WishItem): Array<{ label: string; state: StepState }> {
  const s = wish.status
  const hasContract = Boolean(wish.contract)
  const allPassed = Boolean(wish.contract && wish.contract.tasks.every((t) => t.status === 'passed'))

  let step2: StepState = 'pending'
  let step3: StepState = 'pending'
  let step4: StepState = 'pending'
  let step5: StepState = 'pending'

  if (s === 'grilling') step2 = 'active'
  else if (s === 'awaiting_decision') step2 = 'warn'
  else if (hasContract) step2 = 'done'
  else if (s === 'blocked') step2 = 'error'

  if (hasContract) step3 = s === 'contract_locked' ? 'active' : 'done'

  if (s === 'executing' || s === 'reworking') step4 = 'active'
  else if (s === 'reviewing' || s === 'delivered' || allPassed) step4 = 'done'
  else if (s === 'blocked' && hasContract) step4 = 'error'

  if (s === 'reviewing') step5 = 'active'
  else if (s === 'delivered') step5 = 'done'
  else if (s === 'reworking') step5 = 'warn'
  else if (s === 'blocked' && allPassed) step5 = 'error'

  return [
    { label: '事项', state: 'done' },
    { label: '调研拍板', state: step2 },
    { label: '锁定契约', state: step3 },
    { label: 'DAG 执行', state: step4 },
    { label: '验收交付', state: step5 },
  ]
}

interface OrchestrationBodyProps {
  wish: WishItem
  runs: StageRun[]
  liveLogs: LiveLogEntry[]
  busy: boolean
  onSubmitDecisions: (answers: Record<string, string>) => Promise<void>
  onRetry: () => Promise<void>
  onDiscussInDsh: () => Promise<void>
}

export function OrchestrationBody(props: OrchestrationBodyProps) {
  const { wish, runs, liveLogs, busy } = props
  const running = isWishRunning(wish.status)
  const consoleRef = useRef<HTMLDivElement | null>(null)

  useEffect(() => {
    const el = consoleRef.current
    if (el) el.scrollTop = el.scrollHeight
  }, [liveLogs.length])

  return (
    <>
      {wish.status === 'blocked' && wish.blockedReason ? (
        <section className="cv-card cv-card-error">
          <div className="cv-section-title">流程已阻塞，需要介入</div>
          <div className="cv-question-body" style={{ whiteSpace: 'pre-wrap' }}>
            {wish.blockedReason}
          </div>
          <div className="cv-row">
            <button
              type="button"
              className="cv-btn cv-btn-primary cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onRetry()}
            >
              重新运行当前阶段
            </button>
            <button
              type="button"
              className="cv-btn cv-btn-sm"
              disabled={busy}
              onClick={() => void props.onDiscussInDsh()}
            >
              带上下文去主对话排查
            </button>
          </div>
        </section>
      ) : null}

      {wish.decisionPackage ? (
        <DecisionCard
          wishId={wish.id}
          pkg={wish.decisionPackage}
          editable={wish.status === 'awaiting_decision'}
          busy={busy}
          onSubmit={props.onSubmitDecisions}
        />
      ) : null}

      {running || liveLogs.length > 0 ? (
        <section className="cv-card">
          <div className="cv-card-head">
            <span className="cv-section-title">{running ? '实时执行动态' : '最近执行输出'}</span>
            {running ? (
              <span className="cv-pill cv-pill-business">
                <span className="cv-pulse-dot" />
                进行中
              </span>
            ) : null}
          </div>
          <div ref={consoleRef} className="cv-live-console">
            {liveLogs.length === 0 ? (
              <div className="cv-log-thought">正在等待 Agent 响应…</div>
            ) : (
              liveLogs.map((entry) => (
                <div key={entry.id} className={`cv-log-${entry.kind}`}>
                  {entry.kind === 'tool' ? `⚙ ${entry.text}` : entry.text}
                </div>
              ))
            )}
          </div>
        </section>
      ) : null}

      {wish.contract ? (
        <section className="cv-card">
          <div className="cv-card-head">
            <span className="cv-section-title">锁定契约与任务 DAG</span>
            <span className="cv-mono cv-hint">
              R{wish.contract.revision} · {wish.contract.fingerprint.slice(0, 8)}
            </span>
          </div>

          <div className="cv-question-body">{wish.contract.goal}</div>

          <div className="cv-task-list">
            {wish.contract.tasks.map((task) => {
              const tone =
                task.status === 'passed'
                  ? 'success'
                  : task.status === 'running'
                    ? 'business'
                    : task.status === 'failed' || task.status === 'blocked'
                      ? 'error'
                      : 'muted'
              return (
                <div key={task.id} className="cv-task-item">
                  <div className="cv-task-head">
                    <span className="cv-task-title">
                      <span className="cv-mono">{task.id}</span> {task.title}
                    </span>
                    <span className={`cv-pill cv-pill-${tone}`}>
                      {task.status === 'running' ? <span className="cv-pulse-dot" /> : null}
                      {TASK_STATUS_LABEL[task.status]}
                    </span>
                  </div>
                  {task.dependsOn.length > 0 ? (
                    <div className="cv-hint">前置依赖：{task.dependsOn.join(', ')}</div>
                  ) : null}
                  {task.outputSummary ? <div className="cv-question-body">{task.outputSummary}</div> : null}
                  {task.error ? (
                    <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }}>
                      错误：{task.error}
                    </div>
                  ) : null}
                </div>
              )
            })}
          </div>

          <details className="cv-details">
            <summary>查看完整契约（范围 / 约束 / 验收标准）</summary>
            {wish.contract.scope.length > 0 ? (
              <>
                <div className="cv-label">范围 (Scope)</div>
                <ul className="cv-ul">
                  {wish.contract.scope.map((item, idx) => (
                    <li key={idx}>{item}</li>
                  ))}
                </ul>
              </>
            ) : null}
            {wish.contract.nonGoals.length > 0 ? (
              <>
                <div className="cv-label" style={{ marginTop: 6 }}>
                  非目标 (Non-Goals)
                </div>
                <ul className="cv-ul">
                  {wish.contract.nonGoals.map((item, idx) => (
                    <li key={idx}>{item}</li>
                  ))}
                </ul>
              </>
            ) : null}
            {wish.contract.acceptanceCriteria.length > 0 ? (
              <>
                <div className="cv-label" style={{ marginTop: 6 }}>
                  验收标准
                </div>
                <ul className="cv-ul">
                  {wish.contract.acceptanceCriteria.map((item, idx) => (
                    <li key={idx}>{item}</li>
                  ))}
                </ul>
              </>
            ) : null}
          </details>
        </section>
      ) : null}

      {wish.reviewVerdicts.length > 0 ? (
        <section className="cv-card">
          <div className="cv-section-title">验收审查记录 ({wish.reviewVerdicts.length})</div>
          {[...wish.reviewVerdicts].reverse().map((v) => (
            <div key={v.round} className="cv-task-item">
              <div className="cv-task-head">
                <span className="cv-task-title">
                  第 {v.round} 轮审查{v.baseline ? ` · ${v.baseline.slice(0, 7)}` : ''}
                </span>
                <span className={`cv-pill cv-pill-${v.passed ? 'success' : 'warn'}`}>
                  {v.passed ? 'LGTM 通过' : '打回返工'}
                </span>
              </div>
              {v.breakerState ? (
                <div className="cv-hint">
                  Breaker: {v.breakerState}
                  {v.scopeAudit ? ` · Scope: ${v.scopeAudit}` : ''}
                </div>
              ) : null}
              <div className="cv-question-body">{v.decisionBrief || v.summary}</div>

              {v.structuredFindings && v.structuredFindings.length > 0 ? (
                <div className="cv-task-list" style={{ marginTop: 4 }}>
                  {v.structuredFindings.map((f) => (
                    <div key={f.id} className="cv-finding" data-severity={f.severity}>
                      <div>
                        <strong>[{f.severity}]</strong> {f.summary}
                        {f.location ? <span className="cv-mono"> ({f.location})</span> : null}
                      </div>
                      {f.minimalClosure ? <div className="cv-hint">修复建议：{f.minimalClosure}</div> : null}
                    </div>
                  ))}
                </div>
              ) : v.findings.length > 0 ? (
                <ul className="cv-ul">
                  {v.findings.map((f, idx) => (
                    <li key={idx}>{f}</li>
                  ))}
                </ul>
              ) : null}
            </div>
          ))}
        </section>
      ) : null}

      {runs.length > 0 ? (
        <section className="cv-card">
          <details className="cv-details">
            <summary>阶段运行历史 ({runs.length})</summary>
            <div className="cv-task-list">
              {[...runs].reverse().map((run) => (
                <div key={run.id} className="cv-task-item">
                  <div className="cv-task-head">
                    <span className="cv-task-title">
                      {run.stage} · {run.role} ({run.driver}
                      {run.model ? `/${run.model}` : ''})
                    </span>
                    <span className="cv-hint">
                      {run.status} · {formatDuration(run.startedAt, run.finishedAt)}
                    </span>
                  </div>
                  {run.error ? (
                    <div className="cv-hint" style={{ color: 'var(--dsw-alias-state-error-primary)' }}>
                      {run.error}
                    </div>
                  ) : null}
                </div>
              ))}
            </div>
          </details>
        </section>
      ) : null}
    </>
  )
}
