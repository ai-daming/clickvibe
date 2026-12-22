import { useCallback, useRef, useState } from 'react'
import { apiGet, apiPost } from '../../api/client'
import type { LogAttachmentView, LogEventView, LogsResponse } from '../../api/types'
import CollabView from '../CollabView'
import type { OpsViewProps } from './contracts'

// 原始日志 view (issue #628): GET /api/logs with the project / issue /
// profile / kind / agent / session / since / limit filters, NDJSON export
// through /api/logs/export, per-artifact long-term keep through
// POST /api/logs/artifact/pin, and the collaboration & review replay
// opened by project+issue (closed historical issues included) by
// reusing the shared CollabView. Every read rides apiGet's no-store and
// redacted-error contract; the export download issues its own no-store
// fetch because the payload is NDJSON, not JSON. All rendering goes
// through React text nodes — no raw HTML injection anywhere.

/** The text filters this view exposes on top of the shared project filter. */
interface LogFilters {
  issue: string
  profile: string
  kind: string
  agent: string
  session: string
  since: string
  limit: string
}

const EMPTY_FILTERS: LogFilters = {
  issue: '',
  profile: '',
  kind: '',
  agent: '',
  session: '',
  since: '',
  limit: '',
}

/** One snapshot of the filters, serialized for both the list and the export. */
function buildQuery(project: string, f: LogFilters): string {
  const v = new URLSearchParams()
  const put = (key: string, raw: string) => {
    const val = raw.trim()
    if (val) v.set(key, val)
  }
  put('project', project)
  put('issue', f.issue)
  put('profile', f.profile)
  put('kind', f.kind)
  put('agent', f.agent)
  put('session', f.session)
  put('since', f.since)
  put('limit', f.limit)
  return v.toString()
}

export default function OpsLogs({ projects, project, onProjectChange, onOpenIssue }: OpsViewProps) {
  const [filters, setFilters] = useState<LogFilters>(EMPTY_FILTERS)
  const [query, setQuery] = useState<string | null>(null)
  const [events, setEvents] = useState<LogEventView[]>([])
  const [error, setError] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)
  const [exportError, setExportError] = useState<string | null>(null)
  const [pinBanner, setPinBanner] = useState<{ ok: boolean; text: string } | null>(null)
  const [collab, setCollab] = useState<{ project: string; issue: string } | null>(null)
  const gen = useRef(0)

  const setFilter = (key: keyof LogFilters) => (raw: string) =>
    setFilters((f) => ({ ...f, [key]: raw }))

  const search = useCallback(async () => {
    const mine = ++gen.current
    const q = buildQuery(project, filters)
    setLoading(true)
    setError(null)
    setExportError(null)
    setPinBanner(null)
    try {
      const page = await apiGet<LogsResponse>(`/api/logs?${q}`)
      if (mine !== gen.current) return
      setQuery(q)
      setEvents(page.events ?? [])
    } catch (err) {
      if (mine !== gen.current) return
      setQuery(null)
      setEvents([]) // a failed or empty search never leaves stale rows behind
      setError(err instanceof Error ? err.message : '读取日志失败')
    } finally {
      if (mine === gen.current) setLoading(false)
    }
  }, [project, filters])

  const exportNDJSON = useCallback(async () => {
    const q = buildQuery(project, filters)
    setExportError(null)
    setPinBanner(null)
    let res: Response
    try {
      res = await fetch(`/api/logs/export?${q}`, {
        cache: 'no-store',
        headers: { Accept: 'application/x-ndjson' },
        signal: AbortSignal.timeout(30_000),
      })
    } catch {
      setExportError('网络异常，请检查网络连接后重试')
      return
    }
    if (!res.ok) {
      // The error body is never read: the local wording keeps the failure
      // redacted the same way apiFetch does for JSON reads.
      void res.body?.cancel().catch(() => {})
      setExportError(`导出失败（${res.status}），请稍后重试`)
      return
    }
    try {
      const blob = await res.blob()
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = 'clickvibe-logs.ndjson'
      document.body.appendChild(a)
      a.click()
      a.remove()
      URL.revokeObjectURL(url)
    } catch {
      setExportError('导出失败，请稍后重试')
    }
  }, [project, filters])

  const pin = useCallback(
    async (ev: LogEventView, att: LogAttachmentView, index: number) => {
      const projectScope = ev.project ?? project
      const issueScope = ev.issue ?? filters.issue.trim()
      setPinBanner(null)
      try {
        const v = new URLSearchParams({ digest: att.digest })
        if (projectScope) v.set('project', projectScope)
        if (issueScope) v.set('issue', issueScope)
        await apiPost(`/api/logs/artifact/pin?${v.toString()}`, {})
        setEvents((list) =>
          list.map((e, i) =>
            i !== index
              ? e
              : {
                  ...e,
                  attachments: e.attachments?.map((a) =>
                    a.digest === att.digest ? { ...a, pinned: true } : a,
                  ),
                },
          ),
        )
        setPinBanner({ ok: true, text: '已标记长期保留' })
      } catch (err) {
        setPinBanner({
          ok: false,
          text: err instanceof Error ? err.message : '标记长期保留失败',
        })
      }
    },
    [project, filters.issue],
  )

  const openCollab = useCallback(() => {
    const issue = filters.issue.trim()
    if (!project || !issue) return
    setCollab({ project, issue })
  }, [project, filters.issue])

  const canCollab = Boolean(project && filters.issue.trim())

  return (
    <section aria-label="原始日志" className="space-y-4">
      <h2 className="text-base font-semibold">原始日志</h2>

      <form
        aria-label="日志筛选"
        className="flex flex-wrap items-end gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          void search()
        }}
      >
        <label className="text-sm">
          项目
          <select
            aria-label="日志项目筛选"
            value={project}
            onChange={(e) => onProjectChange(e.target.value)}
            className="ml-1 rounded-md border border-line bg-surface px-2 py-1 text-sm"
          >
            <option value="">全部项目</option>
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
        {(
          [
            ['issue', '工单号', '如 628'],
            ['profile', 'Worker 档案 ID', ''],
            ['kind', '类型', ''],
            ['agent', 'Agent', ''],
            ['session', 'session', ''],
            ['since', '起始时间', 'RFC3339，如 2025-01-01T00:00:00Z'],
            ['limit', '条数', ''],
          ] as [keyof LogFilters, string, string][]
        ).map(([key, label, placeholder]) => (
          <label key={key} className="text-sm">
            {label}
            <input
              aria-label={`日志${label}筛选`}
              value={filters[key]}
              placeholder={placeholder}
              onChange={(e) => setFilter(key)(e.target.value)}
              className="ml-1 w-40 rounded-md border border-line bg-surface px-2 py-1 text-sm"
            />
          </label>
        ))}
        <button
          type="submit"
          className="rounded-md bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
          disabled={loading}
        >
          {loading ? '查询中…' : '查询日志'}
        </button>
        <button
          type="button"
          className="rounded-md border border-line px-3 py-1 text-sm"
          onClick={() => void exportNDJSON()}
        >
          导出 NDJSON
        </button>
        <button
          type="button"
          className="rounded-md border border-line px-3 py-1 text-sm disabled:opacity-50"
          disabled={!canCollab}
          title={canCollab ? '' : '需要先选择项目并填写工单号'}
          onClick={openCollab}
        >
          协作复盘
        </button>
      </form>

      {error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
      {exportError && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {exportError}
        </div>
      )}
      {pinBanner && (
        <div
          role="status"
          className={
            pinBanner.ok
              ? 'rounded-lg bg-surfaceRaised px-3 py-2 text-sm'
              : 'rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger'
          }
        >
          {pinBanner.text}
        </div>
      )}

      {collab && (
        <details open className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
          <summary className="cursor-pointer text-sm font-medium">
            协作与审查复盘 · {collab.project} #{collab.issue}
          </summary>
          <div className="mt-3">
            <CollabView key={`${collab.project}#${collab.issue}`} project={collab.project} issue={collab.issue} />
          </div>
        </details>
      )}

      {query !== null && events.length === 0 && !error && (
        <p className="text-sm text-inkMuted">没有符合条件的日志。</p>
      )}

      <ol aria-label="日志列表" className="space-y-2">
        {events.map((ev, i) => (
          <LogRow key={ev.id || `${ev.time}-${i}`} ev={ev} index={i} onPin={pin} onOpenIssue={onOpenIssue} />
        ))}
      </ol>
    </section>
  )
}

function LogRow({
  ev,
  index,
  onPin,
  onOpenIssue,
}: {
  ev: LogEventView
  index: number
  onPin: (ev: LogEventView, att: LogAttachmentView, index: number) => Promise<void>
  onOpenIssue: (project: string, issue: string) => void
}) {
  const scope = [ev.project, ev.issue].filter(Boolean).join(' #')
  return (
    <li className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        <span>{ev.time}</span>
        <span className="rounded bg-surface px-1.5 py-0.5 font-mono">{ev.kind}</span>
        <span>
          {ev.agent}
          {ev.role ? ` · ${ev.role}` : ''}
        </span>
        {scope && <span>{scope}</span>}
        {ev.session && <span className="font-mono">{ev.session}</span>}
        {ev.profile?.name && <span>档案：{ev.profile.name}</span>}
        {ev.project && ev.issue && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            onClick={() => onOpenIssue(ev.project as string, ev.issue as string)}
          >
            打开工单
          </button>
        )}
      </div>
      <p className="mt-1 whitespace-pre-wrap break-words text-sm">{ev.text}</p>
      {ev.text_omitted && (
        <p className="mt-1 text-xs text-inkMuted">正文过长已截断，完整内容请导出后查看。</p>
      )}
      {ev.attachments && ev.attachments.length > 0 && (
        <ul className="mt-2 space-y-1">
          {ev.attachments.map((att) => (
            <li key={att.digest} className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
              <span className="font-mono">附件 {att.digest.slice(0, 12)}</span>
              {att.kind && <span>{att.kind}</span>}
              {att.status && <span>{att.status}</span>}
              {att.pinned ? (
                <span className="text-ink">已长期保留</span>
              ) : (
                <button
                  type="button"
                  className="rounded border border-line px-2 py-0.5 hover:text-ink"
                  onClick={() => void onPin(ev, att, index)}
                >
                  置顶长期保留
                </button>
              )}
            </li>
          ))}
        </ul>
      )}
    </li>
  )
}
