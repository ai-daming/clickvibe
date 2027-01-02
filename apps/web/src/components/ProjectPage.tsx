import { useEffect, useMemo, useState } from 'react'
import { Search } from 'lucide-react'
import type { Item } from '../api/types'
import type { OpsLocateTarget } from './ops/contracts'
import {
  historyOutcomeOptions,
  listScopeOptions,
  matchesNeedle,
  mergeAllScope,
  type HistoryOutcomeFilter,
  type ListScopeKind,
} from './ops/historyModel'
import { useHistoryPages } from './ops/useHistoryPages'
import type { LogLocate, UsageLocate } from './ops/locate'
import OpsLogs from './ops/OpsLogs'
import OpsModelUsage from './ops/OpsModelUsage'
import OpsRuntime from './ops/OpsRuntime'
import OpsStorage from './ops/OpsStorage'
import ProjectIssueRow from './ops/ProjectIssueRow'
import DependencyGraph from './ops/DependencyGraph'
import { itemKeyOf } from './ops/dependencyGraphModel'
import { itemKey } from './ops/overviewModel'
import { matchesStatus, statusOptions } from './ops/projectListModel'
import { sortOpenItems } from './ops/overviewModel'
import { ProjectIdentity, projectReadNotices } from './projectIdentity'
import ProjectRules from './ProjectRules'
import ProjectDeliveryPreview from './ProjectDeliveryPreview'
import TodoPage from './TodoPage'
import { pages, type ProjectPage as Page, type ProjectScope } from './ProjectNav'

interface Props {
  page: Exclude<Page, 'desk'>
  scope: ProjectScope
  items: Item[]
  error: string | null
  /** #839: a previous successful read of this project exists; a failed refresh keeps its result. */
  stale: boolean
  loading: boolean
  /** Issue #1005: independent statistics read failure. With a previous
   *  successful read the statistics columns keep that result; the notice
   *  says which. It never blocks the list or the todo page. */
  runtimeError?: string | null
  runtimeStale?: boolean
  refresh: () => void
  openIssue: (project: string, id: string, tab?: 'body') => void
  /** Issue #841: open the shared team dialog for one listed issue. */
  onOpenTeam?: (project: string, id: string) => void
  /** Issue #844: the same, but from the dependency graph entry only. The
   *  host marks the dialog's origin so the open-membership guard applies to
   *  graph targets without restricting the historical list entry. */
  onGraphOpenTeam?: (project: string, id: string) => void
  onLocate?: (target: OpsLocateTarget) => void
  initialLocate?: LogLocate | UsageLocate | null
  /** #1135: the list/graph view of the 工单列表 page is the route's
   *  `issues` view; toggling reports the new view through the route. */
  view?: 'list' | 'graph'
  onViewChange?: (view: 'list' | 'graph') => void
  // #847: the approval card that opened this project's rules page and the
  // callback leading back to it. Return behavior stays explicit: without a
  // recorded origin the config page shows no 返回工单 entry.
  configReturn?: { project: string; issue: string } | null
  onClearConfigReturn?: () => void
  onReturnToIssue?: (project: string, issue: string) => void
}

export default function ProjectPage({
  page,
  scope,
  items,
  error,
  stale,
  loading,
  runtimeError = null,
  runtimeStale = false,
  refresh,
  openIssue,
  onOpenTeam,
  onGraphOpenTeam = onOpenTeam,
  onLocate,
  initialLocate,
  view: viewProp = 'list',
  onViewChange,
  configReturn = null,
  onClearConfigReturn,
  onReturnToIssue,
}: Props) {
  const [query, setQuery] = useState('')
  // Issue #842: status filter over the current project's open list. '' keeps
  // the default scope exactly as the Server returned it; the ignore rules
  // stay server-side.
  const [status, setStatus] = useState('')
  // Issue #844: the 工单列表 page toggles between the list and the shared
  // dependency graph. #1135: the view is the route's `issues` view; the
  // toggle reports the new view to the host instead of holding state here.
  const view = viewProp
  const setView = (next: 'list' | 'graph') => onViewChange?.(next)
  // Issue #843: list scope. 开放 keeps the default /api/items list (with
  // the #974 pre-enrollment rows filtered below); 历史 and 全部 page through GET /api/items/history for this project and
  // merge with the open list (deduplicated by project+issue id, open record
  // preferred). The scope lives per list page mount, so switching projects
  // (ProjectDesk remount) never carries records across pages.
  const [scopeKind, setScopeKind] = useState<ListScopeKind>('open')
  // Issue #977: the 历史 scope's outcome filter (已交付 / 已关闭 / 已取消,
  // '' lists all terminal states). Only 历史 uses it; 开放 keeps its open-list
  // status filter and 全部 keeps its merged unfiltered behavior.
  const [historyOutcome, setHistoryOutcome] = useState<HistoryOutcomeFilter>('')
  // The filter reaches the API only in 历史; entering 全部 drops it so the
  // merged scope still pages the unfiltered history as before.
  const activeHistoryOutcome: HistoryOutcomeFilter = scopeKind === 'history' ? historyOutcome : ''
  const historyScope = page === 'list' && scopeKind !== 'open'
  const [now, setNow] = useState(Date.now)
  const { project } = scope
  const history = useHistoryPages(project, historyScope, activeHistoryOutcome)
  useEffect(() => {
    if (page !== 'list' && page !== 'todo') return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [page])
  // These memos stay above the page early-returns: ProjectPage is mounted
  // once across page switches, so the hook order must not depend on the
  // current page (a hook count change would crash the switch).
  const needle = query.trim().replace(/^#/, '').toLowerCase()
  // Issue #974: the project list (开放/历史/全部 and search) keeps only rows
  // created strictly after the project's verified enrollment time, via the
  // server-computed pre_enrollment annotation on the shared /api/items
  // payload. TodoPage keeps the original facts. Issue #1042: the dependency
  // graph joins the boundary — it renders these eligible rows as nodes and
  // receives the hidden rows' keys so references to them leave the counts,
  // entries and edges, while a live wait keeps its 正在等待 entry.
  const eligible = useMemo(() => items.filter((it) => !it.pre_enrollment), [items])
  const eligibleHistory = useMemo(() => history.items.filter((it) => !it.pre_enrollment), [history.items])
  // Issue #1042: keys of the hidden pre_enrollment rows from the full source
  // read, so the graph can classify references to them without re-filtering
  // eligibility itself (it receives the eligible rows as its items).
  const graphExcludedKeys = useMemo(
    () => items.filter((it) => it.pre_enrollment).map(itemKeyOf),
    [items],
  )
  const options = useMemo(() => statusOptions(eligible), [eligible])
  // Scope base (#843): 开放 keeps the untouched default /api/items list; 历史
  // is exactly the loaded history pages; 全部 merges both deduplicated by
  // project+issue id (open record preferred). Search always acts on the
  // selected scope's loaded records and can keep paging to find more matches.
  const base = useMemo(() => {
    if (scopeKind === 'history') return eligibleHistory
    if (scopeKind === 'all') return mergeAllScope(eligible, eligibleHistory)
    return eligible
  }, [scopeKind, eligible, eligibleHistory])
  const results = useMemo(() => {
    const filtered = base.filter(
      (item) =>
        // The status filter is defined over the open list's statuses; the
        // 历史 and 全部 scopes list every loaded record as returned.
        matchesStatus(item, scopeKind === 'open' ? status : '') &&
        matchesNeedle(item, needle),
    )
    // #959: the handling-priority order applies to the open scope only;
    // 历史 and 全部 keep the server-returned record order exactly.
    return scopeKind === 'open' ? sortOpenItems(filtered) : filtered
  }, [base, scopeKind, status, needle])
  const searchLimited = historyScope && needle !== '' && history.hasMore
  // Stable scope array for the graph: the graph's model memo depends on it.
  const graphScope = useMemo(() => [project], [project])
  if (page === 'config')
    return (
      <ProjectConfig
        scope={scope}
        items={items}
        configReturn={configReturn}
        onClearConfigReturn={onClearConfigReturn}
        onReturnToIssue={onReturnToIssue}
      />
    )
  if (page === 'logs' || page === 'usage' || page === 'queue' || page === 'storage') {
    const View = page === 'logs' ? OpsLogs : page === 'queue' ? OpsRuntime : page === 'storage' ? OpsStorage : OpsModelUsage
    return (
      <View
        projects={[project]}
        project={project}
        onProjectChange={scope.select}
        lockedProject
        onOpenIssue={openIssue}
        onLocate={onLocate}
        initialLocate={initialLocate ?? null}
      />
    )
  }
  const refreshAll = () => {
    refresh()
    if (historyScope) history.reload()
  }
  return (
    <>
      <div className="mb-5 flex flex-wrap items-center gap-3">
        <h1 className="text-2xl font-semibold">{pages[page]}</h1>
        {page === 'list' && (
          <div className="flex items-center gap-1 text-xs" role="tablist" aria-label="列表视图">
            {(['list', 'graph'] as const).map((v) => (
              <button
                key={v}
                type="button"
                role="tab"
                aria-selected={view === v}
                data-testid={`project-toggle-${v}`}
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
        )}
        <button className="cv-button ml-auto" disabled={loading} onClick={refreshAll}>
          刷新
        </button>
      </div>
      {page === 'list' && runtimeError && (
        <p
          role="status"
          data-testid={runtimeStale ? 'runtime-stale' : 'runtime-error'}
          className="cv-error"
        >
          {runtimeStale
            ? `执行统计刷新失败，统计列显示的是上次结果：${runtimeError}`
            : `执行统计读取失败：${runtimeError}`}
        </p>
      )}
      {page === 'todo' ? (
        <TodoPage
          items={items}
          error={error}
          stale={stale}
          loading={loading}
          openIssue={openIssue}
        />
      ) : view === 'graph' ? (
        <DependencyGraph
          items={eligible}
          error={error}
          stale={stale}
          loading={loading}
          now={now}
          scopeProjects={graphScope}
          excludedItemKeys={graphExcludedKeys}
          onOpenIssue={openIssue}
          onOpenTeam={onGraphOpenTeam}
        />
      ) : (
        <>
          <div className="mb-2 flex flex-wrap items-center gap-2" role="group" aria-label="工单范围">
            {listScopeOptions.map((option) => (
              <button
                key={option.value}
                type="button"
                data-testid={`scope-${option.value}`}
                aria-pressed={scopeKind === option.value}
                className={`rounded-lg px-3 py-1 text-sm ring-1 ${
                  scopeKind === option.value
                    ? 'bg-accentSoft text-accent ring-accent'
                    : 'bg-surface text-inkMuted ring-line hover:text-ink'
                }`}
                onClick={() => setScopeKind(option.value)}
              >
                {option.label}
              </button>
            ))}
          </div>
          <label className="cv-search">
            <Search size={17} />
            <input
              type="search"
              aria-label="搜索当前项目工单"
              placeholder="按工单号或标题搜索"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
            />
          </label>
          {scopeKind === 'open' && (
            <label className="flex items-center gap-1 text-xs text-inkMuted">
              状态
              <select
                aria-label="状态筛选"
                value={status}
                onChange={(e) => setStatus(e.target.value)}
                className="rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
              >
                {options.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
          )}
          {scopeKind === 'history' && (
            <label className="flex items-center gap-1 text-xs text-inkMuted">
              历史状态
              <select
                aria-label="历史状态筛选"
                data-testid="history-outcome-filter"
                value={historyOutcome}
                onChange={(e) => setHistoryOutcome(e.target.value as HistoryOutcomeFilter)}
                className="rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
              >
                {historyOutcomeOptions.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
          )}
          {scopeKind !== 'open' && history.partial && (
            <p role="status" data-testid="history-partial" className="rounded-lg border border-line bg-surfaceRaised px-3 py-2 text-xs text-inkMuted">
              已知历史：{history.reason || '来源只能部分覆盖，未列出的历史记录不可见'}
            </p>
          )}
          {scopeKind !== 'open' && history.firstError && (
            <p role="alert" data-testid="history-first-error" className="cv-error">
              读取历史工单失败：{history.firstError}
              <button type="button" className="ml-2 underline" onClick={history.retry}>
                重试
              </button>
            </p>
          )}
          {scopeKind !== 'open' && history.moreError && (
            <p role="alert" data-testid="history-more-error" className="cv-error">
              下一页历史读取失败，已保留已加载的 {eligibleHistory.length} 条：{history.moreError}
              <button type="button" className="ml-2 underline" onClick={history.retry}>
                继续读取
              </button>
            </p>
          )}
          {scopeKind !== 'open' && history.loading && (
            <p role="status" className="text-sm text-inkMuted">
              正在加载历史工单…
            </p>
          )}
          {scopeKind === 'open' && error && (
            <p role="alert" className="cv-error">
              {stale ? `刷新失败，显示的是上次结果：${error}` : error}
            </p>
          )}
          {scopeKind === 'all' && error && (
            <p role="alert" data-testid="all-open-error" className="cv-error">
              {stale ? `开放工单刷新失败，全部范围保持上次核实到的开放列表：${error}` : `开放工单读取失败，全部范围仅显示已核实的历史记录：${error}`}
            </p>
          )}
          {(() => {
            // #843: the loaded scope is never presented as complete while a
            // cursor remains or the source reported partial coverage — the
            // empty wording names the loaded range and paging stays
            // available below.
            const incomplete = scopeKind !== 'open' && (history.hasMore || history.partial)
            return results.length === 0 &&
              // #843: a failed open read must not yield the complete-sounding
              // empty wording in 全部 — the open-failure notice already names
              // the failure and the loaded range stays honest.
              (scopeKind === 'open' ? !error : !error && !history.firstError && !history.loading && !history.moreError) ? (
              <p role="status" className="text-sm text-inkMuted">
                {incomplete
                  ? needle
                    ? history.hasMore
                      ? '已加载的范围内没有匹配的工单，可继续加载更多后再查找。'
                      : '已加载的范围内没有匹配的工单；已知历史仅部分覆盖。'
                    : history.hasMore
                      ? '已加载的范围内暂无工单，可继续加载更多历史。'
                      : '已知历史范围内暂无工单；来源仅部分覆盖，未列出的记录不可见。'
                  : needle || (scopeKind === 'open' && status)
                    ? '没有匹配的工单'
                    : scopeKind === 'open'
                      ? loading
                        ? '正在加载工单…'
                        : '暂无开放工单'
                      : '暂无历史工单'}
              </p>
            ) : null
          })()}
          {results.length > 0 && (
            <>
              <div
                aria-hidden="true"
                data-testid="list-header"
                className="hidden md:grid gap-x-3 px-3 text-xs text-inkMuted md:grid-cols-[7.5rem_minmax(14rem,2.2fr)_minmax(9rem,1.6fr)_9rem_9.5rem_6.5rem_10rem_9.5rem]"
              >
                <span>状态</span>
                <span>编号 / 标题</span>
                <span>进展 / 等待</span>
                <span>团队 / Runner</span>
                <span>首次开始</span>
                <span>累计运行</span>
                <span>已报 Tokens</span>
                <span>更新时间</span>
              </div>
              <ul className="space-y-2">
                {results.map((it) => (
                  <ProjectIssueRow
                    key={itemKey(it)}
                    item={it}
                    now={now}
                    onOpen={openIssue}
                    onOpenTeam={onOpenTeam}
                  />
                ))}
              </ul>
            </>
          )}
          {scopeKind !== 'open' && history.hasMore && (
            <div className="mt-3 space-y-1">
              {searchLimited && (
                <p role="status" data-testid="history-search-note" className="text-xs text-inkMuted">
                  搜索只覆盖已加载的记录，可继续加载更多后再查找。
                </p>
              )}
              <button
                type="button"
                data-testid="history-more"
                className="cv-button"
                disabled={history.loadingMore || !!history.moreError}
                onClick={history.loadMore}
              >
                {history.loadingMore ? '正在加载…' : '加载更多历史'}
              </button>
            </div>
          )}
        </>
      )}
    </>
  )
}

// Read-only project configuration entry (#834): the runtime-owned ProjectRules
// component renders the returned project, repository, target branch and
// effective delivery rules. When the latest read failed or omitted the project
// only historical identity remains: keep it visible with the read range and
// reason, but do not pass it to ProjectRules where cached manual/require_spec
// fields would look like an effective rule. A successful legacy response that
// includes the project without approval still renders ProjectRules and its
// explicit missing-rule notice.
function ProjectConfig({
  scope,
  items,
  configReturn,
  onClearConfigReturn,
  onReturnToIssue,
}: {
  scope: ProjectScope
  items: Item[]
  configReturn: { project: string; issue: string } | null
  onClearConfigReturn?: () => void
  onReturnToIssue?: (project: string, issue: string) => void
}) {
  const { project, info, read } = scope
  // #847: the trial candidate is a real candidate of this project, verified
  // from the return target when present, otherwise the pending approval.
  // A candidate without a verifiable head offers no preview at all — the
  // rule value above stays the effective truth either way.
  const withCandidate = items.filter((it) => !it.outcome && typeof it.pr?.head === 'string' && it.pr.head)
  const candidate =
    (configReturn && configReturn.project === project
      ? withCandidate.find((it) => it.issue.id === configReturn.issue)
      : undefined) ??
    withCandidate.find((it) => it.status === 'approval') ??
    withCandidate[0]
  const notices = projectReadNotices(project, info, read, 'config')
  const historicalOnly =
    Boolean(read.error) || (read.loaded && !read.returned.includes(project))
  return (
    <section aria-label="项目配置" data-testid="project-config" className="space-y-4">
      <div className="flex flex-wrap items-center gap-3">
        <div className="min-w-0">
          <h1 className="text-2xl font-semibold">项目配置</h1>
          <p className="mt-1 text-xs text-inkMuted">
            查看当前项目与生效交付规则，并按现有交付判断试算候选；不替代交付审批。
          </p>
        </div>
        {configReturn && configReturn.project === project && onReturnToIssue && (
          <button
            type="button"
            data-testid="config-return-issue"
            className="cv-button"
            onClick={() => onReturnToIssue(configReturn.project, configReturn.issue)}
          >
            返回工单 #{configReturn.issue}
          </button>
        )}
        <button
          type="button"
          className="cv-button ml-auto"
          disabled={read.loading}
          onClick={() => {
            onClearConfigReturn?.()
            scope.retry()
          }}
        >
          刷新项目资料
        </button>
      </div>
      {read.loading && !info && (
        <p role="status" className="text-sm text-inkMuted">
          正在读取项目资料（/api/status）…
        </p>
      )}
      {notices.length > 0 && (
        <div
          role="alert"
          data-testid="project-config-notice"
          className="space-y-1 rounded-lg border border-line bg-surfaceRaised px-3 py-2 text-sm"
        >
          {notices.map((notice) => (
            <p key={notice}>{notice}</p>
          ))}
        </div>
      )}
      {info && !historicalOnly ? (
        <>
          <ProjectRules project={info} />
          <ProjectDeliveryPreview project={project} candidate={candidate} />
        </>
      ) : (
        <div
          data-testid="project-config-known"
          className="rounded-xl border border-line bg-surfaceRaised p-4"
        >
          <h2 className="mb-2 text-base font-semibold">已知项目信息</h2>
          <ProjectIdentity
            project={project}
            info={info}
            read={read}
            variant="inline"
            testId="config-project-identity"
          />
          <p className="mt-3 text-xs text-inkMuted">
            已核实范围：项目列表来自 /api/projects；已知仓库与目标分支来自 /api/status
            的成功返回。交付规则仅按本次成功返回的资料展示，未返回或读取失败时不沿用上次结论，也不做推测。
          </p>
        </div>
      )}
    </section>
  )
}
