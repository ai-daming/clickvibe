import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../api/client'
import type { OpsLocateTarget } from './ops/contracts'
import CollabDelivery from './replay/CollabDelivery'
import CollabMembers from './replay/CollabMembers'
import CollabRecords from './replay/CollabRecords'
import CollabReview from './replay/CollabReview'
import CollabSummary from './replay/CollabSummary'
import CollabTeamChat from './replay/CollabTeamChat'
import CollabTimeline from './replay/CollabTimeline'
import type { ReplayReport } from './replay/contracts'
import { parseReplayReport } from './replay/parse'
import { logTarget, usageTarget } from './replay/locateTargets'
import { useReplayTimeline } from './replay/useReplayTimeline'
import { LocateBtn, Note } from './replay/ui'

// CollabView reads GET /api/logs/collaboration?project=&issue= and, while
// the issue runs (active_session present), subscribes to SSE
// GET /api/events/stream. type=update merges bursts (1s window) into one
// refetch, type=ping only proves liveness; 45s of total silence, a failed
// connection, a broken stream or an unsupported environment all degrade to
// a 15s polling fallback. Late responses from a superseded scope are
// discarded by generation counter — they can never cross conversations.
//
// Issue #646: the view renders the recorded collaboration/review facts
// through replay-specific sections (members & rounds, round-by-round
// review, delivery/approval/receipt facts, timing semantics) and offers an
// optional cross-entry locate (logs / usage). The issue timeline reads
// /api/logs only on demand; its failure, cancellation or archive gaps stay
// isolated to that section.
const MERGE_MS = 1000
const SILENCE_MS = 45000
const POLL_MS = 15000
const FETCH_TIMEOUT_MS = 12000

export type StreamMode = 'connecting' | 'connected' | 'polling'

interface Props {
  project: string
  issue: string
  /** Optional cross-entry locate: jump to logs or model usage. */
  onLocate?: (target: OpsLocateTarget) => void
}

export default function CollabView(props: Props) {
  return <ScopedCollabView key={JSON.stringify([props.project, props.issue])} {...props} />
}

function ScopedCollabView({ project, issue, onLocate }: Props) {
  const [report, setReport] = useState<ReplayReport | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [mode, setMode] = useState<StreamMode>('connecting')
  const timeline = useReplayTimeline(project, issue)

  const gen = useRef(0)
  const merged = useRef<ReturnType<typeof setTimeout> | null>(null)

  const load = useCallback(
    async () => {
      const mine = ++gen.current
      const ctrl = new AbortController()
      const timer = setTimeout(() => ctrl.abort(), FETCH_TIMEOUT_MS)
      try {
        const rep = await apiGet<unknown>(
          `/api/logs/collaboration?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`,
          { signal: ctrl.signal },
        )
        clearTimeout(timer)
        if (mine !== gen.current) return
        const parsed = parseReplayReport(rep, project, issue)
        if (!parsed) {
          setError('协作记录数据异常，无法读取本次结果')
          return
        }
        setReport(parsed)
        setError(null)
      } catch (err) {
        clearTimeout(timer)
        if (mine !== gen.current) return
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
    void load()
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
      poll = setInterval(() => void load(), POLL_MS)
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
          merged.current = setTimeout(() => void load(), MERGE_MS)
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
          项目 {project} · 工单 #{issue} · 协作记录读取失败：{error}。协作记录暂不可用，交付回执暂不可用，请重试。
        </div>
        <button
          type="button"
          onClick={() => {
            setError(null)
            void load()
          }}
          className="rounded-lg border border-line px-3 py-1 text-sm"
        >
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
    <div className="space-y-4 text-sm" data-testid="collab-view">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">
          工单复盘 · {report.project} #{report.issue}
        </h2>
        <LocateBtn
          label="查看本工单日志"
          target={logTarget(report.project, report.issue, {})}
          onLocate={onLocate}
        />
        <LocateBtn
          label="查看本工单模型用量"
          target={usageTarget(report.project, report.issue)}
          onLocate={onLocate}
        />
      </div>

      <div className="text-xs text-inkMuted" data-testid="collab-mode">
        {modeText}
        {report.latest_event
          ? ` · 最近事件：${report.latest_event.kind || '类型未记录'} · ${report.latest_event.agent || '执行者未记录'}`
          : ''}
      </div>

      {error && (
        <div role="alert" className="flex flex-wrap items-center gap-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <span>刷新协作记录失败 · {project} #{issue} · {error}。保留上次已读取的记录。</span>
          <button type="button" onClick={() => void load()} className="rounded border border-line px-2 py-1 text-xs">
            重试刷新协作记录
          </button>
        </div>
      )}

      {report.notes.length > 0 && (
        <Note tone="warn" testId="collab-notes">
          部分可选记录字段异常，已按分区隔离：{report.notes.join('；')}
        </Note>
      )}

      <CollabRecords report={report} timeline={timeline} onLocate={onLocate} />

      <CollabSummary report={report} range={timeline.range} timelineStatus={timeline.state.status} />

      <CollabMembers report={report} onLocate={onLocate} />

      <CollabTeamChat report={report} />

      <CollabReview report={report} onLocate={onLocate} />

      <CollabDelivery report={report} onLocate={onLocate} />

      <CollabTimeline
        project={report.project}
        issue={report.issue}
        state={timeline.state}
        range={timeline.range}
        onLoad={timeline.refresh}
        onLoadOlder={timeline.loadOlder}
        onCancel={timeline.cancel}
        onLocate={onLocate}
      />
    </div>
  )
}
