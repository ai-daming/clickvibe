import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet, apiPost } from '../../api/client'
import type { LogAttachmentView, LogEventView, LogGapView, LogsResponse } from '../../api/types'
import CollabView from '../CollabView'
import LogList from './LogList'
import { describeLocate, locateToLogFilters, type LogLocate } from './locate'
import {
  buildQuery,
  describeLogScope,
  EMPTY_FILTERS,
  nextComplete,
  readErrorText,
  unmappedLocate,
  validateLogFilters,
  withCursor,
  type LogFilters,
} from './logQueryModel'
import type { OpsViewProps } from './contracts'

// 原始日志 view (issue #628): GET /api/logs with the project / issue /
// profile / kind / agent / session / since / until / limit filters, NDJSON
// export through /api/logs/export, per-artifact long-term keep through
// POST /api/logs/artifact/pin, and the collaboration & review replay
// opened by project+issue (closed historical issues included) by
// reusing the shared CollabView. Every read rides apiGet's no-store and
// redacted-error contract; the export download issues its own no-store
// fetch because the payload is NDJSON, not JSON. All rendering goes
// through React text nodes — no raw HTML injection anywhere.
//
// Issue #646: this view reads through the index path (page=1), so the
// response carries next_cursor/coverage/complete/incomplete: pagination
// appends with the opaque cursor, an explicit false `complete` renders the
// unscanned gaps (a partial result never pretends to be complete — gaps
// accumulate across pages, never dropped), and a canceled mid-scan request
// surfaces as its own cancelled wording. The additive locate filters
// (call/model/provider/to/result/pr/commit/candidate/digest/delegation/
// message_id/q) map into the same query. The shell owns cross-entry
// navigation: `initialLocate` seeds one search on mount, `initialCollab`
// opens the inline replay, and every row locate is passed straight back
// through `onLocate` — this list never re-fires a query from a row click.


export default function OpsLogs({
  projects,
  project,
  onProjectChange,
  lockedProject,
  onOpenIssue,
  onLocate,
  initialLocate,
  initialCollab,
}: OpsViewProps) {
  const [filters, setFilters] = useState<LogFilters>(() => ({
    ...EMPTY_FILTERS,
    ...locateToLogFilters(initialLocate ?? {}),
  }))
  // The incoming locate is kept locally so changing the project can drop
  // the no-longer-applicable targeting banner/filters in this view itself.
  const [locateInfo, setLocateInfo] = useState<LogLocate | null>(() => initialLocate ?? null)
  const [query, setQuery] = useState<string | null>(null)
  const [queryScope, setQueryScope] = useState('')
  const [errorScope, setErrorScope] = useState('')
  const [events, setEvents] = useState<LogEventView[]>([])
  const [error, setError] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)
  const [exportError, setExportError] = useState<string | null>(null)
  const [pinBanner, setPinBanner] = useState<{ ok: boolean; text: string } | null>(null)
  // The shell can land here with a collab target (from the usage entry or
  // a cross-half replay jump): open the inline replay for that project+issue
  // on mount, closed historical issues included. Consumed once — the shell
  // remounts this view for a new target.
  const [collab, setCollab] = useState<{ project: string; issue: string } | null>(
    () => initialCollab ?? null,
  )
  const [nextCursor, setNextCursor] = useState<string | null>(null)
  const [complete, setComplete] = useState<boolean | null>(null)
  const [gaps, setGaps] = useState<LogGapView[]>([])
  const [coverageThrough, setCoverageThrough] = useState<string>('')
  const [loadingMore, setLoadingMore] = useState(false)
  const [exportWarn, setExportWarn] = useState<string | null>(null)
  const gen = useRef(0)

  // A locate handed in by another entry (global logs / single issue /
  // usage) pre-fills the filters; run one search on mount for it. A collab
  // scope resolved by the shell opens the replay panel directly.
  const located = useRef(initialLocate ?? null)
  useEffect(() => {
    if (initialCollab) setCollab(initialCollab)
    if (located.current) {
      located.current = null
      void search()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const setFilter = (key: keyof LogFilters) => (raw: string) =>
    setFilters((f) => ({ ...f, [key]: raw }))

  // A shared-project change must not silently keep a replay (or a locate's
  // auto-search filters) scoped to another project: close a foreign replay,
  // drop the inherited filters once, and clear the previous query result —
  // its pagination cursor and gaps belong to another scope and an old
  // in-flight response must never bleed into the new project's view. No
  // fetch happens here — the next search is user-initiated, so switching
  // projects never re-fires the old locate.
  const scopeRef = useRef(project)
  useEffect(() => {
    if (scopeRef.current === project) return
    scopeRef.current = project
    gen.current += 1 // invalidate any in-flight page/search of the old scope
    setCollab((c) => (c && c.project !== project ? null : c))
    setLocateInfo(null)
    setFilters(() => ({ ...EMPTY_FILTERS }))
    setQuery(null)
    setQueryScope('')
    setErrorScope('')
    setEvents([])
    setNextCursor(null)
    setComplete(null)
    setGaps([])
    setCoverageThrough('')
    setError(null)
    setLoading(false)
    setLoadingMore(false)
    setExportError(null)
    setExportWarn(null)
    setPinBanner(null)
  }, [project])

  const projectMissing = Boolean(lockedProject && !project)

  const search = useCallback(async () => {
    const mine = ++gen.current
    const scopeDesc = describeLogScope(project, filters)
    const invalid = projectMissing
      ? '当前项目不可用，无法按项目查询日志。'
      : validateLogFilters(project, filters)
    const q = buildQuery(project, filters)
    const base = q ? `${q}&page=1` : 'page=1'
    // A new query starts from a clean result: the previous page set,
    // cursor, gaps and coverage belong to the old selection and never mix
    // with the incoming one, even while the new request is in flight.
    setLoading(!invalid)
    setLoadingMore(false)
    setQuery(null)
    setQueryScope('')
    setEvents([])
    setNextCursor(null)
    setComplete(null)
    setGaps([])
    setCoverageThrough('')
    setError(invalid)
    setErrorScope(invalid ? scopeDesc : '')
    setExportError(null)
    setExportWarn(null)
    setPinBanner(null)
    if (invalid) return
    try {
      const page = await apiGet<LogsResponse>(`/api/logs?${base}`)
      if (mine !== gen.current) return
      setQuery(base)
      setQueryScope(scopeDesc)
      setEvents(page.events ?? [])
      setNextCursor(page.next_cursor || null)
      setComplete(nextComplete(null, page))
      setGaps(page.incomplete ?? [])
      setCoverageThrough(page.coverage?.through || '')
      setErrorScope('')
    } catch (err) {
      if (mine !== gen.current) return
      setQuery(null)
      setQueryScope('')
      setEvents([]) // a failed, canceled or empty search never leaves stale rows behind
      setNextCursor(null)
      setComplete(null)
      setGaps([])
      setCoverageThrough('')
      setError(readErrorText(err))
      setErrorScope(scopeDesc)
    } finally {
      if (mine === gen.current) setLoading(false)
    }
  }, [project, filters, projectMissing])

  // Append the next index page with the opaque cursor. The cursor is bound
  // to the exact filter fingerprint server-side; a mismatching cursor is a
  // redacted 400 and the failure is surfaced without corrupting the pages
  // already shown. Gaps accumulate: a gap reported for an earlier page is
  // never dropped just because a later page came back complete. A new
  // search or project switch bumps `gen`, so an old page response can never
  // append into the new scope.
  const loadMore = useCallback(async () => {
    if (!query || !nextCursor) return
    const mine = ++gen.current
    setLoadingMore(true)
    setError(null)
    try {
      const page = await apiGet<LogsResponse>(
        `/api/logs?${withCursor(query, nextCursor)}`,
      )
      if (mine !== gen.current) return
      setEvents((prev) => [...prev, ...(page.events ?? [])])
      setNextCursor(page.next_cursor || null)
      setComplete((prev) => nextComplete(prev, page))
      setGaps((prev) => {
        const seen = new Set(prev.map((g) => `${g.scope}\u0000${g.reason}`))
        const fresh = (page.incomplete ?? []).filter((g) => !seen.has(`${g.scope}\u0000${g.reason}`))
        return fresh.length > 0 ? [...prev, ...fresh] : prev
      })
      if (page.coverage?.through) setCoverageThrough(page.coverage.through)
    } catch (err) {
      if (mine !== gen.current) return
      setError(`${readErrorText(err)}（上方已加载的记录仍保留，更早记录未完整读取）`)
      setErrorScope(queryScope || describeLogScope(project, filters))
    } finally {
      if (mine === gen.current) setLoadingMore(false)
    }
  }, [query, nextCursor, queryScope, project, filters])

  const exportNDJSON = useCallback(async () => {
    // The export rides the index path (page=1, no cursor) with the exact
    // same filter fingerprint as one query would. It reflects the CURRENT
    // form, so when the form has drifted from the last queried list the
    // banner states the scope explicitly instead of claiming the download
    // matches the list above. A `complete: false` export says so without
    // pretending its gaps equal the list's gaps.
    const q0 = buildQuery(project, filters)
    const q = q0 ? `${q0}&page=1` : 'page=1'
    const scopeDesc = describeLogScope(project, filters)
    setExportError(null)
    setExportWarn(null)
    setPinBanner(null)
    if (projectMissing) {
      setExportError('当前项目不可用，无法按项目导出日志。')
      return
    }
    if (query !== null && q !== query) {
      setExportWarn(`导出按当前表单条件执行，可能与上方列表的查询范围不同（导出范围：${scopeDesc}）`)
    }
    let res: Response
    try {
      res = await fetch(`/api/logs/export?${q}`, {
        cache: 'no-store',
        headers: { Accept: 'application/x-ndjson' },
        signal: AbortSignal.timeout(30_000),
      })
    } catch (err) {
      if (err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
        setExportError(`导出超时，请检查网络后重试（导出范围：${scopeDesc}）`)
      } else {
        setExportError(`网络异常，请检查网络连接后重试（导出范围：${scopeDesc}）`)
      }
      return
    }
    if (!res.ok) {
      // The error body is never read: the local wording keeps the failure
      // redacted the same way apiFetch does for JSON reads.
      void res.body?.cancel().catch(() => {})
      setExportError(`导出失败（${res.status}），请稍后重试（导出范围：${scopeDesc}）`)
      return
    }
    try {
      if (res.headers.get('X-ClickVibe-Logs-Complete') === 'false') {
        setExportWarn((prev) =>
          prev
            ? `${prev}；导出未覆盖全部范围，本文件不代表完整查询`
            : `导出未覆盖全部范围，本文件不代表完整查询（导出范围：${scopeDesc}）`,
        )
      }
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
      setExportError(`导出失败，请稍后重试（导出范围：${scopeDesc}）`)
    }
  }, [project, filters, query, projectMissing])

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

  const resetFilters = useCallback(() => {
    gen.current += 1
    setFilters(() => ({ ...EMPTY_FILTERS }))
    setLocateInfo(null)
    setQuery(null)
    setQueryScope('')
    setEvents([])
    setNextCursor(null)
    setComplete(null)
    setGaps([])
    setCoverageThrough('')
    setError(null)
    setErrorScope('')
    setLoading(false)
    setLoadingMore(false)
    setExportError(null)
    setExportWarn(null)
    setPinBanner(null)
  }, [])

  const canCollab = Boolean(project && filters.issue.trim())

  return (
    <section aria-label="原始日志" className="space-y-4">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
        <h2 className="text-base font-semibold">原始日志</h2>
        <span className="text-xs text-inkMuted" data-testid="logs-scope">
          {lockedProject
            ? `项目观察 · 当前项目：${project || '未选择'}`
            : `系统与管理 · 来源：${project || '全部项目'}`}
        </span>
      </div>

      {projectMissing && !error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          当前项目不可用，无法按项目查询或导出日志。
        </div>
      )}

      <form
        aria-label="日志筛选"
        className="flex flex-wrap items-end gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          void search()
        }}
      >
        <label className="text-sm">
          {lockedProject ? '当前项目' : '来源项目'}
          <select
            aria-label="日志项目筛选"
            value={project}
            disabled={lockedProject}
            onChange={(e) => onProjectChange(e.target.value)}
            className="ml-1 max-w-full rounded-md border border-line bg-surface px-2 py-1 text-sm"
          >
            {lockedProject ? (
              project ? (
                <option value={project}>{project}</option>
              ) : (
                <option value="">未选择项目</option>
              )
            ) : (
              <>
                <option value="">全部项目</option>
                {projects.map((p) => (
                  <option key={p} value={p}>
                    {p}
                  </option>
                ))}
              </>
            )}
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
            ['until', '截止时间', 'RFC3339'],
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
              className="ml-1 w-40 max-w-full rounded-md border border-line bg-surface px-2 py-1 text-sm"
            />
          </label>
        ))}
        <details className="text-sm">
          <summary className="cursor-pointer text-inkMuted">更多定位条件</summary>
          <div className="mt-2 flex flex-wrap items-end gap-2">
            {(
              [
                ['call', '调用 ID', ''],
                ['model', '模型', ''],
                ['provider', '供应商', ''],
                ['to', '目标 (to)', ''],
                ['result', '结果', ''],
                ['pr', 'PR', ''],
                ['commit', 'Commit', ''],
                ['candidate', '候选 SHA', ''],
                ['digest', '原件 digest', ''],
                ['delegation', '派工轮次 (delegation)', ''],
                ['messageId', '消息 ID', ''],
                ['q', '正文搜索', '需配合工单号或项目范围'],
              ] as [keyof LogFilters, string, string][]
            ).map(([key, label, placeholder]) => (
              <label key={key} className="text-sm">
                {label}
                <input
                  aria-label={`日志${label}筛选`}
                  value={filters[key]}
                  placeholder={placeholder}
                  onChange={(e) => setFilter(key)(e.target.value)}
                  className="ml-1 w-40 max-w-full rounded-md border border-line bg-surface px-2 py-1 text-sm"
                />
              </label>
            ))}
          </div>
        </details>
        <button
          type="submit"
          aria-label="查询日志"
          aria-busy={loading}
          disabled={projectMissing}
          className="rounded-md bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
        >
          {loading ? '查询中…' : '查询日志'}
        </button>
        <button
          type="button"
          className="rounded-md border border-line px-3 py-1 text-sm"
          onClick={resetFilters}
        >
          重置筛选
        </button>
        <button
          type="button"
          disabled={projectMissing}
          className="rounded-md border border-line px-3 py-1 text-sm disabled:opacity-50"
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
        {onLocate && (
          <button
            type="button"
            className="rounded-md border border-line px-3 py-1 text-sm"
            title="带着当前项目/工单/Agent/模型条件打开模型用量视图"
            onClick={() =>
              onLocate({
                view: 'usage',
                locate: {
                  project: project || undefined,
                  issue: filters.issue.trim() || undefined,
                  agent: filters.agent.trim() || undefined,
                  model: filters.model.trim() || undefined,
                },
              })
            }
          >
            跳到模型用量
          </button>
        )}
      </form>

      {locateInfo && (
        <div className="space-y-1">
          <p className="text-sm text-inkMuted">
            定位：{describeLocate(locateInfo)}
            {unmappedLocate(locateInfo).length > 0 &&
              `（${unmappedLocate(locateInfo).join('、')} 仅作定位展示，不作为筛选参数）`}
          </p>
          <p className="text-xs text-inkMuted">
            来源定位按实际可查询字段生效；切换项目会清除该定位。
          </p>
        </div>
      )}

      {error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          <p>{error}</p>
          {errorScope && (
            <p className="mt-1 text-xs">请求 GET /api/logs · 查询范围：{errorScope}</p>
          )}
        </div>
      )}
      {exportError && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {exportError}
        </div>
      )}
      {exportWarn && (
        <div role="status" className="rounded-lg bg-surfaceRaised px-3 py-2 text-sm">
          {exportWarn}
        </div>
      )}
      {complete === false && (
        <div role="status" className="rounded-lg bg-surfaceRaised px-3 py-2 text-sm">
          <p>本结果未覆盖全部范围，以下部分未被扫描，不代表完整查询：</p>
          <ul className="mt-1 list-disc pl-5 text-inkMuted">
            {gaps.map((g, i) => (
              <li key={i}>
                {g.scope || '未知范围'}
                {(g.from || g.to) && `（${g.from || '未知'} – ${g.to || '未知'}）`}
                ：{g.reason || '原因未知'}
              </li>
            ))}
          </ul>
          <p className="mt-1 text-xs text-inkMuted">
            结果与导出仅含可读范围，未覆盖范围不代表没有执行。
          </p>
        </div>
      )}
      {coverageThrough && (
        <p className="text-xs text-inkMuted">索引覆盖至 {coverageThrough}</p>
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
            <CollabView
              key={`${collab.project}#${collab.issue}`}
              project={collab.project}
              issue={collab.issue}
              onLocate={onLocate}
            />
          </div>
        </details>
      )}

      {query !== null && queryScope && (
        <p className="text-xs text-inkMuted" data-testid="logs-query-scope">
          当前查询范围：{queryScope}
        </p>
      )}

      {query !== null && events.length === 0 && !error && (
        <div className="space-y-1 text-sm text-inkMuted">
          <p>没有符合条件的日志。</p>
          <p className="text-xs">
            以上仅为当前查询范围的结果，不代表该范围内没有执行记录。
            {locateInfo && ' 精确定位未命中，请核对来源条件或重置筛选后查看可定位范围。'}
          </p>
        </div>
      )}

      {query !== null && nextCursor && (
        <button
          type="button"
          className="rounded-md border border-line px-3 py-1 text-sm disabled:opacity-50"
          disabled={loadingMore}
          onClick={() => void loadMore()}
        >
          {loadingMore ? '加载中…' : '加载更早的记录'}
        </button>
      )}

      <LogList
        events={events}
        onPin={pin}
        onOpenIssue={onOpenIssue}
        onLocate={
          onLocate
            ? (locate) => {
                // Cross-entry drill-down goes through the shell and back as
                // a fresh initialLocate — the shell remounts this view and
                // exactly one query runs for it. This list never mutates its
                // own filters from a row click, so no second in-flight
                // query can race the shell's.
                onLocate({ view: 'logs', locate })
              }
            : undefined
        }
      />
    </section>
  )
}
