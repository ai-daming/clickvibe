import { useEffect, useMemo, useState } from 'react'
import { Search } from 'lucide-react'
import type { Item } from '../api/types'
import type { OpsLocateTarget } from './ops/contracts'
import type { LogLocate, UsageLocate } from './ops/locate'
import OpsLogs from './ops/OpsLogs'
import OpsUsage from './ops/OpsUsage'
import OpsRuntime from './ops/OpsRuntime'
import OpsStorage from './ops/OpsStorage'
import ProjectIssueRow from './ops/ProjectIssueRow'
import DependencyGraph from './ops/DependencyGraph'
import { itemKey } from './ops/overviewModel'
import { matchesStatus, statusOptions } from './ops/projectListModel'
import { ProjectIdentity, projectReadNotices } from './projectIdentity'
import ProjectRules from './ProjectRules'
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
}

export default function ProjectPage({
  page,
  scope,
  items,
  error,
  stale,
  loading,
  refresh,
  openIssue,
  onOpenTeam,
  onGraphOpenTeam = onOpenTeam,
  onLocate,
  initialLocate,
}: Props) {
  const [query, setQuery] = useState('')
  // Issue #842: status filter over the current project's open list. '' keeps
  // the default scope exactly as the Server returned it; the ignore rules
  // stay server-side.
  const [status, setStatus] = useState('')
  // Issue #844: the 工单列表 page toggles between the list and the shared
  // dependency graph over the same project's open items.
  const [view, setView] = useState<'list' | 'graph'>('list')
  const [now, setNow] = useState(Date.now)
  const { project } = scope
  useEffect(() => {
    if (page !== 'list' && page !== 'todo') return
    const timer = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [page])
  // These memos stay above the page early-returns: ProjectPage is mounted
  // once across page switches, so the hook order must not depend on the
  // current page (a hook count change would crash the switch).
  const needle = query.trim().replace(/^#/, '').toLowerCase()
  const options = useMemo(() => statusOptions(items), [items])
  const results = useMemo(
    () =>
      items.filter(
        (item) =>
          matchesStatus(item, status) &&
          (!needle ||
            item.issue.id.includes(needle) ||
            item.issue.title.toLowerCase().includes(needle)),
      ),
    [items, status, needle],
  )
  // Stable scope array for the graph: the graph's model memo depends on it.
  const graphScope = useMemo(() => [project], [project])
  if (page === 'config') return <ProjectConfig scope={scope} />
  if (page === 'logs' || page === 'usage' || page === 'queue' || page === 'storage') {
    const View = page === 'logs' ? OpsLogs : page === 'queue' ? OpsRuntime : page === 'storage' ? OpsStorage : OpsUsage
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
        <button className="cv-button ml-auto" disabled={loading} onClick={refresh}>
          刷新
        </button>
      </div>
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
          items={items}
          error={error}
          stale={stale}
          loading={loading}
          now={now}
          scopeProjects={graphScope}
          onOpenIssue={openIssue}
          onOpenTeam={onGraphOpenTeam}
        />
      ) : (
        <>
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
          {error && (
            <p role="alert" className="cv-error">
              {stale ? `刷新失败，显示的是上次结果：${error}` : error}
            </p>
          )}
          {results.length === 0 && !error && (
            <p role="status" className="text-sm text-inkMuted">
              {loading
                ? '正在加载工单…'
                : needle || status
                  ? '没有匹配的工单'
                  : '暂无开放工单'}
            </p>
          )}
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
function ProjectConfig({ scope }: { scope: ProjectScope }) {
  const { project, info, read } = scope
  const notices = projectReadNotices(project, info, read, 'config')
  const historicalOnly =
    Boolean(read.error) || (read.loaded && !read.returned.includes(project))
  return (
    <section aria-label="项目配置" data-testid="project-config" className="space-y-4">
      <div className="flex flex-wrap items-center gap-3">
        <div className="min-w-0">
          <h1 className="text-2xl font-semibold">项目配置</h1>
          <p className="mt-1 text-xs text-inkMuted">
            只读查看当前项目与生效交付规则，不替代交付审批，也不保存或切换规则。
          </p>
        </div>
        <button
          type="button"
          className="cv-button ml-auto"
          disabled={read.loading}
          onClick={scope.retry}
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
        <ProjectRules project={info} />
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
