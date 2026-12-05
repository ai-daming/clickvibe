/**
 * Task detail page: the execution trace/log panel, the actor/mailbox panel
 * and the state-aware human controls + task details.
 *
 * Composition rules:
 * - Full-width layout that fits the `h-dvh` flex main; the three panels
 *   scroll locally (>=1024px: three columns ordered Actor, Execution Trace,
 *   Controls & details; below: keyboard-accessible tabs "Logs & trace" /
 *   "Actors & mailbox" / "Controls & details", with every panel kept
 *   mounted so controls, drafts and the log virtualizer survive tab
 *   toggles — the hidden log panel stays in a finite measurable offscreen
 *   container marked inert/aria-hidden). Selecting a run or actor on
 *   mobile opens the logs tab; the log panel truly fills its column via
 *   flex.
 * - Live updates arrive only through the injected `subscribeToEvents` and
 *   are matched against this task BY PAYLOAD via `matchTaskEvent`; log
 *   progress events never trigger detail refreshes. A stream resync
 *   invalidates the whole snapshot.
 * - An actor click selects the actor's LATEST associated run in the shared
 *   task.runs ID namespace; the legacy run selector and keyboard
 *   roving-tabindex tabs are preserved.
 * - Reads are session-guarded; failures (including a failed task GET) are
 *   panel-local with manual retry in the initial view.
 * - Writes are single-attempt idempotent actions; after any failure the task
 *   and actor queries refresh, and controls stay unavailable until a fresh
 *   snapshot succeeds.
 */

import { useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, ExternalLink } from 'lucide-react'
import type { ComponentType, KeyboardEvent as ReactKeyboardEvent, ReactNode } from 'react'
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { Link } from 'react-router'
import { type ApiFailure, asApiFailure, describeSessionFailure } from '@/lib/api-error'
import type { SSEMessage } from '@/lib/sse'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'
import { ActorPanel } from './actor-panel'
import { type ActionDrafts, type ActionFailureView, TaskControls, updateDraft } from './task-controls'
import {
  createActionIdempotencyKey,
  invalidateTaskQueries,
  postTaskAction,
  taskActorsKey,
  taskDetailKey,
  useTaskActors,
  useTaskDetail,
} from './task-detail-api'
import {
  buildActionRequest,
  describeActionFailure,
  describeRun,
  type EventRefreshScope,
  formatDuration,
  formatTimestamp,
  formatTokens,
  type HeldActionRetry,
  humanizeTaskState,
  isAmbiguousFailure,
  latestActorRunId,
  matchTaskEvent,
  type PlannedAction,
  planTaskActions,
  resolveAttempt,
  retryGuardFromSnapshot,
  selectRunId,
  stripLegacyDiagnostic,
  type TaskActionId,
  type TaskDetailData,
  type TaskRun,
  type TaskState,
  taskStateTone,
  toControlSnapshot,
  validateActionText,
} from './task-detail-model'
export interface TaskDetailPageProps {
  taskId: string
  LogPanel: ComponentType<{ taskId: string; runId: number; backend?: string }>
  Markdown: ComponentType<{ children: string }>
  /** Optional live event source; without it the page renders the snapshot only. */
  subscribeToEvents?: (listener: (message: SSEMessage) => void, onResync?: () => void) => () => void
}

const DESKTOP_QUERY = '(min-width: 1024px)'
/** Mobile tab order: logs first, details last; the desktop grid uses the same order. */
const TAB_IDS = ['logs', 'actors', 'controls'] as const
type TabId = (typeof TAB_IDS)[number]
const TAB_LABELS: Record<TabId, string> = {
  logs: 'Logs & trace',
  actors: 'Actors & mailbox',
  controls: 'Controls & details',
}
/** Panel id/testid per tab; TaskControls already owns `panel-controls` internally. */
const PANEL_IDS: Record<TabId, string> = {
  logs: 'panel-logs',
  actors: 'panel-actors',
  controls: 'panel-details',
}

function subscribeDesktop(callback: () => void): () => void {
  const query = window.matchMedia(DESKTOP_QUERY)
  query.addEventListener('change', callback)
  return () => query.removeEventListener('change', callback)
}

/** >=1024px renders three columns; below that, tabs. SSR-safe. */
function useIsDesktop(): boolean {
  return useSyncExternalStore(
    subscribeDesktop,
    () => window.matchMedia(DESKTOP_QUERY).matches,
    () => typeof window !== 'undefined' && window.matchMedia(DESKTOP_QUERY).matches,
  )
}

const BADGE_TONES: Record<string, string> = {
  queued: 'border-border bg-muted text-muted-foreground',
  active: 'border-sky-300 bg-sky-50 text-sky-800',
  attention: 'border-amber-300 bg-amber-50 text-amber-800',
  done: 'border-emerald-300 bg-emerald-50 text-emerald-800',
  cancelled: 'border-red-300 bg-red-50 text-red-800',
  unknown: 'border-border bg-muted text-muted-foreground',
}

interface WriteState {
  busyAction: TaskActionId | null
  failure: ActionFailureView | null
  held: ReadonlyMap<string, HeldActionRetry>
}

function actionIntent(action: PlannedAction, text: string): string {
  return JSON.stringify([action.id, text])
}

function useTaskActions(taskId: string) {
  const queryClient = useQueryClient()
  const [write, setWrite] = useState<WriteState>({ busyAction: null, failure: null, held: new Map() })
  const busy = useRef(false)
  const held = useRef(new Map<string, HeldActionRetry>())

  const submit = async (
    renderedAction: PlannedAction,
    rawText: string,
    renderedDetail: TaskDetailData,
  ): Promise<void> => {
    if (busy.current) return
    const session = useSessionStore.getState()
    if (session.token === null) return
    const isCurrentSession = () => useSessionStore.getState().sessionId === session.sessionId

    // Reject clicks from a superseded render or an invalidated snapshot,
    // including a refresh that is paused or has failed with cached data.
    const query = queryClient.getQueryState<TaskDetailData>(taskDetailKey(taskId))
    if (
      query?.status !== 'success' ||
      query.fetchStatus !== 'idle' ||
      query.isInvalidated ||
      query.data !== renderedDetail
    )
      return
    const snapshot = toControlSnapshot(renderedDetail)
    const action = planTaskActions(snapshot).find((candidate) => candidate.id === renderedAction.id)
    if (!action?.enabled) return
    const validation = validateActionText(action, rawText)
    if (!validation.ok) return

    // Holds are independent for each normalized draft. Dismissing a message
    // or submitting a different draft cannot forget an unknown outcome.
    const intent = actionIntent(action, validation.value)
    const resolution = resolveAttempt(held.current.get(intent) ?? null, action, snapshot, validation.value)
    if (resolution.kind === 'blocked') {
      setWrite((current) => ({
        ...current,
        failure: { actionId: action.id, actionLabel: action.label, message: resolution.reason, ambiguous: false },
      }))
      return
    }
    const key = resolution.kind === 'reuse' ? resolution.key : createActionIdempotencyKey()
    const body =
      resolution.kind === 'reuse' ? resolution.body : buildActionRequest(action, snapshot, validation.value).body

    busy.current = true
    setWrite((current) => ({ ...current, busyAction: action.id, failure: null }))
    let failure: ActionFailureView | null = null
    try {
      await postTaskAction({ token: session.token, taskId, endpoint: action.endpoint, body, idempotencyKey: key })
      held.current.delete(intent)
    } catch (cause) {
      if (!isCurrentSession()) return
      const diagnostic = asApiFailure(cause, session.token)
      if (diagnostic.kind === 'unauthorized') {
        useSessionStore.getState().expire(describeSessionFailure(diagnostic))
        return
      }
      const ambiguous = isAmbiguousFailure(diagnostic)
      if (ambiguous) {
        held.current.set(intent, {
          key,
          endpoint: action.endpoint,
          body,
          text: validation.value,
          guard: retryGuardFromSnapshot(snapshot),
        })
      } else {
        held.current.delete(intent)
      }
      failure = {
        actionId: action.id,
        actionLabel: action.label,
        message: describeActionFailure(action.label, diagnostic),
        ambiguous,
      }
    } finally {
      if (isCurrentSession()) {
        invalidateTaskQueries(queryClient, taskId)
        setWrite({ busyAction: null, failure, held: new Map(held.current) })
      }
      busy.current = false
    }
  }

  const dismissFailure = () => setWrite((current) => ({ ...current, failure: null }))
  return { write, submit, dismissFailure }
}

/**
 * The task detail page. Stable testids: `task-detail-page`, `back-link`,
 * `task-state-badge`, `task-revision`, `task-tabs`, `panel-logs`,
 * `panel-actors`, `panel-details`, `tab-<id>`, `run-list`, `run-select`,
 * `selected-run`, `review-report`, `attention-card`, `log-panel-container`,
 * `task-retry`, `task-refresh-error`.
 */
export function TaskDetailPage(props: TaskDetailPageProps) {
  return <TaskDetail key={props.taskId} {...props} />
}

function TaskDetail({ taskId, LogPanel, Markdown, subscribeToEvents }: TaskDetailPageProps) {
  const detailQuery = useTaskDetail(taskId)
  const actorsQuery = useTaskActors(taskId)
  // The context client keeps every read/write/refresh inside the provider tree.
  const queryClient = useQueryClient()
  const isDesktop = useIsDesktop()
  const [tab, setTab] = useState<TabId>('controls')
  const [selectedRun, setSelectedRun] = useState<number | null>(null)
  const [drafts, setDrafts] = useState<ActionDrafts>({})
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([])

  const detail = detailQuery.data ?? null
  const snapshot = useMemo(() => (detail !== null ? toControlSnapshot(detail) : null), [detail])
  const { write, submit, dismissFailure } = useTaskActions(taskId)

  const snapshotFresh = detailQuery.isSuccess && detailQuery.fetchStatus === 'idle'
  const refreshFailed = detail !== null && detailQuery.isError
  const heldRetry =
    snapshot === null
      ? null
      : (planTaskActions(snapshot).find((action) => {
          const text = drafts[action.id] ?? ''
          const validated = validateActionText(action, text)
          if (!validated.ok) return false
          const hold = write.held.get(actionIntent(action, validated.value))
          return hold !== undefined && resolveAttempt(hold, action, snapshot, text).kind === 'reuse'
        })?.id ?? null)

  // Task-scoped SSE refreshes: match by payload with an early return before
  // parsing unrelated/log progress; a resync invalidates the whole snapshot.
  useEffect(() => {
    if (subscribeToEvents === undefined) return
    const session = useSessionStore.getState()
    if (session.token === null) return
    const sessionId = session.sessionId
    const isCurrent = () => useSessionStore.getState().sessionId === sessionId

    const applyScope = (scope: EventRefreshScope) => {
      if (!isCurrent()) return
      void queryClient.invalidateQueries({ queryKey: taskDetailKey(taskId) })
      if (scope === 'detail+actors') {
        void queryClient.invalidateQueries({ queryKey: taskActorsKey(taskId) })
      }
    }

    return subscribeToEvents(
      (message) => {
        const scope = matchTaskEvent(message, taskId)
        if (scope !== null) applyScope(scope)
      },
      () => {
        if (!isCurrent()) return
        invalidateTaskQueries(queryClient, taskId)
      },
    )
  }, [subscribeToEvents, taskId, queryClient])

  const runs: TaskRun[] = detail?.runs ?? []
  const runId = selectRunId(runs, selectedRun)
  const selected = runs.find((run) => run.id === runId) ?? null
  const actors = actorsQuery.data?.actors ?? []
  // Each actor's individually recorded turns in the shared namespace, newest
  // first, so the panel can offer the latest-actor button plus one button
  // per older turn.
  const actorTurns = useMemo(() => {
    const map = new Map<string, TaskRun[]>()
    for (const actor of actors) {
      const own = runs.filter((run) => run.actor_id === actor.id).sort((a, b) => b.id - a.id)
      map.set(actor.id, own)
    }
    return map
  }, [actors, runs])

  /**
   * Selecting a run (actor card, actor turn or legacy selector) lands in the
   * same shared `selectedRun` state. On mobile a selection from another tab
   * opens the Logs tab and moves focus to the Logs tab button (selection
   * follows focus); a selection made from inside the Logs panel — the run
   * selector — never steals focus.
   */
  const selectRun = (nextRunId: number) => {
    setSelectedRun(nextRunId)
    if (!isDesktop && tab !== 'logs') {
      setTab('logs')
      tabRefs.current[TAB_IDS.indexOf('logs')]?.focus()
    }
  }

  /**
   * An actor click opens that actor's LATEST turn from task.runs (shared ID
   * namespace, highest run ID); the legacy run selector and the per-turn
   * buttons still reach every individual turn.
   */
  const selectActor = (actorId: string) => {
    const nextRunId = latestActorRunId(runs, actorId)
    if (nextRunId === null) return
    selectRun(nextRunId)
  }

  const onTabKeyDown = (event: ReactKeyboardEvent) => {
    const index = TAB_IDS.indexOf(tab)
    let next: number
    switch (event.key) {
      case 'ArrowRight':
      case 'ArrowDown':
        next = (index + 1) % TAB_IDS.length
        break
      case 'ArrowLeft':
      case 'ArrowUp':
        next = (index + TAB_IDS.length - 1) % TAB_IDS.length
        break
      case 'Home':
        next = 0
        break
      case 'End':
        next = TAB_IDS.length - 1
        break
      default:
        return
    }
    event.preventDefault()
    const nextTab = TAB_IDS[next]
    if (nextTab === undefined) return
    setTab(nextTab)
    tabRefs.current[next]?.focus()
  }

  const panelVisible = (id: TabId): boolean => isDesktop || tab === id
  const logsActive = panelVisible('logs')
  const actorsActive = panelVisible('actors')
  const controlsActive = panelVisible('controls')

  const panelShell = 'flex min-h-0 min-w-0 flex-col overflow-hidden rounded-lg border bg-card'
  const actorsClass = actorsActive ? cn(panelShell, isDesktop ? '' : 'flex-1') : 'hidden'
  const controlsClass = controlsActive ? cn(panelShell, isDesktop ? '' : 'flex-1') : 'hidden'
  // When inactive on mobile the log panel moves to a finite, measurable
  // offscreen box (absolute inset-3 inside the relative panels area,
  // visibility:hidden keeps layout/measurement for a mounted virtualizer,
  // unlike display:none) marked inert + aria-hidden. When active it truly
  // fills the panel via flex.
  const logsPanelClass = logsActive
    ? cn(panelShell, isDesktop ? '' : 'flex-1')
    : 'pointer-events-none invisible absolute inset-3 flex flex-col overflow-hidden rounded-lg border bg-card'

  return (
    <div data-testid="task-detail-page" className="flex h-full min-h-0 min-w-0 flex-col">
      <header className="flex shrink-0 flex-col gap-2 border-b bg-card px-3 py-2 sm:px-4">
        <div className="flex min-w-0 items-center gap-2">
          <Link
            to="/tasks"
            data-testid="back-link"
            aria-label="Back to tasks"
            className="inline-flex h-9 shrink-0 items-center gap-1 rounded-md px-2 text-sm font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
          >
            <ArrowLeft aria-hidden className="size-4" />
            <span>Tasks</span>
          </Link>
          <div className="ml-1 flex min-w-0 flex-1 items-center gap-2">
            <h1 className="min-w-0 truncate text-base font-semibold" title={detail?.title}>
              {detail?.title ?? 'Task'}
            </h1>
            {detail !== null && (
              <>
                <span
                  data-testid="task-state-badge"
                  data-state={detail.state}
                  className={cn(
                    'shrink-0 rounded-full border px-2 py-0.5 text-xs font-medium',
                    BADGE_TONES[taskStateTone(detail.state)],
                  )}
                >
                  {humanizeTaskState(detail.state)}
                </span>
                <span className="hidden shrink-0 text-xs text-muted-foreground sm:inline" data-testid="task-revision">
                  rev {detail.revision}
                </span>
              </>
            )}
          </div>
        </div>
        <div
          role="tablist"
          aria-label="Task sections"
          data-testid="task-tabs"
          onKeyDown={onTabKeyDown}
          className="flex min-w-0 gap-1 lg:hidden"
        >
          {TAB_IDS.map((id, tabIndex) => (
            <button
              key={id}
              ref={(node) => {
                tabRefs.current[tabIndex] = node
              }}
              type="button"
              role="tab"
              id={`tab-${id}`}
              aria-selected={tab === id}
              aria-controls={PANEL_IDS[id]}
              data-testid={`tab-${id}`}
              tabIndex={tab === id ? 0 : -1}
              onClick={() => setTab(id)}
              className={cn(
                'min-h-9 flex-1 rounded-md px-2 text-sm font-medium transition-colors',
                tab === id
                  ? 'bg-primary text-primary-foreground'
                  : 'text-muted-foreground hover:bg-accent hover:text-foreground',
              )}
            >
              {TAB_LABELS[id]}
            </button>
          ))}
        </div>
      </header>

      <div
        data-testid="task-panels"
        className={cn(
          'min-h-0 min-w-0 flex-1',
          isDesktop
            ? 'grid grid-cols-[minmax(0,0.95fr)_minmax(0,1.3fr)_minmax(0,1.05fr)] gap-3 p-3'
            : 'relative flex min-h-0 flex-col p-3',
        )}
      >
        {/* Actors + mailbox (first desktop column) */}
        <div
          id="panel-actors"
          role="tabpanel"
          aria-labelledby="tab-actors"
          className={actorsClass}
          data-testid="panel-actors"
        >
          <div className="min-h-0 flex-1 overflow-y-auto p-3">
            <ActorPanel
              actors={actorsQuery.data?.actors ?? []}
              mailbox={actorsQuery.data?.mailbox ?? []}
              isLoading={actorsQuery.isPending}
              error={actorsQuery.isError ? asApiFailure(actorsQuery.error) : null}
              onRetry={() => void actorsQuery.refetch()}
              onSelectActor={selectActor}
              onSelectActorRun={selectRun}
              selectedRunId={runId}
              turns={actorTurns}
            />
          </div>
        </div>

        {/* Execution trace + logs for the selected run (second desktop column) */}
        <div
          id="panel-logs"
          role="tabpanel"
          aria-labelledby="tab-logs"
          className={logsPanelClass}
          data-testid="panel-logs"
          data-offscreen={!logsActive}
          aria-hidden={!logsActive}
          inert={!logsActive}
        >
          <div className="flex shrink-0 items-center gap-2 border-b px-3 py-2">
            <h2 className="text-sm font-semibold">Logs</h2>
            <label
              className="ml-auto flex min-w-0 items-center gap-1 text-xs text-muted-foreground"
              htmlFor="run-select"
            >
              Run
              <select
                id="run-select"
                data-testid="run-select"
                value={runId === null ? '' : String(runId)}
                onChange={(event) => {
                  const value = Number(event.target.value)
                  if (Number.isFinite(value) && value > 0) selectRun(value)
                }}
                className="max-w-52 min-w-0 rounded-md border border-input bg-background px-2 py-1 text-sm outline-none focus:ring-2 focus:ring-primary/40"
              >
                {runId === null && <option value="">No runs</option>}
                {runs.map((run) => (
                  <option key={run.id} value={run.id}>
                    {describeRun(run)}
                  </option>
                ))}
              </select>
            </label>
          </div>
          <div className="flex min-h-0 min-w-0 flex-1 flex-col" data-testid="log-panel-container">
            {runId !== null ? (
              <LogPanel taskId={taskId} runId={runId} {...(selected !== null ? { backend: selected.backend } : {})} />
            ) : (
              <p className="p-3 text-xs text-muted-foreground" data-testid="logs-empty">
                No runs have been recorded for this task yet.
              </p>
            )}
          </div>
        </div>

        {/* Controls + details (third desktop column) */}
        <div
          id="panel-details"
          role="tabpanel"
          aria-labelledby="tab-controls"
          className={controlsClass}
          data-testid="panel-details"
        >
          <div className="min-h-0 flex-1 overflow-y-auto p-3">
            {refreshFailed && <TaskRefreshError onRetry={() => void detailQuery.refetch()} />}
            {detail === null ? (
              detailQuery.isError ? (
                <TaskReadError failure={asApiFailure(detailQuery.error)} onRetry={() => void detailQuery.refetch()} />
              ) : (
                <p className="text-sm text-muted-foreground" data-testid="task-loading">
                  Loading task…
                </p>
              )
            ) : (
              <TaskOverview
                detail={detail}
                runs={runs}
                selected={selected}
                onSelectRun={selectRun}
                Markdown={Markdown}
                controls={
                  snapshot !== null && (
                    <TaskControls
                      state={snapshot.task.state as TaskState}
                      pendingEffect={snapshot.task.pending_effect ?? ''}
                      plan={planTaskActions(snapshot)}
                      busyAction={write.busyAction}
                      failure={write.failure}
                      heldRetry={heldRetry}
                      snapshotFresh={snapshotFresh}
                      drafts={drafts}
                      onDraftChange={(actionId, value) =>
                        setDrafts((previous) => updateDraft(previous, actionId, value))
                      }
                      onSubmit={(action, text) => void submit(action, text, detail)}
                      onDismissFailure={dismissFailure}
                    />
                  )
                }
              />
            )}
          </div>
        </div>
      </div>
    </div>
  )
}

function TaskReadError({ failure, onRetry }: { failure: ApiFailure; onRetry: () => void }) {
  return (
    <div
      role="status"
      data-testid="task-error"
      className="rounded-lg border border-red-300 bg-red-50 p-3 text-xs text-red-800"
    >
      <p className="font-medium">The task snapshot could not be loaded.</p>
      <p className="wrap-anywhere mt-1">{describeSessionFailure(failure)}</p>
      <button
        type="button"
        onClick={onRetry}
        data-testid="task-retry"
        className="mt-2 min-h-8 rounded-md border border-red-300 bg-white px-2 py-1 text-xs font-medium text-red-800 hover:bg-red-100"
      >
        Retry
      </button>
    </div>
  )
}

function TaskOverview({
  detail,
  runs,
  selected,
  onSelectRun,
  Markdown,
  controls,
}: {
  detail: TaskDetailData
  runs: TaskRun[]
  selected: TaskRun | null
  onSelectRun: (runId: number) => void
  Markdown: ComponentType<{ children: string }>
  controls: ReactNode | null
}) {
  return (
    <div className="flex min-w-0 flex-col gap-4">
      <section className="flex min-w-0 flex-col gap-2" aria-label="Task summary" data-testid="task-summary">
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
          <span className="font-medium text-foreground" data-testid="task-issue-key">
            {detail.repo}#{detail.issue_number}
          </span>
          {detail.branch !== undefined && detail.branch !== '' && (
            <span className="truncate font-mono" title={detail.branch}>
              {detail.branch}
            </span>
          )}
          {detail.pr_url !== undefined && detail.pr_url !== '' && (
            <a
              href={detail.pr_url}
              target="_blank"
              rel="noreferrer"
              className="inline-flex items-center gap-0.5 text-primary hover:underline"
              data-testid="task-pr-link"
            >
              PR #{detail.pr_number ?? '?'}
              <ExternalLink aria-hidden className="size-3" />
            </a>
          )}
          <span>review rounds {detail.review_rounds}</span>
          <span className="wrap-anywhere">created {formatTimestamp(detail.created_at)}</span>
          <span className="wrap-anywhere">updated {formatTimestamp(detail.updated_at)}</span>
        </div>
        {detail.depends_on.length > 0 && (
          <p className="wrap-anywhere text-xs text-muted-foreground" data-testid="task-depends">
            Depends on: {detail.depends_on.join(', ')}
          </p>
        )}
        {detail.reconcile_reason !== undefined && detail.reconcile_reason !== '' && (
          <p
            className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 px-2 py-1 text-xs text-amber-800"
            data-testid="reconcile-reason"
          >
            {stripLegacyDiagnostic(detail.reconcile_reason)}
          </p>
        )}
        {detail.attention !== null && (
          <div
            className="rounded-lg border border-amber-300 bg-amber-50 p-2.5"
            data-testid="attention-card"
            data-kind={detail.attention.kind}
          >
            <p className="text-xs font-medium text-amber-800">
              Open attention #{detail.attention.id} · {detail.attention.kind} · rev {detail.attention.revision}
            </p>
            {/* Legacy daemon-appended guidance is stripped only from a
                reconcile_required prompt in the reconcile state; any other
                attention prompt (e.g. an agent-authored needs_input question)
                renders verbatim. */}
            <p className="wrap-anywhere mt-1 text-xs text-amber-900">
              {detail.state === 'reconcile' && detail.attention.kind === 'reconcile_required'
                ? stripLegacyDiagnostic(detail.attention.prompt_text)
                : detail.attention.prompt_text}
            </p>
          </div>
        )}
        {detail.review_report !== undefined && detail.review_report !== '' && (
          <section
            aria-label="Review report"
            data-testid="review-report"
            className="rounded-lg border bg-background p-3"
          >
            <h3 className="mb-2 text-sm font-semibold">Review report</h3>
            <Markdown>{detail.review_report}</Markdown>
          </section>
        )}
      </section>

      {/* Controls sit above the (unbounded) run history so actions stay
          reachable without scrolling past every run. */}
      {controls}

      <section className="flex min-w-0 flex-col gap-1.5" aria-label="Runs" data-testid="runs-section">
        <h2 className="text-sm font-semibold">
          Runs <span className="text-xs font-normal text-muted-foreground">({runs.length})</span>
        </h2>
        {runs.length === 0 ? (
          <p className="text-xs text-muted-foreground" data-testid="runs-empty">
            No runs have been recorded for this task yet.
          </p>
        ) : (
          <ul className="flex min-w-0 flex-col gap-1.5" data-testid="run-list">
            {runs.map((run) => {
              const isSelected = selected?.id === run.id
              return (
                <li key={run.id}>
                  <button
                    type="button"
                    onClick={() => onSelectRun(run.id)}
                    aria-pressed={isSelected}
                    data-testid="run-item"
                    data-run-id={run.id}
                    className={cn(
                      'w-full min-w-0 rounded-md border px-2.5 py-1.5 text-left text-xs transition-colors',
                      isSelected ? 'border-primary bg-accent' : 'border-border bg-background hover:bg-accent/60',
                    )}
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <span className="shrink-0 font-semibold tabular-nums">#{run.id}</span>
                      <span className="min-w-0 truncate capitalize">{run.role || run.stage || 'run'}</span>
                      <span
                        className="ml-auto shrink-0 rounded-full border border-border bg-muted px-1.5 py-px font-medium"
                        data-status={run.status}
                      >
                        {run.status}
                      </span>
                    </span>
                    <span className="wrap-anywhere mt-0.5 block text-muted-foreground">
                      {run.status === 'starting' || run.status === 'running'
                        ? `started ${formatTimestamp(run.started_at)}`
                        : formatDuration(run.duration_ms)}{' '}
                      · {formatTokens(run.tokens_in, run.tokens_out)}
                      {run.changed_files.length > 0
                        ? ` · ${run.changed_files.length} file${run.changed_files.length === 1 ? '' : 's'} changed`
                        : ''}
                    </span>
                  </button>
                </li>
              )
            })}
          </ul>
        )}
        {selected !== null && (
          <div className="rounded-lg border bg-background p-2.5" data-testid="selected-run" data-run-id={selected.id}>
            <p className="text-xs font-medium">
              Run #{selected.id} · {selected.role || selected.stage || 'run'} · attempt {selected.attempt} ·{' '}
              {selected.backend}
              {selected.model !== '' ? ` ${selected.model}` : ''}
            </p>
            <p className="mt-0.5 text-xs text-muted-foreground">
              {selected.finished_at !== undefined
                ? `finished ${formatTimestamp(selected.finished_at)} · ${formatDuration(selected.duration_ms)}`
                : `started ${formatTimestamp(selected.started_at)}`}{' '}
              · {formatTokens(selected.tokens_in, selected.tokens_out)}
            </p>
            {selected.changed_files.length > 0 ? (
              <ul className="mt-1.5 flex flex-col gap-0.5" data-testid="selected-run-files">
                {selected.changed_files.map((file) => (
                  <li key={file} className="wrap-anywhere break-all font-mono text-xs text-muted-foreground">
                    {file}
                  </li>
                ))}
              </ul>
            ) : (
              <p className="mt-1.5 text-xs text-muted-foreground">No changed files recorded.</p>
            )}
          </div>
        )}
      </section>
    </div>
  )
}

/**
 * Local actionable retry for a failed refresh after a write: cached data
 * stays on screen, so this banner explains the staleness and re-runs the
 * detail query.
 */
export function TaskRefreshError({ onRetry }: { onRetry: () => void }) {
  return (
    <div
      role="status"
      data-testid="task-refresh-error"
      className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 p-2.5 text-xs text-amber-800"
    >
      <p>
        The refresh after the last action failed — the snapshot below may be outdated. Review it before acting, or retry
        the refresh.
      </p>
      <button
        type="button"
        onClick={onRetry}
        data-testid="task-refresh-retry"
        className="mt-1.5 min-h-8 rounded-md border border-amber-300 bg-white px-2 py-1 font-medium text-amber-800 hover:bg-amber-100"
      >
        Retry refresh
      </button>
    </div>
  )
}
