import { useMemo, useState } from 'react'
import { Layers, Plus, RefreshCw } from 'lucide-react'
import { todoActionLabel } from '../todoModel'
import DependencyGraph from '../ops/DependencyGraph'
import ProjectIssueRow from '../ops/ProjectIssueRow'
import { RuntimeProjectCard } from '../ops/ProjectQueue'
import { QueueRows } from '../ops/RuntimeProjects'
import { useRunClock } from '../../lib/useRunClock'
import LiveIssueDetail from './LiveIssueDetail'
import { useWorkbenchData } from './useWorkbenchData'
import {
  pendingStrip,
  scopedProjects,
  scopedQueueProjects,
  sessionRows,
  teamQueueCount,
  workbenchItemKey,
} from './workbenchModel'

// Issue #1084: the workbench home. One screen concentrates the daily
// console: the 全部项目/单项目 scope switch, the 待我处理 action strip,
// the 工单与依赖 area (list / dependency graph / merge queue with a live
// detail panel) and the 需求讨论 (Intake) multi-session navigation. The
// existing per-project pages (工单列表, 待我处理, 合并队列, 新建需求)
// remain unchanged; this view aggregates across the scope and hands every
// action back to the existing navigation contracts.

type Area = 'issues' | 'intake'
type IssueView = 'list' | 'graph' | 'queue'

interface Props {
  projects: string[]
  active: boolean
  onOpenIssue: (project: string, issue: string, tab?: 'body') => void
  onOpenSession: (project: string, id: string, issueId?: string) => void
  onSwitchProject: (project: string) => void
  onNewSession: () => void
  onOpenTodo: () => void
}

const ISSUE_VIEWS: { id: IssueView; label: string }[] = [
  { id: 'list', label: '列表视图' },
  { id: 'graph', label: '依赖关系图' },
  { id: 'queue', label: '合并队列' },
]

export default function WorkbenchHome({
  projects,
  active,
  onOpenIssue,
  onOpenSession,
  onSwitchProject,
  onNewSession,
  onOpenTodo,
}: Props) {
  const [scope, setScope] = useState('')
  const [area, setArea] = useState<Area>('issues')
  const [view, setView] = useState<IssueView>('list')
  const [selected, setSelected] = useState<string | null>(null)
  const data = useWorkbenchData({ projects, scope, active })
  const clockActive = active && area === 'issues' && view !== 'queue'
  const now = useRunClock(clockActive)
  const scopeProjects = useMemo(() => scopedProjects(projects, scope), [projects, scope])
  const strip = useMemo(() => pendingStrip(data.items), [data.items])
  const sessions = useMemo(() => sessionRows(data.convs, scope), [data.convs, scope])
  const queueProjects = useMemo(() => scopedQueueProjects(data.status, scope), [data.status, scope])
  const selectedItem =
    (selected ? data.items.find((it) => workbenchItemKey(it) === selected) : undefined) ?? null
  const refreshAll = () => {
    data.refreshItems()
    data.refreshConvs()
    data.refreshStatus()
  }
  const pill = 'rounded-lg px-2.5 py-1 text-xs ring-1'
  const pillActive = 'bg-accentSoft font-medium text-accent ring-accent'
  const pillIdle = 'bg-surface text-inkMuted ring-line hover:text-ink'
  return (
    <div data-testid="workbench-home" className="min-w-0 space-y-4">
      {/* Scope bar + area tabs */}
      <div className="flex flex-col gap-3 rounded-xl border border-line bg-surfaceRaised p-3 lg:flex-row lg:items-center lg:justify-between">
        <div
          role="group"
          aria-label="项目范围"
          className="flex flex-wrap items-center gap-1.5 text-xs"
        >
          <span className="font-semibold text-inkMuted">项目范围：</span>
          <button
            type="button"
            data-testid="workbench-scope-all"
            aria-pressed={scope === ''}
            className={`${pill} ${scope === '' ? pillActive : pillIdle}`}
            onClick={() => setScope('')}
          >
            全部项目
          </button>
          {projects.map((p) => (
            <button
              key={p}
              type="button"
              data-testid={`workbench-scope-${p}`}
              aria-pressed={scope === p}
              className={`${pill} ${scope === p ? pillActive : pillIdle}`}
              onClick={() => setScope(p)}
            >
              {p}
            </button>
          ))}
        </div>
        <div role="tablist" aria-label="工作台视图" className="flex flex-wrap items-center gap-1.5">
          <button
            type="button"
            role="tab"
            aria-selected={area === 'issues'}
            data-testid="workbench-area-issues"
            className={`${pill} px-3 py-1.5 ${area === 'issues' ? pillActive : pillIdle}`}
            onClick={() => setArea('issues')}
          >
            工单与依赖
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={area === 'intake'}
            data-testid="workbench-area-intake"
            className={`${pill} px-3 py-1.5 ${area === 'intake' ? pillActive : pillIdle}`}
            onClick={() => setArea('intake')}
          >
            需求讨论 (Intake)
          </button>
        </div>
      </div>

      {/* 待我处理 action strip */}
      <section aria-label="待我处理" data-testid="workbench-todo-strip" className="space-y-2 rounded-xl border border-line border-l-4 border-l-accent bg-surfaceRaised p-3">
        <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
          <span className="font-bold text-ink">
            待我处理（{data.itemsError && !data.itemsStale ? '未知' : strip.total}）— 需要你拍板的审批与确认
          </span>
          <button type="button" className="underline underline-offset-2 text-accent" onClick={onOpenTodo}>
            打开待我处理页
          </button>
        </div>
        {strip.entries.length > 0 ? (
          <ul className="grid gap-2 md:grid-cols-2">
            {strip.entries.map(({ item, kinds }) => (
              <li key={workbenchItemKey(item)}>
                <button
                  type="button"
                  data-testid={`workbench-todo-${item.project}-${item.issue.id}`}
                  onClick={() => onOpenIssue(item.project, item.issue.id)}
                  className="flex w-full items-center justify-between gap-3 rounded-lg bg-surface p-2.5 text-left text-xs ring-1 ring-line hover:ring-accent"
                >
                  <span className="min-w-0">
                    <span className="block truncate font-bold text-ink">
                      [{item.project}] #{item.issue.id} {item.issue.title}
                    </span>
                    <span className="text-inkMuted">{kinds.map((k) => todoActionLabel[k]).join(' / ')}</span>
                  </span>
                </button>
              </li>
            ))}
          </ul>
        ) : (
          data.itemsError && !data.itemsStale ? null : (
            <p role="status" className="text-xs text-inkMuted">
              {data.itemsLoading && !data.itemsStale ? '正在读取工单…' : '暂无待处理工单。'}
            </p>
          )
        )}
      </section>

      {area === 'intake' ? (
        <IntakeSessions
          sessions={sessions}
          scopeAll={!scope}
          error={data.convsError}
          stale={data.convsStale}
          loaded={data.convsLoaded}
          onOpenSession={(row) => onOpenSession(row.project, row.conv.id, row.conv.issue_id)}
          onSwitchProject={onSwitchProject}
          onNewSession={onNewSession}
          onRetry={data.refreshConvs}
        />
      ) : (
        <section aria-label="工单与依赖" className="space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            <div role="tablist" aria-label="工单视图" className="flex items-center gap-1.5">
              {ISSUE_VIEWS.map(({ id, label }) => (
                <button
                  key={id}
                  type="button"
                  role="tab"
                  aria-selected={view === id}
                  data-testid={`workbench-view-${id}`}
                  className={`${pill} ${view === id ? pillActive : pillIdle}`}
                  onClick={() => setView(id)}
                >
                  {label}
                </button>
              ))}
            </div>
            <span className="text-xs text-inkMuted">共 {data.items.length} 张工单 · 累计计时统一（#1070）</span>
            <button
              type="button"
              className="cv-button ml-auto inline-flex items-center gap-1.5"
              onClick={refreshAll}
            >
              <RefreshCw size={14} aria-hidden="true" /> 刷新
            </button>
          </div>
          {data.itemsError && (
            <p role="alert" data-testid="workbench-items-error" className="cv-error">
              {data.itemsStale ? `刷新失败，显示的是上次结果：${data.itemsError}` : data.itemsError}
              <button type="button" className="ml-2 underline" onClick={data.refreshItems}>
                重试
              </button>
            </p>
          )}
          {data.statusError && (
            <p role="alert" data-testid="workbench-status-error" className="cv-error">
              {data.statusStale ? `运行态刷新失败，队列与实时活动显示上次快照：${data.statusError}` : data.statusError}
              <button type="button" className="ml-2 underline" onClick={data.refreshStatus}>
                重试
              </button>
            </p>
          )}
          {view === 'list' ? (
            <div className="grid items-start gap-4 lg:grid-cols-[minmax(0,1fr)_20rem]">
              <div className="min-w-0">
                {data.items.length === 0 && !data.itemsError ? (
                  <p role="status" className="text-sm text-inkMuted">
                    {data.itemsLoading ? '正在加载工单…' : '当前范围内暂无开放工单'}
                  </p>
                ) : (
                  <ul className="space-y-2" aria-label="工单列表">
                    {data.items.map((it) => (
                      <li
                        key={workbenchItemKey(it)}
                        className={`rounded-xl bg-surfaceRaised ring-1 ${
                          selectedItem && workbenchItemKey(selectedItem) === workbenchItemKey(it)
                            ? 'ring-accent'
                            : 'ring-line'
                        }`}
                      >
                      <ProjectIssueRow
                        item={it}
                        now={now}
                        onOpen={onOpenIssue}
                        onPreview={() => setSelected(workbenchItemKey(it))}
                        previewing={selectedItem ? workbenchItemKey(selectedItem) === workbenchItemKey(it) : false}
                      />
                      </li>
                    ))}
                  </ul>
                )}
              </div>
              <LiveIssueDetail item={selectedItem} now={now} status={data.status} onOpenIssue={onOpenIssue} />
            </div>
          ) : view === 'graph' ? (
            <DependencyGraph
              items={data.items}
              error={data.itemsError}
              stale={data.itemsStale}
              loading={data.itemsLoading}
              now={now}
              scopeProjects={scopeProjects}
              excludedItemKeys={[]}
              onOpenIssue={onOpenIssue}
            />
          ) : (
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,16rem),1fr))] items-start gap-3" data-testid="workbench-queue">
              {queueProjects.length === 0 ? (
                <p role="status" className="text-sm text-inkMuted">
                  {data.statusError ? '合并队列读取失败，可重试。' : '正在读取运行态…'}
                </p>
              ) : (
                queueProjects.map((p) => (
                  <RuntimeProjectCard
                    key={p.name}
                    project={p}
                    workload={
                      <span className="text-xs text-inkMuted">
                        {teamQueueCount(data.status, p.name)} 个活跃 Team
                      </span>
                    }
                  >
                    <QueueRows entries={p.queue} source={{ project: p.name, onOpenIssue }} />
                  </RuntimeProjectCard>
                ))
              )}
            </div>
          )}
        </section>
      )}
    </div>
  )
}

function IntakeSessions({
  sessions,
  scopeAll,
  error,
  stale,
  loaded,
  onOpenSession,
  onSwitchProject,
  onNewSession,
  onRetry,
}: {
  sessions: ReturnType<typeof sessionRows>
  scopeAll: boolean
  error: string | null
  stale: boolean
  loaded: boolean
  onOpenSession: (row: ReturnType<typeof sessionRows>[number]) => void
  onSwitchProject: (project: string) => void
  onNewSession: () => void
  onRetry: () => void
}) {
  return (
    <section aria-label="需求讨论" className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-sm font-semibold">需求讨论会话（{sessions.length}）</h2>
        <span className="text-xs text-inkMuted">多会话切换 · 讨论确认后才创建工单</span>
        <button type="button" data-testid="workbench-new-session" className="cv-button ml-auto inline-flex items-center gap-1.5" onClick={onNewSession}>
          <Plus size={15} aria-hidden="true" /> 新建需求讨论
        </button>
      </div>
      {error && (
        <p role="alert" data-testid="workbench-convs-error" className="cv-error">
          {stale ? `刷新失败，显示的是上次结果：${error}` : error}
          <button type="button" className="ml-2 underline" onClick={onRetry}>
            重试
          </button>
        </p>
      )}
      {sessions.length > 0 ? (
        <ul className="space-y-2" aria-label="需求讨论会话">
          {sessions.map(({ conv, title, project }) => (
            <li key={conv.id} className="flex flex-wrap items-center gap-2 rounded-xl bg-surfaceRaised p-3 ring-1 ring-line">
              <span className="inline-flex items-center gap-1 rounded bg-surface px-2 py-0.5 text-xs text-inkMuted ring-1 ring-line">
                <Layers size={12} aria-hidden="true" /> {project}
              </span>
              <button
                type="button"
                data-testid={`workbench-session-${conv.id}`}
                className="min-w-0 flex-1 break-words text-left text-sm font-medium text-accent hover:underline"
                onClick={() => onOpenSession({ conv, title, project })}
              >
                {title}
              </button>
              {scopeAll && (
                <button
                  type="button"
                  className="rounded px-2 py-0.5 text-xs text-inkMuted underline hover:text-ink"
                  onClick={() => onSwitchProject(project)}
                >
                  切换到该项目
                </button>
              )}
            </li>
          ))}
        </ul>
      ) : loaded && !error ? (
        <p role="status" className="text-sm text-inkMuted">
          当前范围内暂无需求讨论会话，可新建一个。
        </p>
      ) : !loaded && !error ? (
        <p role="status" className="text-sm text-inkMuted">正在读取会话列表…</p>
      ) : null}
    </section>
  )
}
