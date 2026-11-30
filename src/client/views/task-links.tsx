import React from 'react'
import type { DaemonIssueRef, DaemonTask } from '../daemon-client.ts'
import type { WaveActivity } from '../board.ts'

export function isHttpUrl(url: string): boolean {
  try {
    const parsed = new URL(url)
    return parsed.protocol === 'https:' || parsed.protocol === 'http:'
  } catch {
    return false
  }
}

export function SafeExternalLink(props: { href: string; children: React.ReactNode }) {
  if (!isHttpUrl(props.href)) return <span className="cv-mono">{props.href}</span>
  return (
    <a href={props.href} target="_blank" rel="noreferrer noopener">
      {props.children}
    </a>
  )
}

export function githubIssueUrl(ref: DaemonIssueRef): string {
  return ref.url && isHttpUrl(ref.url) ? ref.url : `https://github.com/${ref.owner}/${ref.repo}/issues/${ref.number}`
}

export function ActivityRow(props: { activity: WaveActivity }) {
  const { activity } = props
  const tokens = activity.tokens
  return (
    <div className="cv-task-item">
      <div className="cv-wish-meta">
        <span>wave {activity.wave}</span>
        <span>turn {activity.turn}</span>
        {/* Only when the event supplied a valid duration_ms; never fabricated. */}
        {activity.duration_ms !== undefined ? <span>{(activity.duration_ms / 1000).toFixed(1)}s</span> : null}
        {tokens.input + tokens.output > 0 ? (
          <span className="cv-mono">
            token {tokens.input}/{tokens.output}
            {tokens.cache !== undefined ? `/${tokens.cache}` : ''}
          </span>
        ) : null}
        <span>{activity.ts.slice(11, 19)}</span>
      </div>
      {activity.file ? <div className="cv-hint cv-mono">文件：{activity.file}</div> : null}
      {activity.bash ? <div className="cv-hint cv-mono">$ {activity.bash}</div> : null}
    </div>
  )
}

/** Session / Issue / PR links with evidence; PR url falls back to a GitHub URL. */
export function TaskLinksSection(props: { task: DaemonTask }) {
  const { task } = props
  const sessionId = task.dsh_session_id
  return (
    <>
      {sessionId ? (
        <div className="cv-wish-meta">
          <span className="cv-mono">DSH 会话 {sessionId}</span>
        </div>
      ) : (
        <div className="cv-hint">该任务未关联 DSH 会话（channel 非 dsh 或会话未登记）。</div>
      )}
      {task.issue ? (
        <div className="cv-wish-meta">
          <SafeExternalLink href={githubIssueUrl(task.issue)}>
            {task.issue.owner}/{task.issue.repo}#{task.issue.number}
            {task.issue.title ? ` ${task.issue.title}` : ''}
          </SafeExternalLink>
        </div>
      ) : null}
      {task.pr ? (
        <div className="cv-task-item">
          <div className="cv-task-head">
            <SafeExternalLink
              href={isHttpUrl(task.pr.url) ? task.pr.url : `https://github.com/${task.repo}/pull/${task.pr.number}`}
            >
              PR #{task.pr.number}
            </SafeExternalLink>
            <span className={task.pr.merged ? 'cv-pill cv-pill-success' : 'cv-pill cv-pill-muted'}>
              {task.pr.merged ? '已合并' : '未合并'}
            </span>
          </div>
          {(task.pr.review?.evidence ?? []).map((ev, i) => (
            <div key={`${ev.round ?? i}:${ev.sha}`} className="cv-hint">
              {ev.historical ? '历史 · ' : ''}
              {ev.verdict} @ {ev.sha.slice(0, 7)}
              {ev.summary ? ` — ${ev.summary}` : ''}
              {ev.report_url ? (
                <>
                  {' '}
                  <SafeExternalLink href={ev.report_url}>审查报告</SafeExternalLink>
                </>
              ) : null}
            </div>
          ))}
          {(task.pr.reports ?? []).filter(isHttpUrl).map((url) => (
            <div key={url} className="cv-hint">
              <SafeExternalLink href={url}>附加报告</SafeExternalLink>
            </div>
          ))}
        </div>
      ) : null}
    </>
  )
}
