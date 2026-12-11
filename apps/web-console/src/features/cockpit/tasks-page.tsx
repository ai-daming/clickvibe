import { ListTodo } from 'lucide-react'
import { useMemo, useState } from 'react'
import { type AttentionRecord, TASK_STATES, type TaskRecord } from '@/api/tasks'
import { NodeStatusCard } from '@/components/node-status-card'
import { needsAttention, retryAttentionRecovery, useCockpitStore } from '@/features/cockpit/event-cache'
import {
  AttentionRecoveryNotice,
  byRecentUpdate,
  failureMessage,
  STATE_LABELS,
  TaskList,
  TasksErrorCard,
} from '@/features/cockpit/task-bits'
import { taskMatchesQuery } from '@/features/cockpit/task-search'
import { useTasks } from '@/features/cockpit/use-tasks'

const BOARD_GROUPS: ReadonlyArray<{ key: string; heading: string; states: readonly string[] }> = [
  { key: 'attention', heading: 'Needs attention', states: ['needs_input', 'ready_to_merge', 'reconcile'] },
  { key: 'active', heading: '正在干活', states: ['running', 'reviewing', 'merging'] },
  { key: 'queued', heading: '正在排队', states: ['queued', 'waiting_deps'] },
  { key: 'closed', heading: 'Closed', states: ['merged', 'cancelled'] },
]

/**
 * `/tasks` cockpit: the attention queue leads, the filterable board/list
 * follows, and the compact node status card stays reachable below the task
 * content (the M1 node card keeps its test ids and recovery badges).
 */
export function TasksPage() {
  const query = useTasks()
  const resyncPending = useCockpitStore((state) => state.tasksResyncPending)
  const recoveryFailures = useCockpitStore((state) => state.attentionRecoveryFailures)
  const recoveryBusy = useCockpitStore((state) => state.attentionRecoveryBusy)
  const [search, setSearch] = useState('')
  const [stateFilter, setStateFilter] = useState('all')
  const [repoFilter, setRepoFilter] = useState('')
  const [view, setView] = useState<'board' | 'list'>('board')

  const snapshot = query.data
  const tasks: TaskRecord[] = snapshot?.tasks ?? []
  const attentions = snapshot?.attentions
  const attention = tasks.filter((task) => needsAttention(task, attentions)).sort(byRecentUpdate)

  // Project options come from the whole snapshot (independent of the search
  // and state filters); repoFilter is never reset on refresh. A project that
  // vanishes from the snapshot keeps its option (and its filtering) until the
  // operator picks another project or returns to All projects.
  const repoOptions = useMemo(() => {
    const repos = new Set<string>()
    for (const task of snapshot?.tasks ?? []) {
      if (task.repo !== '') repos.add(task.repo)
    }
    return [...repos].sort()
  }, [snapshot])
  const repoMissing = repoFilter !== '' && !repoOptions.includes(repoFilter)
  const renderedRepos = repoMissing ? [...repoOptions, repoFilter].sort() : repoOptions

  const needle = search.trim().toLowerCase()
  const filtered = tasks.filter(
    (task) =>
      (repoFilter === '' || task.repo === repoFilter) &&
      (stateFilter === 'all' || task.state === stateFilter) &&
      taskMatchesQuery(task, needle),
  )

  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6" data-testid="tasks-page">
      <div className="mb-4 flex min-w-0 flex-wrap items-center gap-2">
        <ListTodo aria-hidden className="size-5 shrink-0 text-primary" />
        <h1 className="text-lg font-semibold">Tasks</h1>
        {resyncPending && query.error === null && (
          <span
            role="status"
            aria-live="polite"
            data-testid="tasks-resync"
            className="inline-flex items-center rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px text-xs font-medium text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
          >
            Refreshing task snapshot…
          </span>
        )}
      </div>

      {query.isPending && query.error === null ? (
        <p className="mb-4 text-sm text-muted-foreground" data-testid="tasks-loading">
          Loading tasks…
        </p>
      ) : query.error !== null ? (
        <TasksErrorCard message={failureMessage(query.error)} onRetry={() => void query.refetch()} />
      ) : (
        <>
          <section aria-labelledby="tasks-attention-heading" className="mb-6" data-testid="attention-queue">
            <h2 id="tasks-attention-heading" className="mb-2 text-sm font-semibold text-amber-800 dark:text-amber-300">
              Needs your attention
            </h2>
            {attention.length === 0 ? (
              <p className="text-sm text-muted-foreground" data-testid="attention-empty">
                Nothing is waiting on a human decision right now.
              </p>
            ) : (
              <TaskList tasks={attention} attentions={attentions} />
            )}
            <AttentionRecoveryNotice
              failures={recoveryFailures}
              busy={recoveryBusy}
              onRetry={() => retryAttentionRecovery()}
            />
          </section>
          <div
            className="-mx-1 mb-4 flex min-w-0 items-center gap-2 overflow-x-auto px-1 py-1 sm:mx-0 sm:flex-wrap sm:overflow-x-visible sm:px-0"
            data-testid="tasks-controls"
          >
            <input
              type="search"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder="Search title, repo, branch…"
              aria-label="Search tasks"
              data-testid="tasks-search"
              className="h-10 min-w-48 shrink-0 grow basis-56 rounded-lg border border-input bg-transparent px-3 text-sm outline-none placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-3 sm:min-w-0 sm:shrink"
            />
            <select
              value={repoFilter}
              onChange={(event) => setRepoFilter(event.target.value)}
              aria-label="Filter by project"
              data-testid="tasks-repo-filter"
              className="h-10 min-w-0 max-w-[10rem] shrink-0 rounded-lg border border-input bg-transparent px-2 text-sm outline-none focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-3 sm:max-w-60"
            >
              <option value="">All projects</option>
              {renderedRepos.map((repo) => (
                <option key={repo} value={repo}>
                  {repo}
                </option>
              ))}
            </select>
            <select
              value={stateFilter}
              onChange={(event) => setStateFilter(event.target.value)}
              aria-label="Filter by state"
              data-testid="tasks-state-filter"
              className="h-10 min-w-0 shrink-0 rounded-lg border border-input bg-transparent px-2 text-sm outline-none focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-3"
            >
              <option value="all">All states</option>
              {TASK_STATES.map((state) => (
                <option key={state} value={state}>
                  {STATE_LABELS[state] ?? state}
                </option>
              ))}
            </select>
            <div className="flex min-w-0 shrink-0 items-center gap-1" role="group" aria-label="View">
              <button
                type="button"
                aria-pressed={view === 'board'}
                onClick={() => setView('board')}
                data-testid="tasks-view-board"
                className="flex h-10 items-center rounded-lg border px-3 text-sm font-medium hover:bg-accent/40 aria-pressed:bg-primary aria-pressed:text-primary-foreground"
              >
                Board
              </button>
              <button
                type="button"
                aria-pressed={view === 'list'}
                onClick={() => setView('list')}
                data-testid="tasks-view-list"
                className="flex h-10 items-center rounded-lg border px-3 text-sm font-medium hover:bg-accent/40 aria-pressed:bg-primary aria-pressed:text-primary-foreground"
              >
                List
              </button>
            </div>
          </div>
          {tasks.length === 0 && repoFilter === '' ? (
            <p className="text-sm text-muted-foreground" data-testid="tasks-empty">
              No tasks yet. Intake arrives through the Feishu bridge and GitHub issues.
            </p>
          ) : filtered.length === 0 ? (
            <p className="text-sm text-muted-foreground" data-testid="tasks-filtered-empty">
              No tasks match the current filters.
            </p>
          ) : view === 'list' ? (
            <TaskList tasks={filtered} attentions={attentions} />
          ) : (
            <Board tasks={filtered} attentions={attentions} />
          )}
        </>
      )}

      <div className="mt-6">
        <NodeStatusCard />
      </div>
    </div>
  )
}

/** Accessible four-column board (single column below 640px). */
function Board({
  tasks,
  attentions,
}: {
  tasks: TaskRecord[]
  attentions: Record<string, AttentionRecord> | undefined
}) {
  const grouped = BOARD_GROUPS.map((group) => ({
    ...group,
    items: tasks.filter((task) => group.states.includes(task.state)),
  }))
  const coveredStates = new Set(BOARD_GROUPS.flatMap((group) => [...group.states]))
  const other = tasks.filter((task) => !coveredStates.has(task.state))
  const columns = other.length > 0 ? [...grouped, { key: 'other', heading: 'Other', items: other }] : grouped

  return (
    <div className="grid grid-cols-1 gap-4 sm:grid-cols-4" data-testid="tasks-board">
      {columns.map((column) => (
        <section key={column.key} aria-labelledby={`board-${column.key}`} className="min-w-0">
          {/* Inline flow (not a nowrap flex row) so narrow columns near the sm
              breakpoint wrap the heading instead of clipping it. */}
          <h3
            id={`board-${column.key}`}
            className="mb-2 text-xs font-semibold tracking-wide text-muted-foreground uppercase"
          >
            {column.heading} <span className="tabular-nums">({column.items.length})</span>
          </h3>
          {column.items.length === 0 ? (
            <p className="text-xs text-muted-foreground">Empty</p>
          ) : (
            <TaskList tasks={column.items} attentions={attentions} />
          )}
        </section>
      ))}
    </div>
  )
}
