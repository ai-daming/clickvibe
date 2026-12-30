import { RefreshCw } from 'lucide-react'
import { useCallback, useEffect, useRef, useState, type ComponentType } from 'react'
import { apiGet } from '../../api/client'
import AuditPreservationSection from './AuditPreservationSection'
import { RUNTIME_SUBVIEWS, type OpsViewProps, type RuntimeSubview, type RuntimeViewProps } from './contracts'
import ProjectQueue from './ProjectQueue'
import RunnerTeamSection from './RunnerTeamSection'
import RuntimeChannels from './RuntimeChannels'
import RuntimeOverview from './RuntimeOverview'
import RuntimeProjects, { QueueRows } from './RuntimeProjects'
import { normalizeStatus, type RuntimeStatus } from './runtimeModel'

const STATUS_VIEWS: Record<RuntimeSubview['id'], ComponentType<RuntimeViewProps>> = {
  runtime: RuntimeOverview,
  'runner-team': RunnerTeamSection,
  'project-runtime': RuntimeProjects,
  channels: RuntimeChannels,
  audit: AuditPreservationSection,
}

// 运行态: the read-only system overview backed by GET /api/status. Every
// read goes through apiGet (cache: 'no-store') and its redacted error
// contract; failures clear the old snapshot and show a local error with a
// retry entry instead of leaking the server body. Polling runs every 10s
// while the view is mounted and the document is visible, pauses when hidden,
// and refreshes immediately on becoming visible again. A generation ticket
// makes late responses from an earlier request or unmount inert.

const REFRESH_MS = 10_000
const STATUS_AREAS = {
  'runner-team': ['runners', 'teams', 'project_tasks'],
  'project-runtime': ['projects', 'teams'],
  channels: ['channels'],
  audit: ['audit'],
} as const

export default function OpsRuntime({
  lockedProject,
  projects,
  project,
  onProjectChange,
  onOpenIssue,
  onLocate,
  onEntryRequest,
  page = RUNTIME_SUBVIEWS[0],
}: OpsViewProps & { page?: RuntimeSubview }) {
  const title = lockedProject ? '合并队列' : page.label
  const StatusView = STATUS_VIEWS[page.id]
  const [status, setStatus] = useState<RuntimeStatus | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [meta, setMeta] = useState('')
  const [refreshAt, setRefreshAt] = useState<number | null>(null)
  const gen = useRef(0)
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // Issue #1084: a failed refresh keeps the last valid snapshot on screen
  // (no flash-to-zero) and marks the meta as stale instead of clearing the
  // view. The ref mirrors the latest snapshot and its update time so the
  // async load closure never reads stale state.
  const lastGood = useRef<{ status: RuntimeStatus; meta: string } | null>(null)
  // Issue #982: only the Runner 与 Team page opts into project_tasks; the
  // query is read at request time through a ref so switching tabs keeps
  // reusing the shared snapshot without an extra status read.
  const pageRef = useRef(page.id)
  pageRef.current = page.id
  // Whether the current snapshot (or the in-flight read) was requested with
  // the opt-in query. Switching to Runner 与 Team with a plain snapshot still
  // shows the shared data and requests the overview immediately instead of
  // waiting for the next 10s poll.
  const optedIn = useRef(false)

  const clearTimer = useCallback(() => {
    if (timer.current) {
      clearTimeout(timer.current)
      timer.current = null
    }
  }, [])

  const load = useCallback(async () => {
    clearTimer()
    setRefreshAt(null)
    const mine = ++gen.current
    optedIn.current = pageRef.current === 'runner-team'
    try {
      const raw = await apiGet<unknown>(
        pageRef.current === 'runner-team' ? '/api/status?project_tasks=1' : '/api/status',
      )
      if (mine !== gen.current || document.hidden) return
      const next = normalizeStatus(raw)
      if (!next) {
        // Malformed payload: keep the last valid snapshot when one exists;
        // a first failed load has nothing to retain and stays empty.
        if (lastGood.current) {
          setError('GET /api/status 运行态数据异常，保留最近有效数据。')
          setMeta(`${lastGood.current.meta} · 刷新失败，显示最近有效数据`)
        } else {
          setStatus(null)
          setError('GET /api/status 运行态数据异常，未获得有效运行态数据。')
          setMeta('未显示运行态数据。')
        }
      } else {
        const goodMeta = `更新于 ${new Date().toLocaleTimeString()}`
        lastGood.current = { status: next, meta: goodMeta }
        setStatus(next)
        setError(null)
        setMeta(goodMeta)
      }
    } catch (err) {
      if (mine !== gen.current || document.hidden) return
      const message = err instanceof Error
        ? `运行态读取失败：${err.message}（GET /api/status）`
        : '运行态读取失败（GET /api/status）'
      // Refresh failure over a known-good snapshot: keep showing it and
      // mark it stale; only a first-load failure leaves the view empty.
      if (lastGood.current) {
        setError(message)
        setMeta(`${lastGood.current.meta} · 刷新失败，显示最近有效数据`)
      } else {
        setStatus(null)
        setError(message)
        setMeta('未显示运行态数据。')
      }
    } finally {
      if (mine === gen.current && !document.hidden) {
        setRefreshAt(Date.now() + REFRESH_MS)
        timer.current = setTimeout(() => {
          timer.current = null
          void load()
        }, REFRESH_MS)
      }
    }
  }, [clearTimer])

  useEffect(() => {
    const onVisibility = () => {
      if (document.hidden) {
        gen.current++
        clearTimer()
        setRefreshAt(null)
        return
      }
      void load()
    }
    document.addEventListener('visibilitychange', onVisibility)
    void load()
    return () => {
      document.removeEventListener('visibilitychange', onVisibility)
      gen.current++
      clearTimer()
    }
  }, [load, clearTimer])

  useEffect(() => {
    // Entering Runner 与 Team with a snapshot that was not read with the
    // project_tasks opt-in (or while a plain read is still in flight) issues
    // the opt-in read right away; load's generation ticket retires the
    // superseded request and the visibility pause/race handling stays intact.
    // While the document is hidden no request is issued; the visibility
    // handler issues the opt-in read when the page becomes visible again.
    if (page.id === 'runner-team' && !optedIn.current && !document.hidden) void load()
  }, [page.id, load, clearTimer])

  const selected = lockedProject ? status?.projects.find(p => p.name === project) : undefined
  const problems = status?.problems
  const warnings = !problems || lockedProject
    ? []
    : page.id === 'runtime'
      ? Object.values(problems).flat()
      : STATUS_AREAS[page.id].flatMap(area => problems[area] ?? [])
  return (
    <section aria-label={title} className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">{title}</h2>
        {selected && !selected.queue_error && !selected.queue_partial && (
          <span className="rounded-md bg-surface px-2 py-0.5 text-sm font-medium tabular-nums text-inkMuted">
            {selected.queue.length}
          </span>
        )}
        {!lockedProject && (
          <span className="text-xs tabular-nums text-inkMuted" data-testid="runtime-meta">
            {meta}
            {refreshAt !== null && <RefreshCountdown key={refreshAt} deadline={refreshAt} />}
          </span>
        )}
        {!lockedProject && page.id === 'project-runtime' && (
          <label className="flex min-w-0 max-w-full items-center gap-1 text-xs text-inkMuted">
            <span className="shrink-0">项目</span>
            <select
              aria-label="系统项目筛选"
              value={project}
              onChange={(event) => onProjectChange(event.target.value)}
              className="min-w-0 rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
            >
              <option value="">全部项目</option>
              {projects.map((name) => <option key={name} value={name}>{name}</option>)}
            </select>
          </label>
        )}
        <button
          type="button"
          onClick={() => void load()}
          aria-busy={refreshAt === null}
          aria-label={lockedProject ? '刷新合并队列' : '手动刷新运行态'}
          className="ml-auto flex cursor-pointer items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
        >
          {lockedProject && <RefreshCw size={14} />}
          {refreshAt === null ? '刷新中…' : '刷新'}
        </button>
      </div>
      {error && (
        <div
          role="alert"
          data-testid="runtime-error"
          className="flex flex-wrap items-center gap-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger"
        >
          <span>{error}</span>
          {lockedProject && (
            <span data-testid="runtime-queue-error-scope" className="break-words text-xs">
              项目 {project || '未指定'} 的合并队列读取范围：GET /api/status 项目列表（合并队列）。
            </span>
          )}
          <button
            type="button"
            onClick={() => void load()}
            className="rounded-md border border-danger/40 px-2 py-0.5 text-xs"
          >
            重试
          </button>
        </div>
      )}
      {warnings.length > 0 && (
        <div role="alert" className="space-y-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <div className="flex flex-wrap items-center gap-2">
            <span>GET /api/status {page.id === 'audit' ? '审计留证数据异常' : '部分状态不可用'}</span>
            <button
              type="button"
              onClick={() => void load()}
              className="rounded-md border border-danger/40 px-2 py-0.5 text-xs"
            >
              重试
            </button>
          </div>
          <ul className="list-disc space-y-1 pl-5 [overflow-wrap:anywhere]">
            {warnings.map((message, index) => <li key={index}>{message}</li>)}
          </ul>
        </div>
      )}
      {!status && !error && <p className="text-sm text-inkMuted">正在加载运行态…</p>}
      {!status && error && (
        <p className="text-sm text-inkMuted">
          未显示运行态数据，可点击重试。
          {/* Issue #1084 follow-up: the 前往系统与管理 shortcut stays reachable
              even when no snapshot has ever loaded on this page. */}
          {!lockedProject && page.id === 'runner-team' && onEntryRequest && (
            <button
              type="button"
              data-testid="runner-config-shortcut"
              onClick={() => onEntryRequest('system', 'runner-config')}
              className="ml-1 cursor-pointer rounded-lg border border-line px-2 py-0.5 text-xs hover:bg-surface"
            >
              前往系统与管理 →
            </button>
          )}
        </p>
      )}
      {status && (lockedProject ? (
        <>
          <ProjectQueue project={selected} projectName={project}>
            {selected && (
              <QueueRows
                entries={selected.queue}
                source={{ project: selected.name, onOpenIssue }}
              />
            )}
          </ProjectQueue>
          <p className="text-xs text-inkMuted" data-testid="runtime-meta">{meta}</p>
          <p className="text-xs text-inkMuted" data-testid="runtime-queue-note">
            队列只表示当前合并顺序；进入工单后点“协作记录”核对交付（已批准、等待合并、实际合入和平台回执），队列中没有记录不等于已合入。
          </p>
        </>
      ) : <StatusView status={status} project={project} onOpenIssue={onOpenIssue} onLocate={onLocate} onEntryRequest={onEntryRequest} />)}
    </section>
  )
}

// Keep the one-second updates local so large project and team lists stay idle.
function RefreshCountdown({ deadline }: { deadline: number }) {
  const [seconds, setSeconds] = useState(() => Math.ceil((deadline - Date.now()) / 1000))
  useEffect(() => {
    const tick = setInterval(() => {
      setSeconds(Math.ceil((deadline - Date.now()) / 1000))
    }, 1000)
    return () => clearInterval(tick)
  }, [deadline])
  return seconds > 0 ? <> · {seconds} 秒后自动刷新</> : null
}
