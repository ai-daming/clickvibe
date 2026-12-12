/**
 * Issue #454 client-compatibility fixture: a task in the ordinary `queued`
 * state that carries the daemon's optional `task.external_wait` overlay on
 * both the list snapshot and the flattened task detail. Exactly the JSON
 * shape agreed for #454 — nothing else changes against the pre-#454 wire.
 */

export const EXTERNAL_WAIT_TASK_ID = 'qa-external-wait'

export const EXTERNAL_WAIT_OVERLAY = {
  phase: 'review',
  class: 'retryable',
  reason: 'review wait: transient reviewer outage',
  attempts: 2,
  first_failed_at: '2026-02-10T09:00:00Z',
  next_attempt_at: '2026-02-10T09:05:00Z',
}

/** One list-snapshot row: queued + external_wait (GET /api/v1/tasks). */
export function externalWaitTask() {
  return {
    id: EXTERNAL_WAIT_TASK_ID,
    issue_key: 'ai-daming/clickvibe#454',
    repo: 'ai-daming/clickvibe',
    issue_number: 454,
    title: 'Fixture: externally waiting while queued',
    state: 'queued',
    branch: '',
    pr_number: 0,
    pr_url: '',
    depends_on: [],
    review_rounds: 0,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    steering: [],
    external_wait: { ...EXTERNAL_WAIT_OVERLAY },
    created_at: '2026-02-10T08:50:00Z',
    updated_at: '2026-02-10T09:05:00Z',
    revision: 3,
  }
}

/** List snapshot for the external-wait mode (GET /api/v1/tasks). */
export function externalWaitTasks() {
  return { tasks: [externalWaitTask()], stream_cursor: '42' }
}

/** Flattened detail payload (GET /api/v1/tasks/{id}): queued, no attention. */
export function externalWaitTaskDetail() {
  return {
    ...externalWaitTask(),
    branch: 'clickvibe/issue-454',
    base_branch: '',
    effective_base_branch: '',
    default_base_branch: '',
    pending_effect: '',
    review_report: '',
    lead_replies: [],
    run_tree: [],
    runs: [],
    attention: null,
  }
}
