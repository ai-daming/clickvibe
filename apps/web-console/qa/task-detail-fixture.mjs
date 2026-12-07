// Committed fixture state for the task-detail Browser QA scenario.
//
// Everything here is deterministic, synthetic test data: it mirrors the
// daemon wire contract (docs/contracts/daemon-api.openapi.yaml) without any
// private content. The scenario drives the BUILT web console against this
// fixture via the loopback server in ./server.mjs.
//
// Shape highlights:
// - `task.runs` unions task runs with legacy actor turns in ONE shared ID
//   namespace (3, 9, 15, 20 — interleaved, never contiguous).
// - Actor `actor-worker-1` owns turns 9 and 15, so "latest associated run"
//   must resolve to 15 (highest ID), not the first list entry.
// - Run 20 is the newest run overall and is the default selection.
// - The Lead → Worker/Reviewer actor hierarchy in the ActorPanel derives
//   from flat `parent_run_id` evidence only: run 20 (actor-reviewer) and
//   turn 15 (actor-worker-1) both point at run 3 (actor-lead), so BOTH the
//   reviewer li and the worker li nest inside the lead li; the parentless
//   legacy turn 9 alone would leave the worker as a root. The soak runs 16
//   and 18 are actorless and undelegated, so they stay in the flat run
//   list/selector only.
// - Counts stay honest: legacy turn 9 was interrupted before finishing
//   ("—", no duration), while finished turns show recorded durations.

export const TASK_ID = 'qa-task-270'
export const OTHER_TASK_ID = 'qa-task-other'
export const MISSING_TASK_ID = 'qa-task-missing'
/** The fixture worker actor id (the lead/reviewer ids are literal strings). */
export const ACTOR_ID = 'actor-worker-1'
export const TOKEN = 'fixture-valid-token'
export const TOKEN_KEY = 'clickvibe.console.token'
/**
 * Shared QA constant: exact NDJSON entry count of the soak run (run 18) that
 * the windowed browser groups drive. The harness imports this value for its
 * paging, cursor and tail assertions — never a second literal.
 */
export const SOAK_RUN_LINES = 10_000

/** RFC3339 second timestamps, one per line, strictly monotonic per run. */
const runTimestampFrom = (startHour) => (index) => {
  const total = startHour * 3600 + index
  const pad = (value) => String(value).padStart(2, '0')
  return `2026-02-10T${pad(Math.floor(total / 3600))}:${pad(Math.floor((total % 3600) / 60))}:${pad(total % 60)}Z`
}

/**
 * Shared QA constants for the byte-budget soak run (run 16): a handful of
 * multi-megabyte UTF-8 rows. Reading more than one full page always crosses
 * the console's 2 MiB run-log window budget (run-log-window.ts
 * RUN_LOG_WINDOW_BYTES), so the browser must cut the page at a row boundary
 * and recover the skipped rows through follow-up absolute offsets.
 */
export const HEAVY_RUN_ID = 16
export const HEAVY_RUN_LINE_COUNT = 5

/**
 * Shared QA constants for the ACTIVE soak run (run 17): a status-running run
 * whose log spans more than one page (three pages: two full 200-line pages
 * plus a tail page). It is the default-follow browser evidence: opening it
 * still issues exactly ONE bounded initial GET; the next real matching
 * run.progress/run.finished main-SSE frames then walk the server cursors
 * (200 → 400 → tail, including the raced append) without any click on
 * Go to live. The ID stays below run 20 so the default selection (and the
 * shared LATEST_RUN_ID evidence) is unchanged.
 */
export const ACTIVE_RUN_ID = 17
export const ACTIVE_RUN_LINES = 450
const ACTIVE_START_HOUR = 4
const activeTimestamp = runTimestampFrom(ACTIVE_START_HOUR)
const ACTIVE_RUN_LINES_DATA = Array.from({ length: ACTIVE_RUN_LINES }, (_, index) => ({
  ts: activeTimestamp(index),
  type: 'message',
  detail: `Active soak output line ${index + 1} of ${ACTIVE_RUN_LINES}.`,
  tokens_in: 14 + (index % 3),
  tokens_out: index % 4,
}))
// One filler unit is 'é' (2 UTF-8 bytes) + '🚀' (4 UTF-8 bytes) = 6 bytes.
const HEAVY_FILLER_UNIT = 'é🚀'
const HEAVY_FILLER_UNIT_BYTES = 6
// Just over half the 2 MiB window budget: any SECOND such row in one page
// forces the window cut, while one row alone still fits (the newest row is
// always retained intact).
const HEAVY_ROW_TARGET_BYTES = 1_250_000
const HEAVY_FILLER = HEAVY_FILLER_UNIT.repeat(Math.ceil(HEAVY_ROW_TARGET_BYTES / HEAVY_FILLER_UNIT_BYTES))
const HEAVY_START_HOUR = 5
const heavyTimestamp = runTimestampFrom(HEAVY_START_HOUR)
/**
 * Shared wire serialization for fixture NDJSON lines and the harness's
 * expected raw text: deliberately NONCANONICAL but valid JSON whitespace
 * (indentation collapsed to spaces) so exact-raw assertions prove the
 * console preserves wire bytes instead of re-serializing.
 */
export function wireLine(value) {
  return JSON.stringify(value, null, 1).replace(/\n/g, ' ')
}

/** Deterministic raw NDJSON wire line of the byte-budget soak run. */
export function heavyRunLineRaw(index) {
  return wireLine({
    ts: heavyTimestamp(index),
    type: 'message',
    detail: {
      text: HEAVY_FILLER,
      marker: `heavy output line ${index + 1} of ${HEAVY_RUN_LINE_COUNT}`,
    },
    tokens_in: 4,
    tokens_out: 2,
  })
}
const HEAVY_RUN_LINES_DATA = Array.from({ length: HEAVY_RUN_LINE_COUNT }, (_, index) =>
  JSON.parse(heavyRunLineRaw(index)),
)

/**
 * Exact raw NDJSON wire line of any fixture run log row, for byte-exact raw
 * view assertions in the harness (same serialization the server sends).
 */
export function runLineRaw(runId, index) {
  const lines = LOG_LINES[Number(runId)]
  if (!lines || index < 0 || index >= lines.length) return null
  return wireLine(lines[index])
}

/** Shared QA constant: the fixture task's wire revision (list + attention). */
export const TASK_REVISION = 11
export const ATTENTION_ID = 42
/** Exact prompt text of the fixture's open needs_input attention. */
export const OPEN_ATTENTION_PROMPT = 'Where should the lazy detail chunk load from?'
export const REPLY_TEXT = 'Please ship the route behind a lazy chunk.'

// --- Isolated ready_to_merge task (review verdict display coverage) -------
// A static, read-only fixture task on its OWN id: ready_to_merge with a
// reviewed_sha, an OPEN matching attention, and no runs/actors. Its
// review_report is the reviewer's ORIGINAL raw parsed verdict exactly as
// review.go persists it — the exact ```json LF fence WITH outer whitespace.
export const MERGE_TASK_ID = 'qa-task-merge'
export const MERGE_ATTENTION_ID = 87
export const MERGE_TASK_REVISION = 21
export const MERGE_REVIEWED_SHA = '3f9c2a1b7d4e5a6b8c9d0e1f2a3b4c5d6e7f8091'
/** Exact rendered Markdown heading of the verdict decisionBrief block. */
export const MERGE_DECISION_HEADING = 'Decision'
/** Exact rendered Markdown heading of the verdict summary (appendix) block. */
export const MERGE_APPENDIX_HEADING = 'Technical appendix'

const MERGE_VERDICT = {
  decision: 'APPROVE',
  baseline: MERGE_REVIEWED_SHA,
  breakerState: 'NORMAL',
  scopeAudit: 'COMPLETE',
  summary: [
    '## ' + MERGE_APPENDIX_HEADING,
    '',
    'The review pass kept every gate green at the reviewed commit.',
    '',
    '- Scope audit `COMPLETE`: the diff touches only the task detail feature.',
    '- Circuit breaker `NORMAL` across the whole review turn.',
    '- No blocking findings were recorded.',
    '',
    'See the [issue contract](https://github.com/ai-daming/clickvibe/blob/main/docs/issue-contract.md).',
  ].join('\n'),
  decisionBrief: [
    '## ' + MERGE_DECISION_HEADING,
    '',
    '**Approve** — the candidate satisfies the Done Gate at the frozen baseline.',
    '',
    '1. Required checks finished green at the reviewed commit.',
    '2. The reviewer approved without blocking findings.',
  ].join('\n'),
  findings: ['Keep the mobile tabs keyboard-reachable.', 'Bound the log page size.'],
  structuredFindings: [],
}

/** The persisted verdict text: exact json LF fence with outer whitespace. */
export const MERGE_REVIEW_REPORT = ['\n```json', JSON.stringify(MERGE_VERDICT, null, 2), '```\n'].join('\n')

/**
 * Static task-detail response for the verdict-review viewpoint. The empty
 * runs/actors keep the flow off the legacy task's logs entirely; the
 * enabled Approve Merge control is proven by the live attention + reviewed
 * sha, exactly as the control policy computes it.
 */
export function mergeTaskDetail() {
  return {
    id: MERGE_TASK_ID,
    issue_key: 'ai-daming/clickvibe#270',
    repo: 'ai-daming/clickvibe',
    issue_number: 270,
    title: 'Fixture: approved candidate awaiting merge confirmation',
    state: 'ready_to_merge',
    depends_on: [],
    steering: ['Keep the console free of private content'],
    review_rounds: 1,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    created_at: '2026-02-10T08:00:00Z',
    updated_at: '2026-02-10T09:40:00Z',
    revision: MERGE_TASK_REVISION,
    branch: 'clickvibe/issue-270',
    pr_number: 299,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/299',
    reviewed_sha: MERGE_REVIEWED_SHA,
    review_report: MERGE_REVIEW_REPORT,
    pending_effect: '',
    runs: [],
    attention: {
      id: MERGE_ATTENTION_ID,
      task_id: MERGE_TASK_ID,
      kind: 'ready_to_merge',
      revision: MERGE_TASK_REVISION,
      prompt_text: 'The reviewer approved the candidate. Confirm the merge or request rework.',
      status: 'open',
      external_refs: {},
      created_at: '2026-02-10T09:40:00Z',
    },
  }
}

/** fixtureActorsFor projects the shared non-empty actors, so return empty. */
export function mergeTaskActors() {
  return { task_id: MERGE_TASK_ID, actors: [], mailbox: [] }
}

export const PROTECTED_TASK_ID = 'qa-task-protected'
export const PROTECTED_FIRST_REVISION = 31
export const PROTECTED_NEXT_REVISION = 32
export const PROTECTED_FINAL_REVISION = 33
export const PROTECTED_LITERAL_PATH = 'deploy/[policy]  <rules>.yaml'
export const PROTECTED_LONG_PATH = `deploy/${'long-path-'.repeat(65)}rules.yaml`
export const PROTECTED_REPLACEMENT_PATH = 'deploy/current.yaml'
export const PROTECTED_FULL_PATHS = [PROTECTED_LITERAL_PATH, PROTECTED_LONG_PATH]
export const PROTECTED_REPLACEMENT_PATHS = [PROTECTED_REPLACEMENT_PATH, ...PROTECTED_FULL_PATHS]

export function protectedTaskDetail(approvalRevision, preview) {
  const detail = mergeTaskDetail()
  return {
    ...detail,
    id: PROTECTED_TASK_ID,
    title: 'Fixture: protected-path merge approval',
    revision: approvalRevision + 1,
    review_report: '',
    attention: {
      ...detail.attention,
      id: approvalRevision + 100,
      task_id: PROTECTED_TASK_ID,
      revision: approvalRevision,
      protected_paths: preview,
    },
  }
}

const ZERO_TIME = '0001-01-01T00:00:00Z'

// NDJSON log lines per run (RunLogEntry: ts/type/detail/tokens_in/tokens_out).
// Run 18 is the many-line soak run: exactly SOAK_RUN_LINES (10,000) entries
// force real NDJSON paging (fifty 200-line pages) inside the virtualized log.
// Timestamps stay valid RFC3339 and strictly monotonic: one second per line
// from 06:00:00Z (06:00:00 + 9999s → 08:46:39Z, still the same day).
const SOAK_START_HOUR = 6
const soakTimestamp = runTimestampFrom(SOAK_START_HOUR)
const SOAK_RUN_LINES_DATA = Array.from({ length: SOAK_RUN_LINES }, (_, index) => ({
  ts: soakTimestamp(index),
  type: 'message',
  detail: `Soak output line ${index + 1} of ${SOAK_RUN_LINES}.`,
  tokens_in: 10 + (index % 7),
  tokens_out: index % 5,
}))

const LOG_LINES = {
  18: SOAK_RUN_LINES_DATA,
  17: ACTIVE_RUN_LINES_DATA,
  16: HEAVY_RUN_LINES_DATA,
  3: [
    { ts: '2026-02-10T08:01:05Z', type: 'turn', detail: { status: 'started' }, tokens_in: 0, tokens_out: 0 },
    {
      ts: '2026-02-10T08:01:30Z',
      type: 'message',
      detail: 'Planned the task detail route and panels.',
      tokens_in: 180,
      tokens_out: 42,
    },
    {
      ts: '2026-02-10T08:03:00Z',
      type: 'file_edit',
      detail: { path: 'src/routes/app-routes.tsx' },
      tokens_in: 300,
      tokens_out: 120,
    },
    { ts: '2026-02-10T08:05:10Z', type: 'result', detail: { text: 'Plan complete.' }, tokens_in: 360, tokens_out: 180 },
  ],
  9: [
    {
      ts: '2026-02-10T08:10:02Z',
      type: 'message',
      detail: 'Implemented the page skeleton.',
      tokens_in: 40,
      tokens_out: 12,
    },
    { ts: '2026-02-10T08:10:04Z', type: 'turn', detail: { status: 'interrupted' }, tokens_in: 0, tokens_out: 0 },
  ],
  15: [
    {
      ts: '2026-02-10T09:00:10Z',
      type: 'message',
      detail: 'Wired the route to the lazy detail feature.',
      tokens_in: 60,
      tokens_out: 18,
    },
    {
      ts: '2026-02-10T09:00:40Z',
      type: 'bash',
      detail: { command: 'pnpm vitest run src/features/task-detail' },
      tokens_in: 90,
      tokens_out: 30,
    },
    {
      ts: '2026-02-10T09:01:00Z',
      type: 'result',
      detail: { text: 'All focused tests passed.' },
      tokens_in: 120,
      tokens_out: 44,
    },
  ],
  20: [
    { ts: '2026-02-10T09:20:10Z', type: 'turn', detail: { status: 'started' }, tokens_in: 0, tokens_out: 0 },
    {
      ts: '2026-02-10T09:21:00Z',
      type: 'message',
      detail: 'Reviewing the diff against the issue contract.',
      tokens_in: 400,
      tokens_out: 88,
    },
    {
      ts: '2026-02-10T09:22:30Z',
      type: 'file_read',
      detail: { path: 'docs/design/browser-qa.md' },
      tokens_in: 220,
      tokens_out: 0,
    },
    { ts: '2026-02-10T09:24:00Z', type: 'bash', detail: { command: 'pnpm check' }, tokens_in: 150, tokens_out: 40 },
    {
      ts: '2026-02-10T09:25:00Z',
      type: 'message',
      detail: 'Findings recorded in the review report.',
      tokens_in: 90,
      tokens_out: 32,
    },
  ],
}

/** Lines appended live by /qa/emit progress/finish emissions. */
const APPENDED_LOG_LINES = {
  progress: {
    ts: '2026-02-10T09:26:00Z',
    type: 'message',
    detail: 'Streaming output appended after run progress.',
    tokens_in: 12,
    tokens_out: 6,
  },
  finish: {
    ts: '2026-02-10T09:27:00Z',
    type: 'result',
    detail: { text: 'Run finished cleanly.' },
    tokens_in: 30,
    tokens_out: 12,
  },
}

const PROMPTS = {
  3: '# Prompt for run 3\n\nPlan the task detail route.\n\n- Read the issue contract.\n- Split the feature behind a lazy chunk.\n',
  9: '# Prompt for run 9\n\nImplement the page skeleton for the task detail route.\n',
  15: '# Prompt for run 15\n\nWire `/tasks/:id` to the lazy detail feature and keep the tabs keyboard-reachable.\n\n```bash\npnpm vitest run src/features/task-detail\n```\n',
  17: '# Prompt for run 17\n\nSoak the default-follow path while the run is still active.\n',
  18: '# Prompt for run 18\n\nSoak the virtualized run log with many NDJSON pages.\n',
  16: '# Prompt for run 16\n\nSoak the byte-bounded run log with multi-megabyte UTF-8 rows.\n',
  20: '# Prompt for run 20\n\nReview the diff against `docs/issue-contract.md`.\n\n1. Check the mobile tabs.\n2. Check the desktop column order.\n3. Record the verdict.\n',
}

const ACTIVE_RUN = {
  // ACTIVE soak run: status running keeps the console on the live tail by
  // default (default-follow evidence). Actorless and undelegated like the
  // other soak runs, so it stays reachable from the flat list/selector only.
  id: ACTIVE_RUN_ID,
  task_id: TASK_ID,
  status: 'running',
  backend: 'codex',
  model: 'gpt-5',
  session_id: 'qa-session-17',
  pid: 107,
  attempt: 1,
  target_files: [],
  changed_files: [],
  tokens_in: 30_000,
  tokens_out: 5_000,
  duration_ms: 0,
  started_at: '2026-02-10T04:00:00Z',
  actor_id: '',
  trigger_kind: 'task',
  role: 'worker',
  stage: 'soak-active',
}

const RUNS = [
  {
    id: 3,
    task_id: TASK_ID,
    status: 'done',
    backend: 'codex',
    model: 'gpt-5',
    session_id: 'qa-session-3',
    pid: 101,
    attempt: 1,
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/routes/app-routes.tsx'],
    tokens_in: 1200,
    tokens_out: 340,
    duration_ms: 252000,
    started_at: '2026-02-10T08:01:00Z',
    finished_at: '2026-02-10T08:05:12Z',
    actor_id: 'actor-lead',
    trigger_kind: 'task',
    role: 'lead',
    stage: 'plan',
  },
  {
    // Legacy actor turn interrupted before its result was recorded: no
    // finished_at/duration, so per-turn counts must show an honest "—". It
    // also carries no parent_run_id: conservative legacy evidence, so the
    // worker actor's nesting rests solely on turn 15.
    id: 9,
    task_id: TASK_ID,
    status: 'interrupted',
    backend: 'claude',
    model: 'sonnet-4',
    session_id: 'qa-session-9',
    pid: 102,
    attempt: 1,
    target_files: [],
    changed_files: [],
    tokens_in: 40,
    tokens_out: 12,
    duration_ms: 0,
    started_at: '2026-02-10T08:10:00Z',
    actor_id: ACTOR_ID,
    trigger_kind: 'turn',
    role: 'worker',
  },
  {
    id: 15,
    task_id: TASK_ID,
    status: 'done',
    backend: 'claude',
    model: 'sonnet-4',
    session_id: 'qa-session-15',
    pid: 103,
    attempt: 1,
    parent_run_id: 3,
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/features/task-detail/task-detail-route.tsx'],
    tokens_in: 610,
    tokens_out: 204,
    duration_ms: 61000,
    started_at: '2026-02-10T09:00:00Z',
    finished_at: '2026-02-10T09:01:01Z',
    actor_id: ACTOR_ID,
    trigger_kind: 'turn',
    role: 'worker',
  },
  {
    // Byte-budget soak run: HEAVY_RUN_LINE_COUNT multi-megabyte UTF-8 rows.
    // Any full page crosses the console's 2 MiB window budget, so reading it
    // must cut at a row boundary and recover skipped rows via offsets. The
    // ID stays below run 20 so the default selection is unchanged; it sits
    // between runs 15 and 18 in the shared selector order.
    id: HEAVY_RUN_ID,
    task_id: TASK_ID,
    status: 'done',
    backend: 'codex',
    model: 'gpt-5',
    session_id: 'qa-session-16',
    pid: 106,
    attempt: 1,
    target_files: [],
    changed_files: [],
    tokens_in: 40_000,
    tokens_out: 8_000,
    duration_ms: 6_000,
    started_at: '2026-02-10T05:00:00Z',
    finished_at: '2026-02-10T05:00:06Z',
    actor_id: '',
    trigger_kind: 'task',
    role: 'worker',
    stage: 'soak-heavy',
  },
  {
    // Many-line soak run (exactly SOAK_RUN_LINES NDJSON rows, fifty pages),
    // reached only via the legacy selector; actorless and undelegated, so it
    // stays in the flat run list/selector. Its ID stays below run 20 so the
    // default selection is unchanged. The log window below matches the
    // per-line soak timestamps (06:00:00Z + one second per line).
    id: 18,
    task_id: TASK_ID,
    status: 'done',
    backend: 'codex',
    model: 'gpt-5',
    session_id: 'qa-session-18',
    pid: 105,
    attempt: 1,
    target_files: [],
    changed_files: [],
    tokens_in: 120_000,
    tokens_out: 20_000,
    duration_ms: 10_000_000,
    started_at: '2026-02-10T06:00:00Z',
    finished_at: '2026-02-10T08:46:40Z',
    actor_id: '',
    trigger_kind: 'task',
    role: 'worker',
    stage: 'soak',
  },
  {
    // Reviewer run owned by the reviewer actor, delegated by the lead plan
    // run (parent_run_id 3) — the parent evidence that nests the reviewer
    // actor li inside the lead actor li.
    id: 20,
    task_id: TASK_ID,
    status: 'done',
    backend: 'codex',
    model: 'gpt-5',
    session_id: 'qa-session-20',
    pid: 104,
    attempt: 1,
    parent_run_id: 3,
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/routes/app-routes.tsx', 'src/components/app-shell.tsx'],
    tokens_in: 860,
    tokens_out: 160,
    duration_ms: 305000,
    started_at: '2026-02-10T09:20:00Z',
    finished_at: '2026-02-10T09:25:05Z',
    actor_id: 'actor-reviewer',
    trigger_kind: 'task',
    role: 'reviewer',
    stage: 'review',
  },
]

const ACTORS = [
  {
    id: ACTOR_ID,
    role: 'worker',
    label: 'worker · task detail route',
    backend: 'claude',
    model: 'sonnet-4',
    state: 'idle',
    worktree_path: 'worktrees/qa-task-270',
    base_sha: '0123456789abcdef0123456789abcdef01234567',
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/features/task-detail/task-detail-route.tsx'],
    last_action: 'edit file',
    last_summary: 'Wired the route to the lazy detail feature.',
    created_at: '2026-02-10T08:00:00Z',
    updated_at: '2026-02-10T09:01:01Z',
    closed_at: ZERO_TIME,
  },
  {
    id: 'actor-lead',
    role: 'lead',
    label: 'lead · task orchestration',
    backend: 'codex',
    model: 'gpt-5',
    state: 'idle',
    worktree_path: '',
    base_sha: '0123456789abcdef0123456789abcdef01234567',
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/routes/app-routes.tsx'],
    last_action: 'plan',
    last_summary: 'Planned the task detail route and panels.',
    created_at: '2026-02-10T08:00:00Z',
    updated_at: '2026-02-10T08:05:12Z',
    closed_at: ZERO_TIME,
  },
  {
    id: 'actor-reviewer',
    role: 'reviewer',
    label: 'reviewer · review gate',
    backend: 'codex',
    model: 'gpt-5',
    state: 'idle',
    worktree_path: '',
    base_sha: '0123456789abcdef0123456789abcdef01234567',
    target_files: ['src/routes/app-routes.tsx'],
    changed_files: ['src/routes/app-routes.tsx', 'src/components/app-shell.tsx'],
    last_action: 'review',
    last_summary: 'Findings recorded in the review report.',
    created_at: '2026-02-10T08:00:00Z',
    updated_at: '2026-02-10T09:25:05Z',
    closed_at: ZERO_TIME,
  },
]

const MAILBOX = [
  {
    id: 7,
    task_id: TASK_ID,
    to_actor_id: ACTOR_ID,
    from_actor_id: '',
    kind: 'base_branch_stale',
    interrupt: true,
    status: 'delivered',
    created_at: '2026-02-10T08:30:00Z',
    delivered_at: '2026-02-10T08:30:05Z',
  },
]

/**
 * The default selected run: the shared namespace's highest ID (run 20). The
 * ACTIVE run's ID deliberately stays below it.
 */
export const LATEST_RUN_ID = Math.max(...RUNS.map((run) => run.id))

/**
 * Per-task projections of the shared fixture data for host scenarios that
 * serve this task-detail content under a different task id (the M2 loopback
 * fixture drives attention task ids like `input`). Runs keep every
 * shared-namespace field verbatim; only the owning task id is re-stamped so
 * wire cross-references stay consistent with the serving task. The ACTIVE
 * run is exclusive to the task-detail scenario: the M2 harness asserts the
 * legacy six-run namespace verbatim, so it stays out of this projection.
 */
export function fixtureRunsFor(taskId) {
  return RUNS.map((run) => ({ ...run, task_id: taskId }))
}

export function fixtureActorsFor(taskId) {
  return {
    task_id: taskId,
    actors: ACTORS.map((actor) => ({ ...actor })),
    mailbox: MAILBOX.map((message) => ({ ...message, task_id: taskId })),
  }
}

/**
 * Shared response for GET /api/v1/tasks/{id}/runs/{run}/logs: paged NDJSON
 * with the daemon paging headers, or the raw prompt markdown behind
 * `prompt=true`. Returns null for an unknown run so each caller answers 404
 * exactly like the daemon.
 */
export function runLogReply(fixture, runId, url) {
  const lines = fixture.logLines(runId)
  const prompt = fixture.prompt(runId)
  if (lines.length === 0 && prompt === '') return null
  if (url.searchParams.get('prompt') === 'true') {
    return {
      status: 200,
      headers: { 'Content-Type': 'text/markdown; charset=utf-8', 'Cache-Control': 'no-store' },
      body: prompt,
    }
  }
  const offset = Math.max(0, Number.parseInt(url.searchParams.get('offset') ?? '0', 10) || 0)
  const limit = Math.min(1000, Math.max(1, Number.parseInt(url.searchParams.get('limit') ?? '200', 10) || 200))
  const page = lines.slice(offset, offset + limit)
  const nextOffset = offset + page.length
  return {
    status: 200,
    headers: {
      'Content-Type': 'application/x-ndjson',
      'Cache-Control': 'no-store',
      'X-Next-Offset': String(nextOffset),
      'X-Has-More': nextOffset < lines.length ? 'true' : 'false',
    },
    body: page.length > 0 ? page.join('\n') + '\n' : '',
  }
}

/** Mutable fixture state owned by the QA server for one scenario run. */
export function createTaskFixture() {
  // Per-fixture mutable run state: the shared RUNS/ACTIVE_RUN templates stay
  // pristine across /qa/reset-fixture; only the copies flip status. The
  // shared-namespace selector order stays ascending by run ID.
  const runs = [...RUNS, ACTIVE_RUN].sort((a, b) => a.id - b.id).map((run) => ({ ...run }))
  const logs = new Map()
  for (const [runId, lines] of Object.entries(LOG_LINES)) {
    logs.set(
      Number(runId),
      lines.map((line) => wireLine(line)),
    )
  }
  let task = taskSnapshot()
  let attention = openAttention()

  function taskSnapshot() {
    return {
      id: TASK_ID,
      issue_key: 'ai-daming/clickvibe#270',
      repo: 'ai-daming/clickvibe',
      issue_number: 270,
      title: 'Fixture: implement the task detail route',
      state: 'needs_input',
      depends_on: [],
      steering: ['Keep the console free of private content'],
      review_rounds: 1,
      base_drift_rounds: 0,
      ci_repair_rounds: 0,
      consecutive_design_trips: 0,
      created_at: '2026-02-10T08:00:00Z',
      updated_at: '2026-02-10T09:30:00Z',
      revision: TASK_REVISION,
      branch: 'clickvibe/issue-270',
      pr_number: 299,
      pr_url: 'https://github.com/ai-daming/clickvibe/pull/299',
      reviewed_sha: '0123456789abcdef0123456789abcdef01234567',
      review_report: [
        '## Verdict',
        '',
        '**Approved** with two notes.',
        '',
        '- Keep the mobile tabs keyboard-reachable.',
        '- Bound the log page size.',
        '',
        'See the [issue contract](https://github.com/ai-daming/clickvibe/blob/main/docs/issue-contract.md).',
      ].join('\n'),
      pending_effect: '',
    }
  }

  function openAttention() {
    return {
      id: ATTENTION_ID,
      task_id: TASK_ID,
      kind: 'needs_input',
      revision: TASK_REVISION,
      prompt_text: OPEN_ATTENTION_PROMPT,
      status: 'open',
      external_refs: {},
      created_at: '2026-02-10T09:00:00Z',
    }
  }

  return {
    taskDetail() {
      return { ...task, runs: runs.map((run) => ({ ...run })), attention }
    },
    taskActors() {
      return { task_id: TASK_ID, actors: ACTORS, mailbox: MAILBOX }
    },
    snapshot() {
      return { ...task }
    },
    logLines(runId) {
      return logs.get(Number(runId)) ?? []
    },
    prompt(runId) {
      return PROMPTS[Number(runId)] ?? ''
    },
    /** Append one fixture line to a run log (cursor-based appends observe it). */
    appendProgressLine(runId) {
      logs.get(Number(runId))?.push(JSON.stringify(APPENDED_LOG_LINES.progress))
    },
    appendFinishLine(runId) {
      logs.get(Number(runId))?.push(JSON.stringify(APPENDED_LOG_LINES.finish))
    },
    /**
     * Flip an active (starting/running) run to done: the real finish
     * transition behind the console's status-only log-panel update. Runs
     * already recorded as done stay untouched.
     */
    markRunFinished(runId) {
      const run = runs.find((candidate) => candidate.id === Number(runId))
      if (run === undefined || (run.status !== 'starting' && run.status !== 'running')) return
      run.status = 'done'
      run.finished_at = '2026-02-10T04:07:31Z'
      run.duration_ms = 451_000
    },
    /** Apply a legal reply write: resolve the attention, move to running. */
    applyReply() {
      task = {
        ...task,
        state: 'running',
        revision: task.revision + 1,
        updated_at: '2026-02-10T09:35:00Z',
      }
      attention = null
      return task
    },
  }
}
