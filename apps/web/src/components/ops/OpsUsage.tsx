import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { OpsViewProps } from './contracts'
import { describeLocate } from './locate'
import UsageDetailCard from './UsageDetailCard'
import UsageTable from './UsageTable'
import { UsageRequestError, fetchUsageReport } from './usageApi'
import { hasRequestEvidence, requestEvidenceTokens } from './runtimeUsageEvidence'
import type { CredentialSelectionView } from './usageRuntimeContract'
import {
  EMPTY_USAGE_FILTERS,
  USAGE_STATES,
  detailInRow,
  detailKey,
  gapWindowText,
  locateToUsageQuery,
  normalizeUsageReport,
  rowKey,
  selectedRowText,
  stateLabel,
  tokenText,
  usageQueryString,
  usageScopeText,
  validateUsageFilters,
  type UsageDetailView,
  type UsageFilters,
  type UsageReportView,
} from './usageModel'

// 模型用量 view (issue #646): GET /api/usage over the real protocol.
//
// Every read is no-store, cancellable mid-flight and bounded by a timeout;
// a failure or cancellation clears the previous result and never presents
// partial data as complete. Aggregate rows compare day/project/issue/
// channel/role/agent/device/CLI/provider/model with requests split into
// reported / true-zero / missing, nil token sums shown as unknown (never
// zero), cost buckets kept with their basis/source/pricing version, and
// bounded read gaps stated explicitly. A row drills down to the per-request
// details of the same response (including fallback-switch facts and the
// archived record/original anchors), without mounting a nested log list.
// Cross-entry locates: incoming UsageLocate fields prefill the real query
// parameters; outgoing Team records jump to the shell's log view, and
// private Intake records are handled by the owner-only archive component.

const FILTER_INPUTS: [keyof UsageFilters, string, string][] = [
  ['issue', '工单号', '如 628'],
  ['channel', '渠道', '如 web / feishu / team'],
  ['conversation', '会话', '私有会话 ID'],
  ['role', '角色', 'lead / worker / reviewer / intake'],
  ['agent', '成员', 'Agent / 成员 ID'],
  ['device', '设备', '设备标识'],
  ['cli', 'CLI', '如 codex / claude / pi'],
  ['provider', '供应商', '如 openai / anthropic'],
  ['model', '模型', '如 gpt-x'],
  ['date', '日期', 'YYYY-MM-DD（默认 UTC）'],
  ['timeZone', '时区', '如 Asia/Shanghai 或 +08:00'],
  ['limit', '条数', '默认全部'],
]

export default function OpsUsage({
  projects,
  project,
  onProjectChange,
  lockedProject,
  onOpenIssue,
  onLocate,
  initialLocate,
  evidence,
}: OpsViewProps & { evidence?: CredentialSelectionView[] }) {
  const [initial] = useState(() => locateToUsageQuery(initialLocate))
  const [filters, setFilters] = useState<UsageFilters>(() => ({
    ...EMPTY_USAGE_FILTERS,
    ...initial.filters,
  }))
  const [report, setReport] = useState<UsageReportView | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [status, setStatus] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)
  const [elapsed, setElapsed] = useState(0)
  const [hasQueried, setHasQueried] = useState(false)
  const [lastScope, setLastScope] = useState('')
  const [lastLimit, setLastLimit] = useState('')
  const [selectedRow, setSelectedRow] = useState<string | null>(null)
  const abortRef = useRef<AbortController | null>(null)
  const genRef = useRef(0)
  const mountedRef = useRef(true)
  const [locateNotice, setLocateNotice] = useState<string | null>(() => {
    if (!initialLocate) return null
    const parts = [`定位参数：${describeLocate(initialLocate)}`]
    if (initial.ignored.length > 0) {
      parts.push(
        `用量查询不支持以下定位字段：${initial.ignored.join('、')}（已忽略，不会据此过滤）`,
      )
    }
    return parts.join('；')
  })

  const runQuery = useCallback(async (f: UsageFilters, projectOverride: string) => {
    abortRef.current?.abort()
    queriedProjectRef.current = projectOverride
    const mine = ++genRef.current
    const scope = usageScopeText(projectOverride, f)
    setLastScope(scope)
    setLastLimit(f.limit.trim())
    setHasQueried(true)
    setSelectedRow(null)
    setReport(null)
    setStatus(null)
    setError(null)
    const invalid = validateUsageFilters(f)
    if (invalid) {
      setLoading(false)
      setError(invalid)
      return
    }
    const ctrl = new AbortController()
    abortRef.current = ctrl
    setLoading(true)
    setElapsed(0)
    try {
      const query = new URLSearchParams(usageQueryString(projectOverride, f))
      const source = evidence?.[0]
      if (source?.source === 'team' && source.record_key) query.set('session', source.record_key)
      const raw = await fetchUsageReport(query.toString(), ctrl.signal)
      if (mine !== genRef.current || !mountedRef.current) return
      const next = normalizeUsageReport(raw)
      if (!next) {
        setError('用量响应格式异常，未显示结果')
        return
      }
      setReport(next)
    } catch (err) {
      if (mine !== genRef.current || !mountedRef.current) return
      if (err instanceof UsageRequestError && err.canceled) {
        setStatus('已取消本次用量查询，未显示不完整结果。')
        return
      }
      setError(err instanceof Error ? err.message : '用量查询失败')
    } finally {
      if (mine === genRef.current && mountedRef.current) setLoading(false)
    }
  }, [evidence])

  useEffect(() => {
    mountedRef.current = true
    const initialProject = initial.project || project
    if (initial.project && initial.project !== project) onProjectChange(initial.project)
    void runQuery(initial.filters, initialProject)
    return () => {
      mountedRef.current = false
      genRef.current++
      abortRef.current?.abort()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // A shared-project switch must not leave a foreign report, an opened
  // private original, an in-flight response or a stale locate banner
  // behind (aligned with OpsLogs): abort anything in flight, clear the
  // results and drop the inherited locate filters/banner once. No fetch
  // happens here — the next query is user-initiated, so switching
  // projects never re-fires the old locate; the first cross-entry load
  // stays a mount-only behavior (the mount may itself land on the
  // locate's own project, which is not a foreign switch).
  const scopeRef = useRef(project)
  const queriedProjectRef = useRef(project)
  useEffect(() => {
    if (scopeRef.current === project) return
    scopeRef.current = project
    // A cross-entry locate may itself move the shared project to its own
    // target on mount; that is not a foreign switch.
    if (project === queriedProjectRef.current) return
    genRef.current++
    abortRef.current?.abort()
    abortRef.current = null
    setLoading(false)
    setReport(null)
    setError(null)
    setStatus(null)
    setHasQueried(false)
    setLastScope('')
    setLastLimit('')
    setSelectedRow(null)
    setLocateNotice(null)
    setFilters(() => ({ ...EMPTY_USAGE_FILTERS }))
  }, [project])

  useEffect(() => {
    if (!loading) return
    const timer = setInterval(() => setElapsed((s) => s + 1), 1000)
    return () => clearInterval(timer)
  }, [loading])

  const setField = (key: keyof UsageFilters) => (raw: string) =>
    setFilters((f) => ({ ...f, [key]: raw }))

  const cancelQuery = useCallback(() => {
    abortRef.current?.abort()
  }, [])

  const selected = useMemo(
    () => report?.rows.find((r) => rowKey(r) === selectedRow) ?? null,
    [report, selectedRow],
  )
  const filteredDetails: UsageDetailView[] = useMemo(() => {
    if (!report) return []
    if (evidence) return report.details.filter((d) => evidence.some((attempt) => hasRequestEvidence(d, attempt)))
    return selected ? report.details.filter((d) => detailInRow(selected, d)) : report.details
  }, [report, selected, evidence])
  const lastLimitNumber = /^\d+$/.test(lastLimit) ? Number(lastLimit) : 0
  const evidenceTotals = evidence && filteredDetails.length ? requestEvidenceTokens(filteredDetails) : null
  const usageGaps = report?.gaps.filter((gap) => gap.scope !== 'model_quota_plans') ?? []
  const planGap = report?.gaps.find((gap) => gap.scope === 'model_quota_plans')
  const detailsTruncated = Boolean(
    report && lastLimitNumber > 0 && report.details.length >= lastLimitNumber,
  )

  return (
    <section aria-label="模型用量" className="min-w-0 space-y-4" aria-busy={loading}>
      <h2 className="text-base font-semibold">模型用量</h2>

      {locateNotice && (
        <p
          data-testid="usage-locate-banner"
          className="rounded-lg bg-accentSoft px-3 py-2 text-sm text-accent"
        >
          {locateNotice}
          {evidence?.[0]?.record_key && ` · 归档记录 ${evidence[0].record_key}`}
        </p>
      )}

      <form
        aria-label="用量筛选"
        className="flex flex-wrap items-end gap-2"
        onSubmit={(e) => {
          e.preventDefault()
          if (!loading) void runQuery(filters, project)
        }}
      >
        <label className="text-sm">
          {lockedProject ? '当前项目' : '来源项目'}
          <select
            aria-label="用量项目筛选"
            value={project}
            disabled={lockedProject}
            onChange={(e) => onProjectChange(e.target.value)}
            className="ml-1 rounded-md border border-line bg-surface px-2 py-1 text-sm"
          >
            {!lockedProject && <option value="">全部项目</option>}
            {lockedProject && !project && <option value="">项目未记录</option>}
            {project && !projects.includes(project) && (
              <option value={project}>{project}</option>
            )}
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
        {FILTER_INPUTS.map(([key, label, placeholder]) => (
          <label key={key} className="text-sm">
            {label}
            <input
              aria-label={`用量${label}筛选`}
              value={filters[key]}
              placeholder={placeholder}
              onChange={(e) => setField(key)(e.target.value)}
              className="ml-1 w-40 rounded-md border border-line bg-surface px-2 py-1 text-sm"
            />
          </label>
        ))}
        <label className="text-sm">
          状态
          <select
            aria-label="用量状态筛选"
            value={filters.state}
            onChange={(e) => setField('state')(e.target.value)}
            className="ml-1 rounded-md border border-line bg-surface px-2 py-1 text-sm"
          >
            <option value="">全部状态</option>
            {USAGE_STATES.map((s) => (
              <option key={s} value={s}>
                {stateLabel(s)}
              </option>
            ))}
          </select>
        </label>
        <button
          type="submit"
          className="rounded-md bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
          disabled={loading}
        >
          {loading ? '查询中…' : '查询用量'}
        </button>
        {loading && (
          <button
            type="button"
            data-testid="usage-cancel"
            className="rounded-md border border-line px-3 py-1 text-sm"
            onClick={cancelQuery}
          >
            取消查询
          </button>
        )}
      </form>

      {loading && (
        <div role="status" data-testid="usage-loading" className="text-sm text-inkMuted">
          正在查询用量…已等待 {elapsed} 秒。冷数据归档查询可能较慢，可取消本次查询。
        </div>
      )}

      {error && (
        <div
          role="alert"
          data-testid="usage-error"
          className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger"
        >
          <div className="flex flex-wrap items-center gap-2">
            <span>{error}</span>
            <button
              type="button"
              className="rounded-md border border-danger/40 px-2 py-0.5 text-xs"
              onClick={() => void runQuery(filters, project)}
            >
              重试
            </button>
          </div>
          <div className="text-xs text-inkMuted">
            来源：GET /api/usage · 查询范围：{lastScope || '全部记录'}
          </div>
        </div>
      )}

      {status && !loading && (
        <div role="status" data-testid="usage-status" className="text-sm text-inkMuted">
          {status}
        </div>
      )}

      {hasQueried && !loading && !report && !error && !status && (
        <p className="text-sm text-inkMuted">当前没有可显示的用量结果。</p>
      )}

      {report && (
        <div className="space-y-4" data-testid="usage-report">
          <p className="text-xs text-inkMuted" data-testid="usage-meta">
            生成于 {report.generated || '未记录'} · 时区 {report.time_zone || 'UTC'} · 聚合{' '}
            {report.rows.length} 组 · 明细 {report.details.length} 条 · 本次查询范围：
            <span data-testid="usage-report-scope">{lastScope || '全部记录'}</span>
          </p>

          {planGap && (
            <p role="alert" className="break-words rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
              套餐关联读取失败：{planGap.reason}。已读取的请求、Token 与原件信息仍可使用。
            </p>
          )}

          {usageGaps.length > 0 ? (
            <div
              role="alert"
              data-testid="usage-gaps"
              className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger"
            >
              <p>
                结果不完整：{usageGaps.length} 个范围无法读取，下列聚合与明细仅覆盖已读取部分。
              </p>
              <ul className="space-y-1 text-xs">
                {usageGaps.map((g, i) => (
                  <li key={`${g.scope}-${i}`} data-testid="usage-gap">
                    <span className="font-mono">{g.scope}</span> · 原因：{g.reason} · 时间窗口：
                    {gapWindowText(g)}
                  </li>
                ))}
              </ul>
            </div>
          ) : (
            <p className="text-xs text-inkMuted" data-testid="usage-no-gaps">
              本次响应未报告用量归档读取缺口；结果仅覆盖已读取的归档范围。
            </p>
          )}

          {detailsTruncated && (
            <p
              data-testid="usage-details-truncated"
              className="rounded-lg bg-accentSoft px-3 py-2 text-sm text-accent"
            >
              明细最多返回 limit={lastLimitNumber} 条，可能未包含全部单次请求；聚合统计仍按全部纳入请求计算。
            </p>
          )}

          {evidence ? (
            <details>
              <summary className="cursor-pointer text-sm">查看整个查询范围的聚合（可能包含同一范围内的其他请求）</summary>
              <UsageTable rows={report.rows} selectedKey={null} />
            </details>
          ) : report.rows.length === 0 ? (
            <p className="text-sm text-inkMuted" data-testid="usage-rows-empty">
              {usageGaps.length > 0
                ? '已读取范围内没有符合条件的聚合用量记录；上述读取缺口未计入，不能据此判断为零用量或没有执行。'
                : '本次查询范围内没有符合条件的聚合用量记录。'}
            </p>
          ) : (
            <UsageTable rows={report.rows} selectedKey={selectedRow} onSelect={setSelectedRow} />
          )}

          <section aria-label="单次请求明细" className="space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <h3 className="text-sm font-semibold">单次请求明细</h3>
              <span className="text-xs text-inkMuted" data-testid="usage-details-summary">
                {evidence ? '请求证据命中 ' : '显示 '}{filteredDetails.length} 条 / 本次返回 {report.details.length} 条
                {selected ? ` · 已按聚合下钻：${selectedRowText(selected)}` : ''}
              </span>
              {selected && (
                <button
                  type="button"
                  className="rounded border border-line px-2 py-0.5 text-xs hover:text-ink"
                  onClick={() => setSelectedRow(null)}
                >
                  查看全部明细
                </button>
              )}
            </div>
            {evidenceTotals && (
              <p className="text-xs text-inkMuted">
                已定位去重请求的用量 · 输入 {tokenText(evidenceTotals.input)} · 输出 {tokenText(evidenceTotals.output)}
                {' · 缓存读 '}{tokenText(evidenceTotals.read)} · 缓存写 {tokenText(evidenceTotals.write)}
              </p>
            )}
            {evidence && filteredDetails.length === 0 ? (
              <p className="text-sm text-inkMuted">本次返回的去重明细中未找到与该归档和请求标识同时匹配的记录。</p>
            ) : report.details.length === 0 ? (
              <p className="text-sm text-inkMuted" data-testid="usage-details-empty">
                {usageGaps.length > 0
                  ? '已读取范围内没有可展开的单次请求明细；读取缺口范围未计入，不能据此判断为未执行或零用量。'
                  : '本次查询范围内没有可显示的单次请求明细。'}
              </p>
            ) : filteredDetails.length === 0 ? (
              <p className="text-sm text-inkMuted" data-testid="usage-details-empty-row">
                当前返回的明细中没有该聚合的请求（可能被 limit
                截断，或该聚合对应的调用未随本次返回）。本次可定位范围：返回{' '}
                {report.details.length} 条明细；可清除下钻或增大条数后重新查询，不能据此判断该聚合未执行或为零用量。
              </p>
            ) : (
              <ol aria-label="用量明细列表" className="space-y-2">
                {filteredDetails.map((d) => (
                  <UsageDetailCard
                    key={detailKey(d)}
                    detail={d}
                    selections={report.selections}
                    onLocate={onLocate}
                    onOpenIssue={onOpenIssue}
                  />
                ))}
              </ol>
            )}
          </section>
        </div>
      )}
    </section>
  )
}
