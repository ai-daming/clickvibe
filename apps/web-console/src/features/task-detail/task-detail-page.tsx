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
 * - The selected run's active status (starting/running) is passed to the log
 *   panel so an active run follows new entries by default; a status-only
 *   update never remounts or resets the panel.
 * - Writes are single-attempt idempotent actions; after any failure the task
 *   and actor queries refresh, and controls stay unavailable until a fresh
 *   snapshot succeeds.
 */

import { useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, ExternalLink } from 'lucide-react'
import type { ComponentType, KeyboardEvent as ReactKeyboardEvent, ReactNode } from 'react'
import { useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react'
import { Link, useSearchParams } from 'react-router'
import { externalWaitSummary, PartialDeliveryBadge, showsPartialDelivery } from '@/features/cockpit/task-bits'
import { type ApiFailure, asApiFailure, describeSessionFailure } from '@/lib/api-error'
import type { SSEMessage } from '@/lib/sse'
import { cn } from '@/lib/utils'
import { useSessionStore } from '@/session/store'
import { ActorPanel } from './actor-panel'
import { DeliveryHistoryPanel } from './delivery-history-panel'
import { ExternalMergeEvidence } from './external-merge-evidence'
import { PartialDeliveryPanel } from './partial-delivery-panel'
import { ProtectedPathsEvidence } from './protected-paths'
import { ReviewEvidence } from './review-evidence'
import { parseReviewReport } from './review-report'
import { type ActionDrafts, type HeldResolutionView, TaskControls, updateDraft } from './task-controls'
import { invalidateTaskQueries, taskActorsKey, taskDetailKey, useTaskActors, useTaskDetail } from './task-detail-api'
import {
  buildActorForest,
  describeActionRecovery,
  describeRun,
  type EventRefreshScope,
  formatDuration,
  formatTimestamp,
  formatTokens,
  httpsReviewLink,
  latestActorRunId,
  matchTaskEvent,
  planTaskActions,
  resolveAttempt,
  reviewReportBaseline,
  runIsActive,
  selectRunId,
  stateBadgeLabel,
  stripLegacyDiagnostic,
  type TaskActionId,
  type TaskDetailData,
  type TaskRun,
  type TaskState,
  taskLeadReplies,
  taskStateTone,
  toControlSnapshot,
  validateActionText,
} from './task-detail-model'
import { actionIntent, useTaskActions } from './use-task-actions'

export interface TaskDetailPageProps {
  taskId: string
  LogPanel: ComponentType<{ taskId: string; runId: number; backend?: string; active?: boolean }>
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
  active: 'border-sky-300 bg-sky-50 text-sky-800 dark:border-sky-500/40 dark:bg-sky-500/10 dark:text-sky-300',
  attention:
    'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300',
  done: 'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-500/40 dark:bg-emerald-500/10 dark:text-emerald-300',
  cancelled: 'border-red-300 bg-red-50 text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300',
  unknown: 'border-border bg-muted text-muted-foreground',
}

/**
 * The task detail page. Stable testids: `task-detail-page`, `back-link`,
 * `task-state-badge`, `task-revision`, `task-tabs`, `panel-logs`,
 * `panel-actors`, `panel-details`, `tab-<id>`, `run-list`, `run-node`,
 * `run-children`, `run-select`, `selected-run`, `review-report`,
 * `review-report-brief`, `review-report-summary`, `attention-card`,
 * `log-panel-container`, `task-retry`, `task-refresh-error`.
 */

/**
 * Display boundary for the persisted review report: verdict-shaped texts
 * (parseReviewReport) render decisionBrief first, then the summary, as two
 * SEPARATE Markdown blocks an unclosed construct cannot swallow; anything
 * else keeps the original text verbatim.
 */
function ReviewReportMarkdown({ report, Markdown }: { report: string; Markdown: ComponentType<{ children: string }> }) {
  const verdict = parseReviewReport(report)
  if (verdict === null) return <Markdown>{report}</Markdown>
  return (
    <>
      {verdict.decisionBrief !== undefined && (
        <div data-testid="review-report-brief">
          <Markdown>{verdict.decisionBrief}</Markdown>
        </div>
      )}
      <div data-testid="review-report-summary">
        <Markdown>{verdict.summary}</Markdown>
      </div>
    </>
  )
}

export function TaskDetailPage(props: TaskDetailPageProps) {
  return <TaskDetail key={props.taskId} {...props} />
}

function TaskDetail({ taskId, LogPanel, Markdown, subscribeToEvents }: TaskDetailPageProps) {
  const detailQuery = useTaskDetail(taskId)
  const actorsQuery = useTaskActors(taskId)
  // The context client keeps every read/write/refresh inside the provider tree.
  const queryClient = useQueryClient()
  const isDesktop = useIsDesktop()
  const [searchParams] = useSearchParams()
  const [tab, setTab] = useState<TabId>(() => (searchParams.get('tab') === 'logs' ? 'logs' : 'controls'))
  const [selectedRun, setSelectedRun] = useState<number | null>(null)
  const [drafts, setDrafts] = useState<ActionDrafts>({})
  const [reviewDraft, setReviewDraft] = useState<{ scope: string; value: string } | null>(null)
  const reviewAdmin = useSessionStore((state) => state.phase === 'ready' && state.user?.role === 'admin')
  const tabRefs = useRef<(HTMLButtonElement | null)[]>([])

  const detail = detailQuery.data ?? null
  const { write, submit, dismissFailure, takeoverForbidden, staleTakeoverRevision } = useTaskActions(taskId)
  const canReview = reviewAdmin && !takeoverForbidden && staleTakeoverRevision !== detail?.attention?.revision
  const snapshot = useMemo(() => (detail !== null ? toControlSnapshot(detail, canReview) : null), [detail, canReview])
  const takeover = detail?.attention?.review_takeover
  // A held verdict opens fresh attention on the same review. Keep proof
  // drafts for those requirements while submit uses the current attention.
  const reviewScope = takeover
    ? JSON.stringify([
        takeover.pr_number,
        takeover.candidate_sha,
        takeover.base_branch,
        takeover.base_sha,
        takeover.issue_digest,
        takeover.run_id,
        takeover.requirements?.map(({ kind, name, command, command_from_evidence, description }) => [
          kind,
          name,
          command,
          command_from_evidence,
          description,
        ]),
      ])
    : ''
  const actionDrafts = useMemo<ActionDrafts>(
    () => ({
      ...drafts,
      review_takeover: reviewDraft?.scope === reviewScope ? reviewDraft.value : '',
    }),
    [drafts, reviewDraft, reviewScope],
  )

  const snapshotFresh = detailQuery.isSuccess && detailQuery.fetchStatus === 'idle'
  const refreshFailed = detail !== null && detailQuery.isError
  // Precedence mirrors the cockpit row: persisted bound target, valid
  // explicit declaration, then the projected repository default. The badge
  // and 'Explicit target' warning stay tied to a declaration; the default
  // alone renders as plain text. Approval guards keep reading the
  // authoritative effective_base_branch only (see toControlSnapshot).
  const target = detail?.effective_base_branch || detail?.base_branch || detail?.default_base_branch
  const approval = detail?.attention
  // The attention can precede the task revision, but cannot belong to a
  // future revision or a different task. This only gates branch display.
  const freshApproval =
    snapshotFresh &&
    detail?.id === taskId &&
    detail.state === 'ready_to_merge' &&
    approval?.kind === 'ready_to_merge' &&
    approval.status === 'open' &&
    approval.task_id === taskId &&
    Number.isSafeInteger(approval.revision) &&
    approval.revision > 0 &&
    approval.revision <= detail.revision
  // Held ambiguous-attempt resolution per action, mirroring the submit policy
  // exactly (plan enabled-ness, guarded revision/attention/effect, byte-exact
  // body). Only computed on a FRESH snapshot: while the refresh is pending or
  // has failed with cached data there is no retry offer at all. An edited
  // draft has no hold under its new intent and stays submittable.
  const heldResolutions = useMemo(() => {
    if (snapshot === null || !snapshotFresh) return {}
    const map: Partial<Record<TaskActionId, HeldResolutionView>> = {}
    for (const action of planTaskActions(snapshot)) {
      const text = actionDrafts[action.id] ?? ''
      const validated = validateActionText(action, text)
      if (!validated.ok) continue
      const hold = write.held.get(actionIntent(action, validated.value))
      if (hold === undefined) continue
      const resolution = resolveAttempt(hold, action, snapshot, text)
      if (resolution.kind === 'reuse') map[action.id] = { kind: 'reuse' }
      else if (resolution.kind === 'blocked') map[action.id] = { kind: 'blocked', reason: resolution.reason }
    }
    return map
  }, [snapshot, snapshotFresh, actionDrafts, write.held])

  // Recovery for an ambiguous failure is derived at RENDER time from the
  // CURRENT fresh snapshot under the exact submit policy: a later SSE or
  // query refresh immediately re-evaluates (and suppresses) a stale replay.
  // No separate readback GET is issued; while the snapshot is pending or a
  // cached refresh failed, the original failure stays untouched.
  const failureView = useMemo(() => {
    const failure = write.failure
    if (failure === null || failure.hold === null) return failure
    if (!snapshotFresh || snapshot === null) return failure
    return { ...failure, recovery: describeActionRecovery(failure.actionLabel, failure.hold, snapshot) }
  }, [write.failure, snapshotFresh, snapshot])

  // Task-scoped SSE refreshes: match by payload with an early return before
  // parsing unrelated/log progress; a resync invalidates the whole snapshot.
  useEffect(() => {
    if (subscribeToEvents === undefined) return
    const session = useSessionStore.getState()
    if (session.phase !== 'ready') return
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
  // Default-follow: runs in the starting/running states keep the log panel on
  // the live tail; the predicate is the model's own active-run evidence.
  const selectedActive = selected !== null && runIsActive(selected)
  const actors = actorsQuery.data?.actors ?? []
  // Lead → Worker/Reviewer actor forest from flat parent_run_id evidence:
  // turns grouped/sorted per actor, unanimous cross-actor parents nested,
  // everything unresolved kept as a visible root.
  const forest = useMemo(() => buildActorForest(actors, runs), [actors, runs])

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
                  {stateBadgeLabel(detail.state, detail.partial_delivery)}
                </span>
                {/* Decision recorded but not delivered yet: the state label
                    stays ordinary, the marker alone signals the agreement. */}
                {detail.state !== 'merged' && showsPartialDelivery(detail.state, detail.partial_delivery) && (
                  <PartialDeliveryBadge />
                )}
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
              taskId={taskId}
              actors={actorsQuery.data?.actors ?? []}
              mailbox={actorsQuery.data?.mailbox ?? []}
              isLoading={actorsQuery.isPending}
              error={actorsQuery.isError ? asApiFailure(actorsQuery.error) : null}
              onRetry={() => void actorsQuery.refetch()}
              onSelectActor={selectActor}
              onSelectActorRun={selectRun}
              selectedRunId={runId}
              forest={forest}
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
              <LogPanel
                taskId={taskId}
                runId={runId}
                {...(selected !== null ? { backend: selected.backend } : {})}
                active={selectedActive}
              />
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
            {refreshFailed && (
              <TaskRefreshError failure={asApiFailure(detailQuery.error)} onRetry={() => void detailQuery.refetch()} />
            )}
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
                target={target}
                freshApproval={freshApproval}
                protectedPaths={
                  detail.id === taskId && <ProtectedPathsEvidence detail={detail} snapshotFresh={snapshotFresh} />
                }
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
                      failure={failureView}
                      heldResolutions={heldResolutions}
                      snapshotFresh={snapshotFresh}
                      approvalTarget={freshApproval ? target : undefined}
                      drafts={actionDrafts}
                      reviewTakeover={takeover}
                      onDraftChange={(actionId, value) => {
                        if (actionId === 'review_takeover') setReviewDraft({ scope: reviewScope, value })
                        else setDrafts((previous) => updateDraft(previous, actionId, value))
                      }}
                      onSubmit={(action, text) => {
                        void submit(action, text, detail).then((accepted) => {
                          if (accepted && action.requiresText && action.id !== 'review_takeover') {
                            setDrafts((previous) =>
                              previous[action.id] === text ? updateDraft(previous, action.id, '') : previous,
                            )
                          }
                        })
                      }}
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
      className="rounded-lg border border-red-300 bg-red-50 p-3 text-xs text-red-800 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300"
    >
      <p className="font-medium">The task snapshot could not be loaded.</p>
      <p className="wrap-anywhere mt-1">{describeSessionFailure(failure)}</p>
      <button
        type="button"
        onClick={onRetry}
        data-testid="task-retry"
        className="mt-2 min-h-8 rounded-md border border-red-300 bg-white px-2 py-1 text-xs font-medium text-red-800 hover:bg-red-100 dark:border-red-500/40 dark:bg-red-500/10 dark:text-red-300 dark:bg-red-500/10 dark:hover:bg-red-500/20"
      >
        Retry
      </button>
    </div>
  )
}

function TaskOverview({
  detail,
  target,
  freshApproval,
  protectedPaths,
  runs,
  selected,
  onSelectRun,
  Markdown,
  controls,
}: {
  detail: TaskDetailData
  target: string | undefined
  freshApproval: boolean
  protectedPaths: ReactNode
  runs: TaskRun[]
  selected: TaskRun | null
  onSelectRun: (runId: number) => void
  Markdown: ComponentType<{ children: string }>
  controls: ReactNode | null
}) {
  const replies = taskLeadReplies(detail.lead_replies, detail.id)
  const prLink = httpsReviewLink(detail.pr_url)
  const externalMerge =
    detail.state === 'merged' && detail.external_merge?.source === 'github_external' ? detail.external_merge : undefined
  const partialDelivery = detail.partial_delivery
  const report = detail.review_report
  const reportCandidate = externalMerge && report ? reviewReportBaseline(report) : null
  return (
    <div className="flex min-w-0 flex-col gap-4">
      <section className="flex min-w-0 flex-col gap-2" aria-label="Task summary" data-testid="task-summary">
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
          <span className="font-medium text-foreground" data-testid="task-issue-key">
            {detail.repo}#{detail.issue_number}
          </span>
          {(detail.branch || target) && (
            <span className="min-w-0 wrap-anywhere font-mono">
              {detail.branch}
              {detail.branch && target && ' → '}
              {target && detail.base_branch ? (
                <span className="rounded-full border border-amber-300 bg-amber-50 px-1.5 py-px text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300">
                  {target}
                </span>
              ) : (
                target
              )}
            </span>
          )}
          {prLink !== undefined && (
            <a
              href={prLink}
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
            className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 px-2 py-1 text-xs text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
            data-testid="reconcile-reason"
          >
            {stripLegacyDiagnostic(detail.reconcile_reason)}
          </p>
        )}
        {detail.external_wait && (
          <p className="wrap-anywhere text-xs text-muted-foreground" data-testid="task-external-wait">
            {externalWaitSummary(detail.external_wait, formatTimestamp)}
          </p>
        )}
        {externalMerge && <ExternalMergeEvidence merge={externalMerge} reviewedSha={detail.reviewed_sha} />}
        {partialDelivery !== undefined && showsPartialDelivery(detail.state, partialDelivery) && (
          <PartialDeliveryPanel partial={partialDelivery} merged={detail.state === 'merged'} />
        )}
        {detail.delivery_history !== undefined && <DeliveryHistoryPanel history={detail.delivery_history} />}
        {detail.attention !== null && (
          <div
            className="rounded-lg border border-amber-300 bg-amber-50 p-2.5 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
            data-testid="attention-card"
            data-kind={detail.attention.kind}
          >
            <p className="text-xs font-medium text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300">
              Open attention #{detail.attention.id} · {detail.attention.kind} · rev {detail.attention.revision}
            </p>
            {/* Legacy daemon-appended guidance is stripped only from a
                reconcile_required prompt in the reconcile state; any other
                attention prompt (e.g. an agent-authored needs_input question)
                renders verbatim. */}
            <p className="wrap-anywhere mt-1 text-xs text-amber-900 dark:text-amber-200">
              {detail.state === 'reconcile' && detail.attention.kind === 'reconcile_required'
                ? stripLegacyDiagnostic(detail.attention.prompt_text)
                : detail.attention.prompt_text}
            </p>
            {freshApproval && detail.attention.external_refs?.protected_branch && (
              <p className="mt-1 wrap-anywhere text-xs font-medium text-amber-900 dark:text-amber-200">
                Protected branch approval required for {target || detail.attention.external_refs.protected_branch}
              </p>
            )}
            {freshApproval && detail.base_branch && (
              <p className="mt-1 wrap-anywhere text-xs font-medium text-amber-900 dark:text-amber-200">
                Explicit target {target}
              </p>
            )}
            {protectedPaths}
          </div>
        )}
        <ReviewEvidence detail={detail} onSelectRun={onSelectRun} />
        {report && (
          <section
            aria-label="Review report"
            data-testid="review-report"
            className="rounded-lg border bg-background p-3"
          >
            <h3 className="mb-2 text-sm font-semibold">Review report</h3>
            {externalMerge && (
              <p className="mb-2 text-xs text-muted-foreground">
                Report candidate ·{' '}
                {reportCandidate ? <code className="wrap-anywhere">{reportCandidate}</code> : 'Unknown'}
                {reportCandidate &&
                  reportCandidate !== externalMerge.candidate_sha &&
                  ' · differs from the merged candidate'}
              </p>
            )}
            <ReviewReportMarkdown report={report} Markdown={Markdown} />
          </section>
        )}
      </section>

      {/* Controls sit above the (unbounded) run history so actions stay
          reachable without scrolling past every run. */}
      {controls}
      {replies.length > 0 && (
        <section aria-label="Lead replies" aria-live="polite" className="flex min-w-0 flex-col gap-2">
          <h2 className="text-sm font-semibold">Lead replies</h2>
          {replies.map((reply) => (
            <p
              key={reply.decision_id}
              className="wrap-anywhere rounded-lg border bg-background p-2 text-sm"
              data-testid="lead-reply"
            >
              {reply.text}
            </p>
          ))}
        </section>
      )}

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
 * Local actionable retry for a failed refresh: cached data stays on screen,
 * so this generic banner explains the staleness with the actual redacted GET
 * failure cause and re-runs the detail query. It never attributes the
 * failure to a previous action.
 */
export function TaskRefreshError({ failure, onRetry }: { failure: ApiFailure | null; onRetry: () => void }) {
  return (
    <div
      role="status"
      data-testid="task-refresh-error"
      className="wrap-anywhere rounded-lg border border-amber-300 bg-amber-50 p-2.5 text-xs text-amber-800 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300"
    >
      <p>
        The task refresh failed — the snapshot below may be outdated. Review it before acting, or retry the refresh.
      </p>
      {failure !== null && (
        <p className="wrap-anywhere mt-1" data-testid="task-refresh-error-cause">
          {describeSessionFailure(failure)}
        </p>
      )}
      <button
        type="button"
        onClick={onRetry}
        data-testid="task-refresh-retry"
        className="mt-1.5 min-h-8 rounded-md border border-amber-300 bg-white px-2 py-1 font-medium text-amber-800 hover:bg-amber-100 dark:border-amber-500/40 dark:bg-amber-500/10 dark:text-amber-300 dark:bg-amber-500/10 dark:hover:bg-amber-500/20"
      >
        Retry refresh
      </button>
    </div>
  )
}
