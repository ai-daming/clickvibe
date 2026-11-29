import React from 'react'
import type { DaemonReviewReport, DaemonReviewStatus, DaemonTaskDetail } from '../daemon-client.ts'

/** 旧 head / 旧修订的历史报告：灰显为历史，绝不按"通过"着色（#198）。 */
const HISTORICAL_NOTE = '历史记录：对应旧 head 或旧任务修订，仅可查，不代表当前结论'

const VERDICT_LABEL: Record<string, string> = {
  approve: '通过',
  request_changes: '要求修改',
  unmerged: '待定/未合并',
}

function verdictPillClass(report: DaemonReviewReport): string {
  if (report.historical) return 'cv-pill cv-pill-muted'
  if (report.verdict === 'approve') return 'cv-pill cv-pill-success'
  if (report.verdict === 'request_changes') return 'cv-pill cv-pill-error'
  return 'cv-pill cv-pill-warn'
}

function shortSha(sha?: string): string | null {
  return sha && sha.length >= 7 ? sha.slice(0, 7) : null
}

function StatusList(props: { label: string; items?: DaemonReviewStatus[] }) {
  const items = props.items ?? []
  if (items.length === 0) return null
  return (
    <div>
      <span className="cv-hint">{props.label}</span>
      {items.map((item, i) => (
        <div key={`${item.command ?? 'cmd'}:${i}`} className="cv-hint cv-mono">
          {item.command ?? '(未上报命令)'}
          {item.status ? ` — ${item.status}` : ''}
          {typeof item.exit === 'number' ? `（exit ${item.exit}）` : ''}
        </div>
      ))}
    </div>
  )
}

/** 单轮报告摘要行 + 可展开的脱敏报告与归档 Markdown 纯文本。 */
function ReportRow(props: { report: DaemonReviewReport }) {
  const r = props.report
  const label =
    r.scope === 'wave' ? `Wave ${r.wave ?? '?'} · 第 ${r.round} 轮` : `PR #${r.pr ?? '?'} · 第 ${r.round} 轮`
  const sha = shortSha(r.head)
  return (
    <div className="cv-task-item">
      <div className="cv-task-head">
        <span className="cv-mono">{label}</span>
        <span className={verdictPillClass(r)}>
          {VERDICT_LABEL[r.verdict] ?? r.verdict}
          {r.historical ? ' · 历史' : ''}
        </span>
      </div>
      <div className="cv-hint">
        {r.updated_at ? r.updated_at.slice(0, 19).replace('T', ' ') : ''}
        {sha ? (
          <>
            {' · '}
            <span className="cv-mono">{sha}</span>
          </>
        ) : null}
      </div>
      {r.historical ? <div className="cv-hint">{HISTORICAL_NOTE}</div> : null}
      {r.report?.findings?.length ? (
        <div>
          {r.report.findings.map((f, i) => (
            <div key={`f:${i}`} className="cv-hint">
              {f.severity ? `[${f.severity}] ` : ''}
              {f.summary ?? ''}
              {f.location ? `（${f.location}）` : ''}
            </div>
          ))}
        </div>
      ) : null}
      {r.report?.approved === true && !r.historical ? <div className="cv-hint">验收通过</div> : null}
      {r.report?.hold_reason ? <div className="cv-hint">暂缓原因：{r.report.hold_reason}</div> : null}
      <details className="cv-details">
        <summary>展开完整报告</summary>
        <StatusList label="检查：" items={r.report?.checks} />
        <StatusList label="测试：" items={r.report?.tests} />
        {r.markdown ? (
          <pre className="cv-hint" style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
            {r.markdown}
          </pre>
        ) : (
          <div className="cv-hint">无归档正文。</div>
        )}
      </details>
    </div>
  )
}

/**
 * 审查记录面板（#198）：任务级审查历史（Wave 轮次在前，PR 历史轮次灰显为
 * 历史）。仅任务详情携带完整报告体；离线时随保留快照只读展示。纯展示组件，
 * 不提供任何动作，也从不以旧 green 结论代表当前批准。
 */
export function TaskReviewPanel(props: { task: DaemonTaskDetail }) {
  const history = props.task.review?.history ?? []
  if (history.length === 0) return null
  const waves = history.filter((r) => r.scope === 'wave')
  const prs = history.filter((r) => r.scope === 'pr')
  return (
    <section aria-label="审查记录">
      <div className="cv-group-head">
        <span>审查记录</span>
      </div>
      {waves.length > 0 ? (
        <>
          <div className="cv-hint">Wave 审查</div>
          {waves.map((r, i) => (
            <ReportRow key={`w:${r.wave ?? i}:${r.round}:${i}`} report={r} />
          ))}
        </>
      ) : null}
      {prs.length > 0 ? (
        <>
          <div className="cv-hint">PR 审查（含历史轮次）</div>
          {prs.map((r, i) => (
            <ReportRow key={`p:${r.pr ?? i}:${r.round}:${i}`} report={r} />
          ))}
        </>
      ) : null}
    </section>
  )
}
