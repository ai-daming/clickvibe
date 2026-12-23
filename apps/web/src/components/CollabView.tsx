import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../api/client'
import type { CollabMember, CollabReport } from '../api/types'
import type { OpsLocateTarget } from './ops/contracts'

// CollabView reads GET /api/logs/collaboration?project=&issue= and, while
// the issue runs (active_session present), subscribes to SSE
// GET /api/events/stream. type=update merges bursts (1s window) into one
// refetch, type=ping only proves liveness; 45s of total silence, a failed
// connection, a broken stream or an unsupported environment all degrade to
// a 15s polling fallback. Late responses from a superseded scope are
// discarded by generation counter — they can never cross conversations.
const MERGE_MS = 1000
const SILENCE_MS = 45000
const POLL_MS = 15000
const FETCH_TIMEOUT_MS = 12000

export type StreamMode = 'connecting' | 'connected' | 'polling'

interface Props {
  project: string
  issue: string
  /**
   * Cross-entry locate emitter (issue #646). The shell passes this so the
   * replay can jump back to the global logs / usage entries; the replay
   * wave owns the actual wiring inside this component.
   */
  onLocate?: (target: OpsLocateTarget) => void
}

export default function CollabView({ project, issue }: Props) {
  const [report, setReport] = useState<CollabReport | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [mode, setMode] = useState<StreamMode>('connecting')

  const gen = useRef(0)
  const merged = useRef<ReturnType<typeof setTimeout> | null>(null)

  const load = useCallback(
    async (mine: number) => {
      const ctrl = new AbortController()
      const timer = setTimeout(() => ctrl.abort(), FETCH_TIMEOUT_MS)
      try {
        const rep = await apiGet<CollabReport>(
          `/api/logs/collaboration?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`,
          { signal: ctrl.signal },
        )
        clearTimeout(timer)
        if (mine !== gen.current) return
        if (!validReport(rep, project, issue)) {
          setReport(null)
          setError('协作记录数据异常，已清除旧数据')
          return
        }
        setReport(rep)
        setError(null)
      } catch (err) {
        clearTimeout(timer)
        if (mine !== gen.current) return
        setReport(null)
        setError(err instanceof Error ? err.message : '读取协作记录失败')
      }
    },
    [project, issue],
  )

  useEffect(() => {
    // Scope change: old report, old error and old timers die immediately.
    setReport(null)
    setError(null)
    setMode('connecting')
    void load(gen.current)
    return () => {
      gen.current++
      if (merged.current) clearTimeout(merged.current)
    }
  }, [load])

  // SSE subscription with polling fallback.
  useEffect(() => {
    if (!report?.active_session) return undefined
    let es: EventSource | null = null
    let poll: ReturnType<typeof setInterval> | null = null
    let watchdog: ReturnType<typeof setTimeout> | null = null
    let disposed = false

    const startPolling = () => {
      if (poll || disposed) return
      setMode('polling')
      poll = setInterval(() => void load(gen.current), POLL_MS)
    }
    const resetWatchdog = () => {
      if (watchdog) clearTimeout(watchdog)
      watchdog = setTimeout(() => {
        es?.close()
        es = null
        startPolling()
      }, SILENCE_MS)
    }

    try {
      if (typeof EventSource === 'undefined') throw new Error('unsupported')
      es = new EventSource(
        `/api/events/stream?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`,
      )
      es.onopen = () => {
        if (!disposed) setMode('connected')
        resetWatchdog()
      }
      es.onmessage = (ev) => {
        if (disposed) return
        let type = ''
        try {
          type = JSON.parse(ev.data)?.type ?? ''
        } catch {
          startPolling() // an invalid frame is not proof of liveness
          return
        }
        if (type === 'update') {
          if (merged.current) clearTimeout(merged.current)
          merged.current = setTimeout(() => void load(gen.current), MERGE_MS)
        }
        resetWatchdog()
      }
      es.onerror = () => {
        if (disposed) return
        es?.close()
        es = null
        startPolling()
      }
      resetWatchdog()
    } catch {
      startPolling()
    }

    return () => {
      disposed = true
      es?.close()
      if (poll) clearInterval(poll)
      if (watchdog) clearTimeout(watchdog)
    }
    // report.active_session flips as the report refreshes; resubscribing on
    // scope change only would miss a session starting mid-view.
  }, [project, issue, report?.active_session, load])

  if (error && !report) {
    return (
      <div className="space-y-2" data-testid="collab-view">
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
        <button type="button" onClick={() => void load(gen.current)} className="rounded-lg border border-line px-3 py-1 text-sm">
          重试
        </button>
      </div>
    )
  }
  if (!report) {
    return (
      <div className="text-sm text-inkMuted" data-testid="collab-view">
        正在加载协作记录…
      </div>
    )
  }
  const modeText = report.active_session
    ? mode === 'connected'
      ? '实时 · 已连接'
      : mode === 'connecting'
        ? '实时 · 连接中'
        : '实时连接断开，已降级为定时刷新'
    : '当前没有进行中的执行'

  return (
    <div className="space-y-3 text-sm" data-testid="collab-view">
      <div className="text-xs text-inkMuted" data-testid="collab-mode">
        {modeText}
        {report.latest_event ? ` · 最近事件：${report.latest_event.kind} · ${report.latest_event.agent}` : ''}
      </div>
      {report.progress && (
        <div className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
          <strong>{report.progress.stage}</strong>
          <p className="text-inkMuted">{report.progress.pulse}</p>
        </div>
      )}
      <MemberList members={report.members} unattributed={report.unattributed} />
      <details>
        <summary className="cursor-pointer text-inkMuted">审查轮次与发现</summary>
        <ReviewSection report={report} />
      </details>
      {error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
    </div>
  )
}

function MemberList({ members, unattributed }: { members: CollabMember[]; unattributed?: number }) {
  if (!members.length) {
    return (
      <p className="text-inkMuted">
        暂无成员记录{unattributed ? `（另有 ${unattributed} 条无法归属的历史事件）` : ''}
      </p>
    )
  }
  return (
    <ul className="space-y-2">
      {members.map((m) => (
        <li key={m.session + '/' + m.id} className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
          <div className="flex items-center gap-2">
            <strong>{m.name || `成员 ${m.id}`}</strong>
            {m.role && <span className="text-xs text-inkMuted">{roleNameOf(m.role)}</span>}
            {m.active && <span className="rounded bg-accentSoft px-1 text-xs text-accent">当前在岗</span>}
          </div>
          {(m.rounds ?? []).map((r, i) => (
            <div key={i} className="mt-1 text-xs text-inkMuted">
              {r.task && <p>任务：{r.task}</p>}
              {r.result && <p>结果：{r.result}</p>}
              {r.commits?.length ? <p>提交：{r.commits.join('、')}</p> : null}
            </div>
          ))}
        </li>
      ))}
    </ul>
  )
}

function ReviewSection({ report }: { report: CollabReport }) {
  return (
    <div className="mt-1 space-y-2 text-xs">
      {report.review.rounds.length === 0 ? (
        <p className="text-inkMuted">暂无正式审查记录</p>
      ) : (
        <ul className="space-y-1">
          {report.review.rounds.map((r, i) => (
            <li key={i} className="rounded bg-surface p-2">
              第 {r.round ?? i + 1} 轮 · {r.reviewer || 'Reviewer'} · {decisionName(r.decision)}
              {r.summary ? <div className="text-inkMuted">{r.summary}</div> : null}
            </li>
          ))}
        </ul>
      )}
      {(report.review.findings ?? []).map((f, i) => (
        <div key={i} className="rounded bg-surface p-2">
          发现 {f.id || i + 1}：{f.summary || ''}（{f.status || '未知'}）
        </div>
      ))}
      <p className={report.review.ready ? 'text-ok' : 'text-inkMuted'}>
        {report.review.ready ? '审查已就绪，可以批准交付' : '审查尚未就绪'}
        {report.review.reasons?.length ? `：${report.review.reasons.join('；')}` : ''}
      </p>
    </div>
  )
}

function roleNameOf(role: string): string {
  return { lead: 'Lead', worker: 'Worker', reviewer: 'Reviewer' }[role] ?? role
}

function decisionName(d?: string): string {
  return { approve: '批准', changes: '要求修改', wait: '等待外部条件', invite: '评审邀请', reset: '设计重置' }[
    d ?? ''
  ] ?? (d || '未知结论')
}

// Shape validation before rendering: every field the UI reads must be of
// the expected type and belong to the exact queried scope; anything else
// clears the old data instead of rendering it.
function validReport(rep: CollabReport, project: string, issue: string): boolean {
  if (!rep || typeof rep !== 'object' || Array.isArray(rep)) return false
  if (rep.project !== project || rep.issue !== issue) return false
  if (!Array.isArray(rep.members)) return false
  const rv = rep.review
  if (!rv || typeof rv !== 'object') return false
  if (!Array.isArray(rv.rounds) || typeof rv.ready !== 'boolean') return false
  return true
}
