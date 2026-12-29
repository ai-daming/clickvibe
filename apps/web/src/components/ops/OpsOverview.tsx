import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { hasOpenRun } from '../../lib/issueRunClock'
import { useRunClock } from '../../lib/useRunClock'
import { apiGet } from '../../api/client'
import type { Item, ItemsResponse } from '../../api/types'
import type { OpsViewProps } from './contracts'
import OpsItemCard from './OpsItemCard'
import DependencyGraph from './DependencyGraph'
import TeamDialog from '../team/TeamDialog'
import { useTeamDetail } from '../team/useTeamDetail'
import { downstreamCounts, itemKey, sortOpenItems } from './overviewModel'
import { itemKeyOf, openItems } from './dependencyGraphModel'

// 工单总览 (issues #628, #677): reads GET /api/items behind the shared
// project filter, shows each item's card (two-micro-row header, blocked
// subclass, running clock and team caps), and routes a click through the
// shared workspace jump contract (onOpenIssue) rather than owning
// conversation navigation itself. Issue #844 rework: the overview also
// hosts the shared team dialog in place — the graph's 团队 actions open it
// here (the workspace dialog belongs to ProjectPage) without navigating
// away or moving the graph selection.

export default function OpsOverview({ projects, project, onProjectChange, onOpenIssue }: OpsViewProps) {
  const [items, setItems] = useState<Item[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // A failed refresh that keeps the previous same-scope result marks that
  // result stale; a scope change never inherits it.
  const [stale, setStale] = useState(false)
  // Whether the current scope has a verified same-scope result (an empty
  // verified list counts). Only a failure that retains such a result may
  // word the alert as "上次结果"; a failed initial read has nothing to keep.
  // A ref on purpose: the loader must not refire when the flag flips.
  const hadResult = useRef(false)
  // Issue #844: the overview toggles between the card list and the shared
  // dependency graph over the same open-item scope and data.
  const [view, setView] = useState<'list' | 'graph'>('list')
  const [teamDialog, setTeamDialog] = useState<{ project: string; issue: string } | null>(null)
  const gen = useRef(0)
  // The hook stays mounted with an empty scope while no dialog is open, so
  // no request runs and no previous team data can leak between scopes.
  const team = useTeamDetail(
    teamDialog
      ? { ...teamDialog, item: items.find((it) => it.project === teamDialog.project && it.issue.id === teamDialog.issue) }
      : { project: '', issue: '' },
  )

  const path = project ? `/api/items?project=${encodeURIComponent(project)}` : '/api/items'
  // Stable scope array for the graph: configured projects and the active
  // filter, passed explicitly so a configured project with zero open nodes
  // stays in scope for inbound references.
  const graphScope = useMemo(() => (project ? [project] : projects), [project, projects])

  const load = useCallback(
    async (clear: boolean) => {
      const mine = ++gen.current
      if (clear) {
        // A project change never lends old items or an old error/stale mark
        // to the new scope.
        setItems([])
        setError(null)
        setStale(false)
        hadResult.current = false
      }
      setLoading(true)
      try {
        const d = await apiGet<ItemsResponse>(path)
        if (mine !== gen.current) return
        // A missing/invalid items array is not an empty refresh: the previous
        // same-scope result stays on screen behind a bounded object failure.
        if (!Array.isArray(d.items)) {
          setError('读取工单失败：响应缺少有效的 items 数组')
          setStale(hadResult.current)
          return
        }
        setItems(d.items)
        setError(null)
        setStale(false)
        hadResult.current = true
      } catch (err) {
        if (mine !== gen.current) return
        // ApiError messages are local, redacted wording: never render a
        // response body or diagnostic from the server here.
        setError(err instanceof Error ? err.message : '读取工单失败')
        // A refresh failure words the retained previous result stale only
        // when one was actually verified in this scope; a failed initial
        // read shows the plain error instead of claiming a retained result.
        setStale(!clear && hadResult.current)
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

  // The team dialog here is opened only from the graph, so it may operate
  // only on an item that is still an open row of the current scope — the
  // same open predicate the graph itself uses. A refresh that delivers or
  // closes the target, or a project filter change that clears the scope,
  // closes the dialog instead of acting on a disappeared node.
  useEffect(() => {
    if (!teamDialog) return
    if (
      !openItems(items).some(
        (it) => it.project === teamDialog.project && it.issue.id === teamDialog.issue,
      )
    ) {
      setTeamDialog(null)
    }
  }, [items, teamDialog])

  // Defensive client-side guard: the Server already filters by project, and
  // keeping the filter here preserves the selected scope for any response.
  // Issue #1041: the same visible set also applies ProjectPage's server
  // pre_enrollment judgment (#974) at this presentation boundary — the card
  // list, dependency graph, downstream counts, statistics and empty states
  // all read from it. Issue #1042 follow-up: the scoped flagged rows' keys
  // go to the graph as excludedItemKeys (ProjectPage's interface), so a
  // reference to a hidden upstream leaves the upstream count and the
  // 状态未确认 bucket instead of being mislabelled, while a live
  // waiting_for on it still surfaces. Absent or false keeps visibility.
  const scoped = useMemo(
    () => (project ? items.filter((it) => it.project === project) : items),
    [items, project],
  )
  const visible = useMemo(() => scoped.filter((it) => !it.pre_enrollment), [scoped])
  const graphExcludedKeys = useMemo(
    () => scoped.filter((it) => it.pre_enrollment).map(itemKeyOf),
    [scoped],
  )
  // #959: one shared priority order over the whole visible set, used by the
  // list view only — a high-priority item never drops behind a low-priority
  // one of a later-sorted project.
  const ordered = useMemo(() => sortOpenItems(visible), [visible])

  // Downstream counts are summarised once per visible-list change rather
  // than scanning the whole list from every card on every render.
  const downstreamByKey = useMemo(() => downstreamCounts(visible), [visible])

  const now = useRunClock(visible.some(hasOpenRun))
  // A lease-bounded clock needs fresh expiry information when it is renewed.
  const leaseClock = visible.some((it) => it.run_until && hasOpenRun(it))
  useEffect(() => {
    if (!leaseClock || loading) return
    const timer = window.setInterval(() => {
      if (!document.hidden) void load(false)
    }, 30_000)
    return () => window.clearInterval(timer)
  }, [leaseClock, load, loading])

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

      {error && view === 'list' && (
        <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {stale ? `刷新失败，显示的是上次结果：${error}` : error}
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
          excludedItemKeys={graphExcludedKeys}
          error={error}
          stale={stale}
          loading={loading}
          now={now}
          scopeProjects={graphScope}
          onOpenIssue={onOpenIssue}
          onOpenTeam={(target, id) => setTeamDialog({ project: target, issue: id })}
        />
      ) : (
        visible.length > 0 && (
          <ul className="space-y-2">
            {ordered.map((it) => (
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

      {teamDialog && (
        <TeamDialog
          project={teamDialog.project}
          issue={teamDialog.issue}
          data={team.data}
          loading={team.loading}
          error={team.error}
          onRetry={team.onRetry}
          onClose={() => setTeamDialog(null)}
          onOpenIssue={onOpenIssue}
        />
      )}
    </section>
  )
}
