import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type { Item, ItemsResponse } from '../../api/types'
import type { OpsViewProps } from './contracts'
import OpsItemCard from './OpsItemCard'
import DependencyGraph from './DependencyGraph'
import { downstreamCounts, hasRunClock, itemKey } from './overviewModel'

// 工单总览 (issues #628, #677): reads GET /api/items behind the shared
// project filter, shows each item's card (two-micro-row header, blocked
// subclass, running clock and team caps), and routes a click through the
// shared workspace jump contract (onOpenIssue) rather than owning
// conversation navigation itself.

export default function OpsOverview({ projects, project, onProjectChange, onOpenIssue }: OpsViewProps) {
  const [items, setItems] = useState<Item[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [now, setNow] = useState(() => Date.now())
  // Issue #844: the overview toggles between the card list and the shared
  // dependency graph over the same open-item scope and data.
  const [view, setView] = useState<'list' | 'graph'>('list')
  const gen = useRef(0)

  const path = project ? `/api/items?project=${encodeURIComponent(project)}` : '/api/items'

  const load = useCallback(
    async (clear: boolean) => {
      const mine = ++gen.current
      if (clear) setItems([])
      setLoading(true)
      try {
        const d = await apiGet<ItemsResponse>(path)
        if (mine !== gen.current) return
        setItems(Array.isArray(d.items) ? d.items : [])
        setNow(Date.now())
        setError(null)
      } catch (err) {
        if (mine !== gen.current) return
        // ApiError messages are local, redacted wording: never render a
        // response body or diagnostic from the server here.
        setError(err instanceof Error ? err.message : '读取工单失败')
      } finally {
        if (mine === gen.current) setLoading(false)
      }
    },
    [path],
  )

  useEffect(() => {
    void load(true)
    return () => {
      gen.current++
    }
  }, [load])

  // Defensive client-side guard: the Server already filters by project, and
  // keeping the filter here preserves the selected scope for any response.
  const visible = useMemo(
    () => (project ? items.filter((it) => it.project === project) : items),
    [items, project],
  )

  // Downstream counts are summarised once per visible-list change rather
  // than scanning the whole list from every card on every render.
  const downstreamByKey = useMemo(() => downstreamCounts(visible), [visible])

  // Only run the shared wall-clock tick while at least one visible card
  // actually shows a run clock; the server's run_seconds/run_started_at
  // stay authoritative.
  const liveClock = useMemo(
    () => visible.some((it) => it.status === 'running' && hasRunClock(it)),
    [visible],
  )

  useEffect(() => {
    if (!liveClock) return
    setNow(Date.now())
    const timer = window.setInterval(() => setNow(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [liveClock])

  return (
    <section aria-label="工单总览" className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">工单总览</h2>
        <span className="text-xs text-inkMuted">按项目查看开放工单、状态与停滞原因</span>
        <label className="ml-auto flex items-center gap-1 text-xs text-inkMuted">
          项目
          <select
            aria-label="项目筛选"
            value={project}
            onChange={(e) => onProjectChange(e.target.value)}
            className="rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
          >
            <option value="">全部项目</option>
            {projects.map((p) => (
              <option key={p} value={p}>
                {p}
              </option>
            ))}
          </select>
        </label>
        <button
          type="button"
          disabled={loading}
          onClick={() => void load(false)}
          className="rounded-lg border border-line bg-surfaceRaised px-3 py-1 text-sm hover:bg-accentSoft disabled:opacity-60"
        >
          {loading ? '刷新中…' : '刷新'}
        </button>
      </div>

      <div className="flex items-center gap-1 text-xs" role="tablist" aria-label="总览视图">
        {(['list', 'graph'] as const).map((v) => (
          <button
            key={v}
            type="button"
            role="tab"
            aria-selected={view === v}
            data-testid={`overview-toggle-${v}`}
            onClick={() => setView(v)}
            className={`rounded-lg border px-3 py-1 ${
              view === v
                ? 'border-accent bg-accentSoft text-accent'
                : 'border-line bg-surfaceRaised text-inkMuted hover:text-ink'
            }`}
          >
            {v === 'list' ? '工单列表' : '依赖图'}
          </button>
        ))}
      </div>

      {error && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}

      {loading && visible.length === 0 && !error && (
        <p role="status" className="text-sm text-inkMuted">
          正在加载工单…
        </p>
      )}

      {!loading && !error && visible.length === 0 && (
        <p className="text-sm text-inkMuted">暂无开放工单</p>
      )}

      {view === 'graph' ? (
        <DependencyGraph
          items={visible}
          error={error}
          stale={false}
          loading={loading}
          now={now}
          onOpenIssue={onOpenIssue}
        />
      ) : (
        visible.length > 0 && (
          <ul className="space-y-2">
            {visible.map((it) => (
              <li key={itemKey(it)}>
                <OpsItemCard
                  item={it}
                  downstream={downstreamByKey.get(itemKey(it)) ?? 0}
                  now={now}
                  onOpen={onOpenIssue}
                />
              </li>
            ))}
          </ul>
        )
      )}
    </section>
  )
}
