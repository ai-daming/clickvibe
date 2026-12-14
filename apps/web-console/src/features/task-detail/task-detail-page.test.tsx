import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToString } from 'react-dom/server'
import { MemoryRouter, Route, Routes } from 'react-router'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { readAttentionRefs, readDeliveryHistory, readTaskBranches } from '@/lib/wire-fields'
import { useSessionStore } from '@/session/store'
import { ActorPanel } from './actor-panel'
import { type TaskActorsData, taskActorsKey, taskDetailKey } from './task-detail-api'
import type { TaskAttention, TaskDetailData, TaskState } from './task-detail-model'
import { TaskDetailPage, TaskRefreshError } from './task-detail-page'

// ---------------------------------------------------------------------------
// Fixtures: runs use the actual shared run ID namespace (legacy actor turns
// share it with task runs, so IDs interleave and never restart at 1).
// ---------------------------------------------------------------------------

const DETAIL: TaskDetailData = {
  id: 't-abc',
  issue_key: 'ai-daming/clickvibe#270',
  repo: 'ai-daming/clickvibe',
  issue_number: 270,
  title: 'Implement the task detail page',
  state: 'needs_input',
  depends_on: ['t-267'],
  steering: ['prefer plain CSS'],
  review_rounds: 1,
  base_drift_rounds: 0,
  ci_repair_rounds: 0,
  consecutive_design_trips: 0,
  created_at: '2026-02-10T08:00:00Z',
  updated_at: '2026-02-10T09:30:00Z',
  revision: 11,
  branch: 'clickvibe/issue-270',
  pr_number: 279,
  pr_url: 'https://github.com/ai-daming/clickvibe/pull/279',
  reviewed_sha: 'abc1234def',
  review_report: '## Verdict\nApproved with notes.',
  attention: {
    id: 42,
    task_id: 't-abc',
    kind: 'needs_input',
    revision: 11,
    prompt_text: 'Where should the retry button live?',
    status: 'open',
    external_refs: {},
    created_at: '2026-02-10T09:00:00Z',
  },
  runs: [
    {
      id: 3,
      task_id: 't-abc',
      status: 'done',
      backend: 'codex',
      model: 'gpt-5',
      session_id: 's1',
      pid: 0,
      attempt: 1,
      actor_id: 'l-1',
      target_files: [],
      changed_files: ['src/a.ts'],
      tokens_in: 1200,
      tokens_out: 340,
      duration_ms: 252000,
      started_at: '2026-02-10T08:01:00Z',
      finished_at: '2026-02-10T08:05:12Z',
      trigger_kind: 'task',
      role: 'lead',
      stage: 'plan',
    },
    {
      // Legacy actor turn: same shared namespace, its own ID between runs.
      id: 9,
      task_id: 't-abc',
      status: 'interrupted',
      backend: 'claude',
      model: 'sonnet-4',
      session_id: 's2',
      pid: 0,
      attempt: 1,
      target_files: [],
      changed_files: [],
      tokens_in: 10,
      tokens_out: 5,
      duration_ms: 4000,
      started_at: '2026-02-10T08:10:00Z',
      finished_at: '2026-02-10T08:10:04Z',
      actor_id: 'a-1',
      trigger_kind: 'turn',
      role: 'worker',
    },
    {
      // The actor's newest turn: an actor click must land HERE, not on 9.
      id: 15,
      task_id: 't-abc',
      status: 'done',
      backend: 'claude',
      model: 'sonnet-4',
      session_id: 's4',
      pid: 0,
      attempt: 1,
      target_files: [],
      changed_files: ['src/b.ts'],
      tokens_in: 40,
      tokens_out: 20,
      duration_ms: 61000,
      started_at: '2026-02-10T09:00:00Z',
      finished_at: '2026-02-10T09:01:01Z',
      actor_id: 'a-1',
      trigger_kind: 'turn',
      role: 'worker',
    },
    {
      // A soak run with many log pages, reachable via the legacy selector.
      id: 18,
      task_id: 't-abc',
      status: 'done',
      backend: 'codex',
      model: 'gpt-5',
      session_id: 's5',
      pid: 105,
      attempt: 1,
      target_files: [],
      changed_files: [],
      tokens_in: 6000,
      tokens_out: 1200,
      duration_ms: 600000,
      started_at: '2026-02-10T09:10:00Z',
      finished_at: '2026-02-10T09:20:00Z',
      actor_id: '',
      trigger_kind: 'task',
      role: 'worker',
      stage: 'soak',
    },
    {
      id: 20,
      task_id: 't-abc',
      status: 'done',
      backend: 'codex',
      model: 'gpt-5',
      session_id: 's3',
      pid: 4242,
      attempt: 2,
      actor_id: 'a-2',
      parent_run_id: 3,
      target_files: ['src/x.ts'],
      changed_files: ['src/x.ts'],
      tokens_in: 900,
      tokens_out: 120,
      duration_ms: 305000,
      started_at: '2026-02-10T09:20:00Z',
      finished_at: '2026-02-10T09:25:05Z',
      role: 'reviewer',
    },
  ],
}

const ACTORS: TaskActorsData = {
  task_id: 't-abc',
  actors: [
    {
      id: 'l-1',
      role: 'lead',
      label: 'lead · orchestration',
      backend: 'codex',
      model: 'gpt-5',
      state: 'idle',
      worktree_path: '',
      base_sha: 'abc1234def',
      target_files: [],
      changed_files: ['src/a.ts'],
      last_action: 'plan',
      last_summary: 'Planned the task detail route and panels.',
      created_at: '2026-02-10T08:00:00Z',
      updated_at: '2026-02-10T08:05:12Z',
      closed_at: '0001-01-01T00:00:00Z',
    },
    {
      id: 'a-1',
      role: 'worker',
      label: 'worker · implement page',
      backend: 'claude',
      model: 'sonnet-4',
      state: 'idle',
      worktree_path: 'worktrees/t-abc',
      base_sha: 'abc1234def',
      target_files: ['src/page.tsx'],
      changed_files: ['src/page.tsx'],
      last_action: 'edit file',
      last_summary: 'Implemented the page skeleton.',
      created_at: '2026-02-10T08:00:00Z',
      updated_at: '2026-02-10T09:30:00Z',
      closed_at: '0001-01-01T00:00:00Z',
    },
    {
      id: 'a-2',
      role: 'reviewer',
      label: 'reviewer · gate',
      backend: 'codex',
      model: 'gpt-5',
      state: 'idle',
      worktree_path: '',
      base_sha: 'abc1234def',
      target_files: [],
      changed_files: ['src/x.ts'],
      last_action: 'review',
      last_summary: 'Findings recorded in the review gate.',
      created_at: '2026-02-10T08:00:00Z',
      updated_at: '2026-02-10T09:25:05Z',
      closed_at: '0001-01-01T00:00:00Z',
    },
  ],
  mailbox: [
    {
      id: 5,
      task_id: 't-abc',
      to_actor_id: 'a-1',
      from_actor_id: '',
      kind: 'base_branch_stale',
      interrupt: true,
      status: 'pending',
      created_at: '2026-02-10T09:00:00Z',
      delivered_at: '0001-01-01T00:00:00Z',
    },
  ],
}

function StubMarkdownComponent({ children }: { children: string }) {
  return <div data-testid="markdown-stub">{children}</div>
}

function StubLogPanel({
  taskId,
  runId,
  backend,
  active,
}: {
  taskId: string
  runId: number
  backend?: string
  active?: boolean
}) {
  return (
    <div
      data-testid="log-panel-stub"
      data-run-id={runId}
      data-backend={backend ?? ''}
      data-task={taskId}
      data-active={active === true ? 'true' : 'false'}
    >
      logs for {taskId}#{runId}
    </div>
  )
}

function makeCache(): QueryClient {
  const cache = new QueryClient({
    defaultOptions: {
      queries: { retry: false, staleTime: Infinity, refetchOnMount: false, refetchOnWindowFocus: false },
    },
  })
  cache.setQueryData(taskDetailKey('t-abc'), DETAIL)
  cache.setQueryData(taskActorsKey('t-abc'), ACTORS)
  return cache
}

function renderPage(cache: QueryClient = makeCache(), url = '/tasks/t-abc'): string {
  return renderToString(
    <MemoryRouter initialEntries={[url]}>
      <QueryClientProvider client={cache}>
        <TaskDetailPage taskId="t-abc" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
      </QueryClientProvider>
    </MemoryRouter>,
  )
}

/** Render with a partially overridden task detail payload. */
function renderWithDetail(overrides: Partial<TaskDetailData>): string {
  const cache = makeCache()
  cache.setQueryData(taskDetailKey('t-abc'), { ...DETAIL, ...overrides })
  return renderPage(cache)
}

/** renderToString splits adjacent text nodes with comments; strip for text assertions. */
const textOf = (html: string): string => html.replaceAll('<!-- -->', '')

const matchMediaStub = (matches: boolean) => (): MediaQueryList =>
  ({
    matches,
    addEventListener: () => {},
    removeEventListener: () => {},
  }) as unknown as MediaQueryList

beforeEach(() => {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: 3,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
})

afterEach(() => {
  useSessionStore.setState({
    phase: 'anonymous',
    sessionId: 0,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
  delete (globalThis as { window?: unknown }).window
})

// ---------------------------------------------------------------------------
// Composition
// ---------------------------------------------------------------------------

describe('TaskDetailPage external_wait display and cancel (issue #454/#455)', () => {
  const WAIT = {
    phase: 'review',
    class: 'retryable',
    reason: 'review wait: transient reviewer outage',
    attempts: 2,
    first_failed_at: '2026-02-10T09:00:00Z',
    next_attempt_at: '2026-02-10T09:05:00Z',
  }

  it('shows the queued badge plus a bounded external-wait summary when the overlay is present', () => {
    const html = renderWithDetail({
      state: 'queued',
      attention: null,
      external_wait: WAIT,
    })
    expect(html).toContain('data-testid="task-state-badge"')
    expect(html).toContain('data-state="queued"')
    expect(textOf(html)).toContain('Queued')
    expect(html).toContain('data-testid="task-external-wait"')
    const line = textOf(html).slice(textOf(html).indexOf('External wait ·'))
    expect(line.startsWith('External wait · review · retryable · attempt 2 · next 2026-02-10 09:05')).toBe(true)
    expect(line).toContain('review wait: transient reviewer outage')
    // Never attention-styled and never an attention card: the wait is not a
    // human decision.
    expect(html).not.toContain('data-testid="attention-card"')
  })

  it('renders a queued task without the overlay exactly as before (#454 omission compatibility)', () => {
    const html = renderWithDetail({ state: 'queued', attention: null })
    expect(html).toContain('data-state="queued"')
    expect(html).toContain('Queued')
    expect(html).not.toContain('data-testid="task-external-wait"')
    expect(html).not.toContain('External wait ·')
  })

  it('keeps cancel enabled for a genuine external wait even with an uncertain journal', () => {
    // The daemon accepts this cancel (external_wait_cancel_test.go:
    // TestCancelExternalWaitWithUncertainJournal); the control must not be
    // suppressed by the ordinary queued journal gate, and it stays an
    // ordinary unbound cancel (no attention binding on a waiting row).
    const html = renderWithDetail({
      state: 'queued',
      attention: null,
      pending_effect: 'push:abc',
      external_wait: { ...WAIT, phase: 'push' },
    })
    expect(html).toContain('data-testid="task-external-wait"')
    expect(textOf(html)).toContain('External wait · push')
    const button = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).not.toBe('')
    // The disabled="" attribute (the class list always carries disabled:
    // variants), absent exactly when the control is enabled.
    expect(button).not.toContain('disabled=""')
  })

  it('falls back to the ordinary queued cancel gate when the overlay is absent', () => {
    // A journal without the wait overlay conflicts on the daemon
    // (TestCancelJournalGuardKeepsNonWaitingShapes); a malformed overlay is
    // dropped at parse time, so the absent-overlay snapshot disables cancel
    // with the daemon-mirrored pending-effect reason.
    const html = renderWithDetail({
      state: 'queued',
      attention: null,
      pending_effect: 'push:abc',
    })
    const section = html.slice(html.indexOf('data-testid="panel-controls"'))
    expect(section).toContain('data-testid="action-cancel"')
    expect(textOf(section)).toContain('A journaled operation is pending')
    const button = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(section)?.[0] ?? ''
    expect(button).toContain('disabled=""')
  })

  it('cancels a merge-phase external wait from the normal queued controls', () => {
    const html = renderWithDetail({
      state: 'queued',
      attention: null,
      external_wait: { ...WAIT, phase: 'merging', class: 'waitable', reason: 'push to remote timed out after 90s' },
    })
    expect(textOf(html)).toContain('External wait · merging · waitable · attempt 2 · next 2026-02-10 09:05 UTC')
    expect(textOf(html)).toContain('push to remote timed out after 90s')
    const button = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).not.toBe('')
    // The disabled="" attribute (the class list always carries disabled:
    // variants), absent exactly when the control is enabled.
    expect(button).not.toContain('disabled=""')
    // The badge and controls stay the known queued labels — the wait never
    // promotes the task into an active or attention view.
    expect(html).toContain('data-state="queued"')
    expect(textOf(html)).toContain('Cancels the queued task')
  })
})

describe('TaskDetailPage composition (mobile below 1024px)', () => {
  it('renders the back link, title, state badge and revision', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="back-link"')
    expect(html).toContain('href="/tasks"')
    expect(html).toContain('aria-label="Back to tasks"')
    expect(html).toContain('Implement the task detail page')
    expect(html).toContain('data-testid="task-state-badge"')
    expect(html).toContain('data-state="needs_input"')
    expect(html).toContain('Needs input')
    expect(html).toContain('data-testid="task-revision"')
    expect(textOf(html)).toContain('rev 11')
  })

  it('renders the Logs & trace / Actors & mailbox / Controls & details tabs with roving tabindex', () => {
    const html = renderPage()
    expect(html).toContain('role="tablist"')
    expect(html).toContain('aria-label="Task sections"')
    for (const label of ['Logs &amp; trace', 'Actors &amp; mailbox', 'Controls &amp; details']) {
      expect(html).toContain(label)
    }
    // Roving tabindex: the default tab (controls) is selected and reachable,
    // the others are focusable only via the arrow-key roving order.
    expect(html).toMatch(/aria-selected="true"[^>]*data-testid="tab-controls"/)
    const logsTab = /<button[^>]*data-testid="tab-logs"[^>]*>/.exec(html)?.[0] ?? ''
    expect(logsTab).toContain('tabindex="-1"')
    // Each tab points at its panel; TaskControls owns the inner panel-controls
    // testid, so the third page panel is panel-details.
    expect(html).toContain('aria-controls="panel-logs"')
    expect(html).toContain('aria-controls="panel-actors"')
    expect(html).toContain('aria-controls="panel-details"')
  })

  it('opens Logs for the explicit task link and defaults to Controls for other query values', () => {
    const logs = renderPage(makeCache(), '/tasks/t-abc?tab=logs')
    expect(logs).toMatch(/aria-selected="true"[^>]*data-testid="tab-logs"/)
    expect(logs).toMatch(/data-testid="panel-logs"[^>]*data-offscreen="false"/)
    const other = renderPage(makeCache(), '/tasks/t-abc?tab=actors')
    expect(other).toMatch(/aria-selected="true"[^>]*data-testid="tab-controls"/)
  })

  it('keeps every panel mounted so controls, drafts and the log panel survive tab toggles', () => {
    const html = renderPage()
    // Active details content…
    expect(html).toContain('data-testid="panel-details"')
    expect(html).toContain('data-testid="panel-controls"')
    // …and the hidden actors/logs panels are still fully rendered in HTML.
    expect(html).toContain('data-testid="panel-actors"')
    expect(html).toContain('Implemented the page skeleton.')
    expect(html).toContain('data-testid="panel-logs"')
    expect(html).toContain('data-testid="log-panel-stub"')
  })

  it('hides inactive mobile panels via hidden or an inert measurable offscreen container for logs', () => {
    const html = renderPage()
    // Details is the default tab; it renders expanded (no standalone hidden).
    const details = /<div[^>]*data-testid="panel-details"[^>]*>/.exec(html)?.[0] ?? ''
    expect(details).toContain('flex-1')
    expect(details).not.toContain(' hidden')
    // The actors panel is plain `hidden`.
    const actors = /<div[^>]*data-testid="panel-actors"[^>]*>/.exec(html)?.[0] ?? ''
    expect(actors).toContain('"hidden"')
    // The log panel stays measurable (absolute inset-3 keeps a finite box,
    // visibility:hidden keeps layout for a mounted virtualizer), inert + aria-hidden.
    const logs = /<div[^>]*data-testid="panel-logs"[^>]*>/.exec(html)?.[0] ?? ''
    expect(logs).toContain('absolute')
    expect(logs).toContain('inset-3')
    expect(logs).toContain('invisible')
    expect(logs).toContain('flex flex-col')
    expect(logs).toContain('inert=""')
    expect(logs).toContain('aria-hidden="true"')
    expect(logs).toContain('data-offscreen="true"')
  })

  it('renders the full run list with shared namespace ids (legacy actor turns included)', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="run-list"')
    expect(html).toContain('data-run-id="3"')
    expect(html).toContain('data-run-id="9"')
    expect(html).toContain('data-run-id="15"')
    expect(html).toContain('data-run-id="18"')
    expect(html).toContain('data-run-id="20"')
    expect(html).toContain('4m 12s')
    expect(html).toContain('1.2k in / 340 out')
  })

  it('nests the reviewer actor li inside the lead actor li, with every run still reachable once', () => {
    const html = renderPage()
    const leadAt = html.indexOf('data-actor-id="l-1"')
    const reviewerAt = html.indexOf('data-actor-id="a-2"')
    const workerAt = html.indexOf('data-actor-id="a-1"')
    expect(leadAt).toBeGreaterThan(-1)
    expect(workerAt).toBeGreaterThan(-1)
    expect(html).toContain('data-testid="actor-children"')
    expect(html).toMatch(/data-actor-id="l-1" data-depth="0"/)
    expect(html).toMatch(/data-actor-id="a-1" data-depth="0"/)
    // The reviewer's own li nests inside the lead li (after it, before the
    // next root) via its resolved parent evidence on run 20 → 3.
    expect(html).toMatch(/data-actor-id="a-2" data-depth="1"/)
    expect(reviewerAt).toBeGreaterThan(leadAt)
    expect(reviewerAt).toBeLessThan(workerAt)
    // The nested reviewer is reachable through its own latest button (run 20).
    expect(html.slice(leadAt, workerAt)).toMatch(/data-testid="actor-latest"[^>]*data-run-id="20"/)
    // The flat run list and selector still reach every run exactly once.
    for (const id of ['3', '9', '15', '18', '20']) {
      expect(html.match(new RegExp(`data-testid="run-item" data-run-id="${id}"`, 'g')) ?? []).toHaveLength(1)
    }
  })

  it('selects the newest run by default and passes taskId/runId/backend to LogPanel', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="run-select"')
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-run-id="20"/)
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-backend="codex"/)
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-task="t-abc"/)
    expect(html).toMatch(/<option[^>]*value="20"[^>]*selected=""/)
  })

  it('marks the log panel active only while the selected run is starting/running', () => {
    // The default selection (run 20) is done: default-follow is off.
    expect(renderPage()).toMatch(/data-testid="log-panel-stub"[^>]*data-active="false"/)
    // A status-only flip to running activates default-follow for the same run.
    const running = renderWithDetail({
      runs: DETAIL.runs.map((run) => (run.id === 20 ? { ...run, status: 'running' } : run)),
    })
    expect(running).toMatch(/data-testid="log-panel-stub"[^>]*data-run-id="20"/)
    expect(running).toMatch(/data-testid="log-panel-stub"[^>]*data-active="true"/)
    // An interrupted run never counts as active.
    const interrupted = renderWithDetail({
      runs: DETAIL.runs.map((run) => (run.id === 20 ? { ...run, status: 'interrupted' } : run)),
    })
    expect(interrupted).toMatch(/data-testid="log-panel-stub"[^>]*data-active="false"/)
  })

  it('lists every individual turn in the legacy run selector (shared namespace)', () => {
    const html = renderPage()
    for (const id of [3, 9, 15, 18]) expect(html).toContain(`<option value="${id}">`)
    expect(html).toContain('<option value="20" selected="">')
  })

  it('renders the latest-actor button and per-turn buttons from task.runs.actor_id', () => {
    const html = renderPage()
    // The lead actor opens its own latest run (3).
    expect(html).toMatch(/data-testid="actor-latest"[^>]*data-run-id="3"/)
    // The worker's latest button opens run 15; the older turn 9 has its own
    // distinct native button.
    const workerBlock = html.slice(html.indexOf('data-actor-id="a-1"'))
    expect(workerBlock).toMatch(/data-testid="actor-latest"[^>]*data-run-id="15"/)
    expect(textOf(html)).toContain('2 turns')
    const turn9 = /<button([^>]*)data-run-id="9"([^>]*)>/.exec(html)
    expect(`${turn9?.[1] ?? ''}${turn9?.[2] ?? ''}`).toContain('data-testid="actor-turn"')
    expect(`${turn9?.[1] ?? ''}${turn9?.[2] ?? ''}`).toContain('aria-pressed="false"')
    // Buttons never nest and contain only phrasing elements.
    const latestInner =
      /<button[^>]*data-testid="actor-latest"[^>]*data-run-id="3"[^>]*>([\s\S]*?)<\/button>/.exec(html)?.[1] ?? ''
    expect(latestInner).not.toContain('<button')
    expect(latestInner).not.toContain('<div')
    expect(latestInner).not.toContain('<p')
    // The nested reviewer owns turn 20 and is enabled with it.
    const reviewerBlock = html.slice(html.indexOf('data-actor-id="a-2"'))
    const reviewerLatest = /<button([^>]*)data-testid="actor-latest"([^>]*)data-run-id="20"([^>]*)>/.exec(reviewerBlock)
    expect(reviewerLatest).not.toBeNull()
    const reviewerAttrs = `${reviewerLatest?.[1] ?? ''}${reviewerLatest?.[2] ?? ''}${reviewerLatest?.[3] ?? ''}`
    expect(reviewerAttrs).toContain('data-turns="1"')
    expect(reviewerAttrs).not.toContain('disabled')
  })

  it('renders selected run timing, tokens and changed files', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="selected-run"')
    expect(html).toContain('data-run-id="20"')
    expect(html).toContain('src/x.ts')
    expect(html).toContain('900 in / 120 out')
  })

  it('shows the open attention prompt', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="attention-card"')
    expect(textOf(html)).toContain('attention #42')
    expect(html).toContain('Where should the retry button live?')
  })

  it('strips legacy daemon guidance from a reconcile_required attention in reconcile state', () => {
    const html = renderWithDetail({
      state: 'reconcile',
      reconcile_reason: 'merge indeterminate.',
      pending_effect: 'merge:abc',
      attention: {
        ...DETAIL.attention!,
        kind: 'reconcile_required',
        prompt_text:
          'The daemon stopped during the merging stage while merge:abc was in flight. ' +
          'Verify the remote result before resolving this task. If the merge did not land, use resolve_unmerged.',
      },
    })
    expect(textOf(html)).toContain('Verify the remote result before resolving this task.')
    expect(textOf(html)).not.toContain('use resolve_unmerged')
  })

  it('preserves a needs_input question verbatim even when it ends with the exact legacy suffix', () => {
    const prompt = 'Did the earlier push reach GitHub? If the merge did not land, use resolve_unmerged.'
    const html = renderWithDetail({ attention: { ...DETAIL.attention!, prompt_text: prompt } })
    expect(textOf(html)).toContain(prompt)
  })

  it('renders a plain user-question prompt verbatim (no legacy suffix)', () => {
    const html = renderWithDetail({
      attention: { ...DETAIL.attention!, prompt_text: 'Should the worker also update the changelog?' },
    })
    expect(textOf(html)).toContain('Should the worker also update the changelog?')
  })

  it('renders only plain resume + cancel for a delivery effect in reconcile, with no confirm UI', () => {
    const html = renderWithDetail({
      state: 'reconcile',
      reconcile_reason: 'push outcome unknown.',
      pending_effect: 'push:abc',
      attention: { ...DETAIL.attention!, kind: 'reconcile_required' },
    })
    expect(html).toContain('data-testid="action-resume"')
    expect(html).toContain('data-testid="action-cancel"')
    expect(html).not.toContain('data-testid="action-resume_confirm"')
    expect(textOf(html)).toContain('continues delivery when the checks pass')
    expect(html).not.toContain('Resolve unmerged')
  })

  it('renders Resolve unmerged only for a merge effect with the still-open, unlanded-merge hint', () => {
    const html = renderWithDetail({
      state: 'reconcile',
      reconcile_reason: 'merge indeterminate.',
      pending_effect: 'merge:abc',
      attention: { ...DETAIL.attention!, kind: 'reconcile_required' },
    })
    expect(html).toContain('data-testid="action-resolve_unmerged"')
    expect(textOf(html)).toContain('matching PR is still open')
    expect(textOf(html)).toContain('merge did not land')
    expect(html).toContain('data-testid="action-cancel"')
  })

  it('renders review_report through the injected Markdown component', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="review-report"')
    expect(html).toContain('data-testid="markdown-stub"')
    expect(html).toContain('Approved with notes.')
  })

  it('shows the state-appropriate controls for needs_input', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="action-reply"')
    expect(html).toContain('data-testid="action-cancel"')
    expect(html).not.toContain('data-testid="action-approve_merge"')
  })

  it('renders the actor panel display fields from the session-guarded query cache', () => {
    const html = renderPage()
    expect(html).toContain('worker · implement page')
    expect(html).toContain('base_branch_stale')
  })

  it('offers the talk-log audit download link from the task ID, not from mailbox data', () => {
    const html = renderPage()
    const link = /<a[^>]*data-testid="talk-log-download"[^>]*>[^<]*<\/a>/.exec(html)?.[0] ?? ''
    expect(link).toContain('href="/api/v1/tasks/t-abc/talk-log"')
    expect(link).toContain('download=""')
    expect(link).toContain('Download talk log')
    // A plain same-origin GET link: no session fetch or Blob workaround.
    expect(link).not.toContain('target=')
  })

  it('encodes the task ID in the talk-log href', () => {
    const cache = makeCache()
    const html = renderToString(
      <MemoryRouter>
        <QueryClientProvider client={cache}>
          <TaskDetailPage taskId="t a/b" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
        </QueryClientProvider>
      </MemoryRouter>,
    )
    expect(html).toContain('href="/api/v1/tasks/t%20a%2Fb/talk-log"')
  })

  it('shows a loading state when the snapshot is missing', () => {
    const cache = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity, refetchOnMount: false } },
    })
    const html = renderToString(
      <MemoryRouter>
        <QueryClientProvider client={cache}>
          <TaskDetailPage taskId="t-abc" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
        </QueryClientProvider>
      </MemoryRouter>,
    )
    expect(html).toContain('data-testid="task-loading"')
    expect(html).toContain('Loading task…')
    // Direct URLs render the return link even before any snapshot arrives
    // (migrated from the retired cockpit detail placeholder coverage).
    expect(html).toContain('data-testid="back-link"')
    expect(html).toContain('href="/tasks"')
    expect(html).toContain('aria-label="Back to tasks"')
  })

  it('fits the h-dvh flex main without page-level layout', () => {
    const html = renderPage()
    expect(html).toMatch(/data-testid="task-detail-page"[^>]*class="[^"]*h-full[^"]*min-h-0/)
    expect(html).toMatch(/data-testid="task-panels"[^>]*class="[^"]*flex-1/)
  })

  it('truly fills the log panel: the log container is a flex column that grows', () => {
    const html = renderPage()
    const container = /<div class="([^"]*)" data-testid="log-panel-container">/.exec(html)?.[1] ?? ''
    for (const token of ['flex', 'min-h-0', 'flex-1', 'flex-col']) {
      expect(container.split(' ')).toContain(token)
    }
  })
})

describe('TaskDetailPage composition (desktop >=1024px)', () => {
  it('renders the three columns Actor → Execution Trace → controls in DOM order', () => {
    ;(globalThis as { window?: unknown }).window = { matchMedia: matchMediaStub(true) }
    const html = renderPage()
    expect(html).toMatch(/data-testid="task-panels"[^>]*class="[^"]*grid grid-cols-\[minmax\(0,0\.95fr\)/)
    const actorsAt = html.indexOf('data-testid="panel-actors"')
    const logsAt = html.indexOf('data-testid="panel-logs"')
    const detailsAt = html.indexOf('data-testid="panel-details"')
    expect(actorsAt).toBeGreaterThan(-1)
    expect(logsAt).toBeGreaterThan(actorsAt)
    expect(detailsAt).toBeGreaterThan(logsAt)
  })

  it('renders all three columns in flow without inert log containers', () => {
    ;(globalThis as { window?: unknown }).window = { matchMedia: matchMediaStub(true) }
    const html = renderPage()
    const logs = /<div[^>]*data-testid="panel-logs"[^>]*>/.exec(html)?.[0] ?? ''
    expect(logs).not.toContain('-left-[9999px]')
    expect(logs).toContain('aria-hidden="false"')
    expect(logs).toContain('data-offscreen="false"')
    // The mobile tablist stays in the DOM but is desktop-hidden via CSS.
    expect(html).toContain('lg:hidden')
  })
})

/** A daemon-persisted verdict: exact ```json LF fence with outer whitespace. */
const VERDICT_PAYLOAD = {
  decision: 'APPROVE',
  baseline: '3f9c2a1b7d4e5a6b8c9d0e1f2a3b4c5d6e7f8091',
  breakerState: 'NORMAL',
  scopeAudit: 'COMPLETE',
  summary: '## Technical appendix\n\n- Scope audit: `COMPLETE`.',
  decisionBrief: '## Decision\n\n**Approve** at the frozen baseline.',
}
const FENCED_VERDICT_REPORT = ['\n```json', JSON.stringify(VERDICT_PAYLOAD, null, 2), '```\n'].join('\n')

describe('TaskDetailPage review report display boundary', () => {
  it('renders a fenced JSON verdict as decisionBrief then summary Markdown blocks', () => {
    const html = renderWithDetail({ review_report: FENCED_VERDICT_REPORT })
    const briefAt = html.indexOf('data-testid="review-report-brief"')
    const summaryAt = html.indexOf('data-testid="review-report-summary"')
    expect(briefAt).toBeGreaterThan(-1)
    expect(summaryAt).toBeGreaterThan(briefAt)
    const brief = html.slice(briefAt, summaryAt)
    expect(brief).toContain('## Decision')
    expect(brief).toContain('**Approve** at the frozen baseline.')
    expect(html.slice(summaryAt)).toContain('## Technical appendix')
    // Raw persisted JSON never leaks through a recognized verdict.
    expect(html).not.toContain('```json')
    expect(html).not.toContain('scopeAudit')
  })

  it('falls back to the verbatim report for malformed or unrecognized text', () => {
    const raw = '{"decision": "APPROVE"}' // JSON, but missing baseline/summary
    const html = renderWithDetail({ review_report: raw })
    expect(html).toContain('data-testid="review-report"')
    expect(html).not.toContain('data-testid="review-report-summary"')
    expect(html).not.toContain('data-testid="review-report-brief"')
    // The original text renders byte-for-byte through the fallback (React
    // escapes the double quotes in text content).
    expect(html).toContain('{&quot;decision&quot;: &quot;APPROVE&quot;}')
  })
})

describe('TaskDetailPage protected-path approval evidence', () => {
  // Zustand uses the initial store snapshot during server rendering.
  const initialSession = useSessionStore.getInitialState()
  const originalSession = { ...initialSession }

  beforeEach(() => {
    Object.assign(initialSession, { phase: 'ready', sessionId: 3 })
  })

  afterEach(() => {
    Object.assign(initialSession, originalSession)
  })

  const attention: TaskAttention = {
    ...DETAIL.attention!,
    kind: 'ready_to_merge',
    revision: 10,
    prompt_text: 'Confirm the merge.',
  }

  function approval(overrides: Partial<TaskAttention> = {}) {
    return renderWithDetail({ state: 'ready_to_merge', attention: { ...attention, ...overrides } })
  }

  function expectEnabledApproval(html: string) {
    const button = /<button[^>]*data-testid="action-approve_merge"[^>]*>/.exec(html)?.[0]
    expect(button).toBeDefined()
    expect(button).not.toContain(' disabled=')
  }

  it('shows the bound target in the summary and action and keeps both saved approval reasons', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: 'release/requested',
        effective_base_branch: 'release/<bound>',
        state: 'ready_to_merge',
        attention: {
          ...attention,
          external_refs: { protected_branch: 'release/[REDACTED]' },
          protected_paths: { paths: ['deploy/current.yaml'], total: 1 },
        },
      }),
    )

    expect(html.replace(/<[^>]*>/g, '')).toContain('clickvibe/issue-270 → release/&lt;bound&gt;')
    expect(html).toContain('Approve merge into release/&lt;bound&gt;')
    expect(html).toMatch(/Protected branch/i)
    expect(html).toMatch(/Explicit target/i)
    expect(html).toContain('Confirm the merge.')
    expect(html).toContain('deploy/current.yaml')
    expectEnabledApproval(html)
  })

  it('styles the explicit target in head-to-target order even when it equals the repository default', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: 'integration',
        effective_base_branch: 'integration',
        state: 'ready_to_merge',
        attention,
      }),
    )
    expect(html).toMatch(/clickvibe\/issue-270 → <span class="[^"]*rounded-full[^"]*">integration<\/span>/)
    expect(html).toContain('Explicit target integration')
    expect(html).toContain('Approve merge into integration')
    expectEnabledApproval(html)
  })

  it.each([undefined, '', ['release/legacy'], 'invalid branch'].map((base_branch) => ({ base_branch })))(
    'keeps the bound target plain with declaration $base_branch',
    ({ base_branch }) => {
      const html = textOf(
        renderWithDetail({
          ...readTaskBranches({ branch: DETAIL.branch, base_branch, effective_base_branch: 'integration' }),
          state: 'ready_to_merge',
          attention,
        }),
      )
      expect(html).toContain('clickvibe/issue-270 → integration</span>')
      expect(html).not.toMatch(/Explicit target|Protected branch/i)
      expect(html).toContain('Approve merge into integration')
      expectEnabledApproval(html)
    },
  )

  it.each([{ status: 'resolved' }, { kind: 'needs_input' }, { task_id: 'foreign' }, { revision: DETAIL.revision + 1 }])(
    'withholds branch warnings from mismatched approval evidence %j',
    (overrides) => {
      const html = renderWithDetail({
        base_branch: 'release/requested',
        effective_base_branch: 'release/bound',
        state: 'ready_to_merge',
        attention: { ...attention, external_refs: { protected_branch: 'release/bound' }, ...overrides },
      })
      expect(html).not.toMatch(/Protected branch|Explicit target|Approve merge into/i)
    },
  )

  it('renders a complete single path as literal text with its exact spaces and no read control', () => {
    const html = approval({ protected_paths: { paths: ['deploy/[policy]  <rules>.yaml'], total: 1 } })
    const evidence = /data-testid="protected-paths"[^>]*>(.*?)<\/section>/s.exec(textOf(html))?.[1] ?? ''
    expect(evidence).toContain('deploy/[policy]  &lt;rules&gt;.yaml')
    expect(evidence).toContain('whitespace-break-spaces')
    expect(evidence).toContain('wrap-anywhere')
    expect(evidence).not.toContain('<button')
    expectEnabledApproval(html)
  })

  it.each([
    [['deploy/first.yaml'], 73],
    [[], 73],
  ])('offers a read when the preview %j is shorter than the total', (paths, total) => {
    const html = approval({ protected_paths: { paths, total } })
    const evidence = /data-testid="protected-paths"[^>]*>(.*?)<\/section>/s.exec(textOf(html))?.[1] ?? ''
    expect(evidence).toContain(String(total))
    expect(evidence).toContain('<button')
    expect((evidence.match(/<li[ >]/g) ?? []).length).toBe(paths.length)
  })

  it('preserves the approval card for legacy and malformed optional evidence', () => {
    for (const html of [approval(), approval({ protected_paths: { paths: [null], total: 1 } })]) {
      expect(html).toContain('Confirm the merge.')
      expect(html).not.toContain('data-testid="protected-paths"')
      expectEnabledApproval(html)
    }
  })

  it('withholds cached protected paths when the session is no longer ready', () => {
    Object.assign(initialSession, { phase: 'anonymous' })

    const html = approval({ protected_paths: { paths: ['deploy/first.yaml'], total: 2 } })
    expect(html).toContain('Confirm the merge.')
    expect(html).not.toContain('deploy/first.yaml')
    expect(html).not.toContain('Read full saved list')
  })

  it('retains the preview and hides the optional read while task detail refresh has failed', async () => {
    const cache = makeCache()
    const key = taskDetailKey(DETAIL.id)
    cache.setQueryData(key, {
      ...DETAIL,
      effective_base_branch: 'release/next',
      state: 'ready_to_merge',
      attention: {
        ...attention,
        external_refs: { protected_branch: 'release/next' },
        protected_paths: { paths: ['deploy/first.yaml'], total: 2 },
      },
    })
    await cache.invalidateQueries({ queryKey: key })
    await expect(
      cache.fetchQuery({
        queryKey: key,
        queryFn: () =>
          Promise.reject({ kind: 'server', status: 503, code: 'unavailable', message: 'task unavailable' }),
      }),
    ).rejects.toMatchObject({ status: 503 })

    const html = renderPage(cache)
    expect(html).toContain('data-testid="task-refresh-error"')
    expect(html).toContain('deploy/first.yaml')
    expect(html).not.toContain('Read full saved list')
    expect(html).not.toMatch(/Protected branch|Approve merge into/i)
    expect(/<button[^>]*data-testid="action-approve_merge"[^>]*>/.exec(html)?.[0]).toContain(' disabled=')
  })
})

describe('TaskDetailPage branch target display (F4/F5)', () => {
  // Zustand uses the initial store snapshot during server rendering.
  const initialSession = useSessionStore.getInitialState()
  const originalSession = { ...initialSession }

  beforeEach(() => {
    Object.assign(initialSession, { phase: 'ready', sessionId: 3 })
  })

  afterEach(() => {
    Object.assign(initialSession, originalSession)
  })

  const approval = { ...DETAIL.attention!, kind: 'ready_to_merge', revision: 10 } as TaskAttention

  function expectEnabledApproval(html: string) {
    const button = /<button[^>]*data-testid="action-approve_merge"[^>]*>/.exec(html)?.[0]
    expect(button).toBeDefined()
    expect(button).not.toContain(' disabled=')
  }

  it('falls back to the snapshot default as plain text with the target-specific approval label', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: '',
        effective_base_branch: undefined,
        default_base_branch: 'release/v2',
        state: 'ready_to_merge',
        attention: approval,
      }),
    )
    expect(html).toContain('clickvibe/issue-270 → release/v2')
    expect(html).not.toMatch(/Explicit target|Protected branch/i)
    expect(html).not.toMatch(/rounded-full[^>]*>release\/v2</)
    expect(html).toContain('Approve merge into release/v2')
    expectEnabledApproval(html)
  })

  it('keeps the bound target ahead of the projected default', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: '',
        effective_base_branch: 'integration',
        default_base_branch: 'release/v2',
        state: 'ready_to_merge',
        attention: approval,
      }),
    )
    expect(html).toContain('clickvibe/issue-270 → integration')
    expect(html).not.toContain('release/v2')
    expect(html).toContain('Approve merge into integration')
  })

  it('keeps a valid declaration ahead of the projected default and highlights both equal values', () => {
    const declared = textOf(
      renderWithDetail({
        base_branch: 'release/requested',
        effective_base_branch: undefined,
        default_base_branch: 'release/v2',
        state: 'ready_to_merge',
        attention: approval,
      }),
    )
    expect(declared).toMatch(/clickvibe\/issue-270 → <span class="[^"]*rounded-full[^"]*">release\/requested<\/span>/)
    expect(declared).toContain('Explicit target release/requested')
    expect(declared).toContain('Approve merge into release/requested')
    expect(declared).not.toContain('release/v2')

    const equal = textOf(
      renderWithDetail({
        base_branch: 'integration',
        effective_base_branch: 'integration',
        default_base_branch: 'integration',
        state: 'ready_to_merge',
        attention: approval,
      }),
    )
    expect(equal).toMatch(/clickvibe\/issue-270 → <span class="[^"]*rounded-full[^"]*">integration<\/span>/)
    expect(equal).toContain('Explicit target integration')
    expect(equal).toContain('Approve merge into integration')
  })

  it('omits the false explicit badge and warning for a self-targeting declaration (F6)', () => {
    const html = textOf(
      renderWithDetail({
        // Production parses through fetchTaskDetail → readTaskBranches, so
        // seed the parsed projection of a declared self-target: the queued
        // task names its own (derived) head as the target.
        ...readTaskBranches({
          branch: DETAIL.branch,
          issue_number: DETAIL.issue_number,
          base_branch: DETAIL.branch,
          default_base_branch: 'release/v2',
        }),
        state: 'ready_to_merge',
        attention: { ...approval, external_refs: { protected_branch: 'release/v2' } },
      }),
    )
    // The projected default renders plain; the declaration is gone.
    expect(html).toContain('clickvibe/issue-270 → release/v2')
    expect(html).not.toMatch(/Explicit target|rounded-full[^>]*>release\/v2</)
    // Protection evidence still names the target; the false explicit warning
    // is omitted while the approval stays offered for the default.
    expect(html).toContain('Protected branch approval required for release/v2')
    expect(html).toContain('Approve merge into release/v2')
    expectEnabledApproval(html)
  })

  it('renders genuine producer truncation markers and drops implausibly short ones (F7)', () => {
    const truncation = 'a'.repeat(229) + '/[REDACTED]...'
    const kept = textOf(
      renderWithDetail({
        base_branch: '',
        state: 'ready_to_merge',
        attention: { ...approval, external_refs: readAttentionRefs({ protected_branch: truncation }) },
      }),
    )
    expect(kept).toContain(`Protected branch approval required for ${truncation}`)
    expectEnabledApproval(kept)
    const short = textOf(
      renderWithDetail({
        base_branch: '',
        state: 'ready_to_merge',
        attention: { ...approval, external_refs: readAttentionRefs({ protected_branch: 'release/v2...' }) },
      }),
    )
    expect(short).not.toMatch(/Protected branch|release\/v2\.\.\./)
    // The approval itself stays eligible without the false marker.
    expectEnabledApproval(short)
  })

  it('degrades safely on invalid or empty projections', () => {
    for (const default_base_branch of ['release/*', '']) {
      const html = textOf(
        renderWithDetail({
          // The page renders parser output: production reaches it only via
          // fetchTaskDetail → readTaskBranches, so seed the parsed projection.
          ...readTaskBranches({ branch: DETAIL.branch, base_branch: '', default_base_branch }),
          state: 'ready_to_merge',
          attention: approval,
        }),
      )
      expect(html).not.toContain('clickvibe/issue-270 →')
      expect(html).toContain('>Approve merge</button>')
      expectEnabledApproval(html)
    }
  })

  it('preserves the redacted approval marker when no target is available', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: '',
        effective_base_branch: undefined,
        default_base_branch: undefined,
        state: 'ready_to_merge',
        attention: { ...approval, external_refs: { protected_branch: 'release/[REDACTED]' } },
      }),
    )
    expect(html).toContain('Protected branch approval required for release/[REDACTED]')
    expectEnabledApproval(html)
  })

  it('rejects glob evidence as a branch marker and keeps the approval label on the bound target', () => {
    const html = textOf(
      renderWithDetail({
        base_branch: '',
        effective_base_branch: 'integration',
        state: 'ready_to_merge',
        // Production attention refs always pass through readAttentionRefs.
        attention: { ...approval, external_refs: readAttentionRefs({ protected_branch: 'release/*' }) },
      }),
    )
    expect(html).not.toMatch(/Protected branch|release\/\*/)
    expect(html).toContain('Approve merge into integration')
    expectEnabledApproval(html)
  })
})

describe('TaskDetailPage guards', () => {
  it('handles tasks without runs: LogPanel is not mounted and an empty hint shows', () => {
    const cache = makeCache()
    cache.setQueryData(taskDetailKey('t-abc'), { ...DETAIL, runs: [] })
    const html = renderToString(
      <MemoryRouter>
        <QueryClientProvider client={cache}>
          <TaskDetailPage taskId="t-abc" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
        </QueryClientProvider>
      </MemoryRouter>,
    )
    expect(html).toContain('data-testid="logs-empty"')
    expect(html).not.toContain('data-testid="log-panel-stub"')
    expect(html).toContain('data-testid="runs-empty"')
    // Actors without turns render disabled instead of dead clicks.
    const a1 = /<li[^>]*data-actor-id="a-1"[^>]*><button([^>]*)>/.exec(html)?.[1] ?? ''
    expect(a1).toContain('disabled=""')
    expect(a1).toContain('data-turns="0"')
    // The talk-log audit link is task-scoped, so it stays available without actors.
    expect(html).toContain('data-testid="talk-log-download"')
    expect(html).toContain('href="/api/v1/tasks/t-abc/talk-log"')
  })

  it('shows the local read error with a manual retry for a failed snapshot in the initial view', async () => {
    const failing = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity, refetchOnMount: false } },
    })
    failing.setQueryData(taskActorsKey('t-abc'), ACTORS)
    await expect(
      failing.fetchQuery({
        queryKey: taskDetailKey('t-abc'),
        queryFn: () =>
          Promise.reject({ kind: 'server', status: 500, code: 'internal_error', message: 'internal error' }),
      }),
    ).rejects.toBeTruthy()
    const html = renderToString(
      <MemoryRouter>
        <QueryClientProvider client={failing}>
          <TaskDetailPage taskId="t-abc" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
        </QueryClientProvider>
      </MemoryRouter>,
    )
    expect(html).toContain('data-testid="task-error"')
    expect(html).toContain('data-testid="task-retry"')
    expect(html).toContain('HTTP 500')
  })

  it('renders without the optional event source (static snapshot mode)', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="task-detail-page"')
  })
})

// Panel re-export sanity: the page composes the exact panel component.
describe('panel wiring', () => {
  it('composes ActorPanel for the actors column', () => {
    expect(ActorPanel).toBeTypeOf('function')
  })

  it('offers a local actionable retry for a failed refresh even with cached data, naming the actual GET failure', () => {
    const html = renderToString(
      <TaskRefreshError
        failure={{ kind: 'server', status: 500, code: 'internal_error', message: 'internal error' }}
        onRetry={() => {}}
      />,
    )
    expect(html).toContain('data-testid="task-refresh-error"')
    expect(html).toContain('data-testid="task-refresh-retry"')
    expect(html).toContain('Retry refresh')
    expect(html).toContain('outdated')
    expect(html).toContain('data-testid="task-refresh-error-cause"')
    expect(html).toContain('HTTP 500 internal_error')
  })
})

// ---------------------------------------------------------------------------
// Route adapter (lazy feature + lazy Markdown + real dependencies)
// ---------------------------------------------------------------------------

describe('TaskDetailRoute adapter', () => {
  it('binds the real log panel, lazily code-split Markdown and the main SSE subscription', async () => {
    const { default: TaskDetailRoute } = await import('./task-detail-route')
    const html = renderToString(
      <MemoryRouter initialEntries={['/tasks/t-abc']}>
        <QueryClientProvider client={makeCache()}>
          <Routes>
            <Route path="tasks/:id" element={<TaskDetailRoute />} />
          </Routes>
        </QueryClientProvider>
      </MemoryRouter>,
    )
    // The real virtualized log panel is composed (its own stable testids).
    expect(html).toContain('data-testid="run-log-panel"')
    expect(html).toContain('aria-label="Run log view"')
    expect(html).toMatch(/data-testid="run-log-scroll"/)
    // The review report Markdown is lazy: SSR shows the Suspense fallback
    // because the Streamdown chunk loads client-side only.
    expect(html).toContain('Loading report…')
    expect(html).not.toContain('Approved with notes.')
    // The page shell still renders around it.
    expect(html).toContain('data-testid="task-detail-page"')
    expect(html).toContain('data-testid="back-link"')
  })
})

it('renders ordinary verification deficits, legacy pending binding and safe saved review provenance', () => {
  const binding = {
    pr_number: 279,
    candidate_sha: 'frozen-head',
    base_sha: 'frozen-base',
    base_branch: 'dev',
    issue_digest: 'issue-digest',
  }
  const requirements = [
    { kind: 'ci', name: 'console-ci', complete: false, deficit: 'Matching check required' },
    { kind: 'manual', name: '<script>Browser QA</script>', command: 'pnpm test', complete: false },
    {
      kind: 'manual',
      name: 'free-text-verification-2',
      command_from_evidence: true,
      description: 'Measure startup time.\nSave the <report>.',
      complete: false,
    },
  ]
  const markup = renderWithDetail({
    pr_url: 'javascript:alert(1)',
    review_verification_pending: true,
    attention: { ...DETAIL.attention!, review_verification: { ...binding, requirements } },
    human_review: {
      ...binding,
      attention_id: 6,
      revision: 9,
      submitter_id: 7,
      verdict: 'changes_requested',
      accepted: false,
      requirements: null,
      manual_evidence: [
        {
          name: 'Browser QA',
          candidate_sha: 'frozen-head',
          command: 'pnpm test',
          result: 'pass',
          evidence_url: 'https://example.com/result',
        },
        {
          name: 'Another check',
          candidate_sha: 'frozen-head',
          command: 'pnpm test',
          result: 'pass',
          evidence_url: 'javascript:alert(2)',
        },
      ],
    },
  })
  expect(markup).toContain('Matching check required')
  expect(markup).toContain('&lt;script&gt;Browser QA&lt;/script&gt;')
  expect(markup).toContain('Measure startup time.\nSave the &lt;report&gt;.')
  expect(markup).toContain('等待重新验证')
  expect(markup).toContain('要求修改')
  expect(markup).toContain('href="https://example.com/result"')
  expect(markup).not.toContain('javascript:')
  expect(markup).toContain('data-testid="action-reply"')
  expect(markup).not.toContain('data-testid="action-review_takeover"')
})

describe('merged task evidence', () => {
  const externalMerge = {
    source: 'github_external',
    candidate_sha: 'a'.repeat(40),
    merge_commit_sha: 'b'.repeat(40),
    independent_review: 'missing',
    acceptance_evidence: 'missing',
    requirements: [],
  } satisfies NonNullable<TaskDetailData['external_merge']>

  it('keeps merged-candidate deficits separate from the retained report and human review', () => {
    const humanCandidate = 'c'.repeat(40)
    const reportCandidate = 'd'.repeat(40)
    const verdict = JSON.stringify({ decision: 'APPROVE', baseline: reportCandidate, summary: 'Retained report.' })
    const html = textOf(
      renderWithDetail({
        state: 'merged',
        attention: null,
        reviewed_sha: humanCandidate,
        review_report: ['```json', verdict, '```'].join('\n'),
        review_verification_pending: true,
        external_merge: {
          ...externalMerge,
          requirements: [
            {
              kind: 'manual',
              name: 'Browser QA',
              command: 'pnpm test',
              complete: false,
              deficit: 'Requires a passing result on this candidate',
            },
            { kind: 'ci', name: 'Completed CI', complete: true },
          ],
        },
        human_review: {
          pr_number: 279,
          candidate_sha: humanCandidate,
          base_sha: 'e'.repeat(40),
          base_branch: 'dev',
          issue_digest: 'issue-digest',
          attention_id: 6,
          revision: 9,
          submitter_id: 7,
          verdict: 'pass',
          accepted: true,
          manual_evidence: [],
          requirements: [],
        },
      }),
    )
    const landing = /data-testid="external-merge-evidence"[\s\S]*?<\/section>/.exec(html)?.[0]
    const review = /data-testid="review-report"[\s\S]*?<\/section>/.exec(html)?.[0]
    const human = /data-testid="human-review-evidence"[\s\S]*?<\/section>/.exec(html)?.[0]
    expect(landing).toContain('GitHub (external)')
    expect(landing).toContain(externalMerge.merge_commit_sha)
    expect(landing).toContain(externalMerge.candidate_sha)
    expect(landing).toContain(humanCandidate)
    expect(landing).toContain('Independent review</dt><dd>Missing')
    expect(landing).toContain('Acceptance evidence</dt><dd>Missing')
    expect(landing).toContain('Browser QA')
    expect(landing).toContain('pnpm test')
    expect(landing).toContain('Requires a passing result on this candidate')
    expect(landing).not.toContain('Completed CI')
    expect(review).toContain(reportCandidate)
    expect(review).toContain('differs from the merged candidate')
    expect(review).toContain('Retained report.')
    expect(review).not.toContain(humanCandidate)
    expect(human).toContain(humanCandidate)
    expect(html).toContain('No human actions are available while the task is merged.')
    expect(html).not.toContain('data-testid="controls-list"')
    expect(html).not.toContain('data-testid="attention-card"')
    expect(html).not.toContain('等待重新验证')
  })

  it('distinguishes satisfied and unknown evidence without inferring a legacy report binding', () => {
    const html = renderWithDetail({
      state: 'merged',
      attention: null,
      external_merge: {
        ...externalMerge,
        independent_review: 'satisfied',
        acceptance_evidence: 'unknown',
      },
    })
    expect(html).toContain('Independent review</dt><dd>Satisfied')
    expect(html).toContain('Acceptance evidence</dt><dd>Unknown')
    expect(textOf(html)).toContain('Report candidate · Unknown')
    expect(html).toContain('Approved with notes.')
  })

  it('preserves the ordinary merged detail when the external merge projection is absent', () => {
    const html = textOf(renderWithDetail({ state: 'merged', attention: null }))
    expect(html).toContain('data-state="merged"')
    expect(html).toContain('href="/tasks"')
    expect(html).toContain('href="https://github.com/ai-daming/clickvibe/pull/279"')
    expect(html).toContain('Approved with notes.')
    expect(html).toContain('No human actions are available while the task is merged.')
    expect(html).not.toContain('external-merge-evidence')
    expect(html).not.toContain('Report candidate')
  })
})

describe('TaskDetailPage partial delivery (issue #478)', () => {
  const PARTIAL = {
    turn_id: 12,
    deferred: ['真实机构验收'],
    remaining: '- [ ] 真实第二家机构全链路端到端验收\n- [ ] 礼玥实际环境核心流程回归',
  }

  it('labels a merged partial delivery and shows the open-Issue panel with remaining work and deferred names', () => {
    const html = renderWithDetail({ state: 'merged', attention: null, partial_delivery: PARTIAL })
    // The state label itself says this is a merged partial delivery.
    expect(html).toContain('data-state="merged"')
    expect(textOf(html)).toContain('Merged · 部分交付')
    const panel = /data-testid="partial-delivery-panel"[\s\S]*?<\/section>/.exec(textOf(html))?.[0] ?? ''
    expect(panel).toContain('部分交付')
    expect(panel).toContain('Lead 轮次 #12')
    expect(panel).toContain('来源 Issue 保持打开')
    expect(panel).toContain('不代表需求已完成')
    // The merged panel points at the next-round continuation.
    expect(panel).toContain('剩余事项可开始下一轮继续处理')
    expect(panel).toContain('经人同意本轮不再要求的验收证据')
    expect(panel).toContain('真实机构验收')
    expect(panel).toContain('剩余验收事项')
    expect(panel).toContain('- [ ] 真实第二家机构全链路端到端验收')
    expect(panel).toContain('- [ ] 礼玥实际环境核心流程回归')
    // The remaining work renders verbatim as preformatted text, never through
    // the Markdown component.
    expect(panel).not.toContain('markdown-stub')
    // The merged partial delivery is the one merged shape with a write: the
    // next-round control, and nothing else.
    expect(textOf(html)).not.toContain('No human actions are available while the task is merged.')
    expect(html).toContain('data-testid="controls-list"')
    expect(html).toContain('data-testid="action-continue"')
    expect(html).not.toContain('data-testid="action-cancel"')
    const button = /<button[^>]*data-testid="action-continue"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).not.toBe('')
    expect(button).not.toContain(' disabled=')
  })

  it('keeps an ordinary merged task label and detail unchanged', () => {
    const html = renderWithDetail({ state: 'merged', attention: null })
    expect(html).toContain('data-state="merged"')
    expect(textOf(html)).toContain('Merged')
    expect(textOf(html)).not.toContain('部分交付')
    expect(html).not.toContain('data-testid="partial-delivery-panel"')
    expect(html).not.toContain('data-testid="task-partial"')
  })

  it('marks a non-merged task carrying only the recorded decision without changing its label or actions', () => {
    const html = renderWithDetail({
      state: 'ready_to_merge',
      attention: { ...DETAIL.attention!, kind: 'ready_to_merge', prompt_text: 'Confirm the merge.' },
      partial_delivery: { turn_id: 7, deferred: ['真实机构验收'] },
    })
    // The state label stays ordinary; the compact marker badge signals the
    // agreement, and the panel keeps its claim prospective (not yet merged).
    expect(html).toContain('data-state="ready_to_merge"')
    expect(textOf(html)).toContain('Ready to merge')
    expect(html).toContain('data-testid="task-partial"')
    expect(textOf(html)).toContain('部分交付')
    const panel = /data-testid="partial-delivery-panel"[\s\S]*?<\/section>/.exec(textOf(html))?.[0] ?? ''
    expect(panel).not.toContain('来源 Issue 保持打开')
    expect(panel).toContain('本轮已同意部分交付')
    expect(panel).toContain('真实机构验收')
    // The decision alone adds no writes: the ready_to_merge plan is unchanged.
    expect(html).toContain('data-testid="action-approve_merge"')
    expect(html).toContain('data-testid="action-reply"')
    expect(html).toContain('data-testid="action-cancel"')
  })

  it('shows nothing of the delivery on a cancelled task: no marker, no panel, the ordinary label', () => {
    const html = renderWithDetail({ state: 'cancelled', attention: null, partial_delivery: PARTIAL })
    expect(html).toContain('data-state="cancelled"')
    expect(textOf(html)).toContain('Cancelled')
    expect(html).not.toContain('data-testid="partial-delivery-panel"')
    expect(html).not.toContain('data-testid="task-partial"')
    expect(textOf(html)).not.toContain('部分交付')
  })
})

describe('TaskDetailPage delivery history and next round (issue #478 second half)', () => {
  const HISTORY = [
    {
      round: 1,
      pr_number: 279,
      pr_url: 'https://github.com/ai-daming/clickvibe/pull/279',
      remaining: '- [ ] 真实第二家机构全链路端到端验收',
      deferred: ['真实机构验收'],
      merged_at: '2026-02-10T08:00:00Z',
    },
    {
      round: 2,
      pr_number: 301,
      pr_url: 'https://github.com/ai-daming/clickvibe/pull/301',
      remaining: '- [ ] 礼玥实际环境核心流程回归',
      deferred: [],
      merged_at: '2026-12-01T09:30:00Z',
    },
  ]

  it('renders both finished rounds with round numbers, PR links, deferred evidence, remaining work and merge times', () => {
    const html = textOf(renderWithDetail({ state: 'running', attention: null, delivery_history: HISTORY }))
    const panel = /data-testid="delivery-history-panel"[\s\S]*?<\/section>/.exec(html)?.[0] ?? ''
    expect(panel).toContain('交付历史')
    expect(panel).toContain('第 1 轮')
    expect(panel).toContain('第 2 轮')
    expect(panel).toContain('href="https://github.com/ai-daming/clickvibe/pull/279"')
    expect(panel).toContain('href="https://github.com/ai-daming/clickvibe/pull/301"')
    expect(panel).toContain('PR #279')
    expect(panel).toContain('PR #301')
    expect(panel).toContain('合并于 2026-02-10 08:00 UTC')
    expect(panel).toContain('合并于 2026-12-01 09:30 UTC')
    expect(panel).toContain('经人同意本轮不再要求的验收证据')
    expect(panel).toContain('真实机构验收')
    expect(panel).toContain('剩余验收事项')
    expect(panel).toContain('- [ ] 真实第二家机构全链路端到端验收')
    expect(panel).toContain('- [ ] 礼玥实际环境核心流程回归')
    // The remaining work renders verbatim as preformatted text, never through
    // the Markdown component.
    expect(panel).not.toContain('markdown-stub')
  })

  // Every task state: the record of delivered rounds outlives the round it
  // belongs to, whatever the current round is going through.
  const EVERY_STATE: readonly TaskState[] = [
    'waiting_deps',
    'queued',
    'running',
    'needs_input',
    'reviewing',
    'ready_to_merge',
    'merging',
    'merged',
    'reconcile',
    'cancelled',
  ]

  it('keeps the history visible in every state of the next round, paused or terminal included', () => {
    for (const state of EVERY_STATE) {
      const html = renderWithDetail({ state, attention: null, delivery_history: HISTORY })
      expect(html).toContain('data-testid="delivery-history-panel"')
    }
  })

  it('drops a malformed history instead of rendering it', () => {
    // Production parses through fetchTaskDetail → readDeliveryHistory, so the
    // page only ever sees the parsed projection: run the real reader on a
    // malformed array and give the page what it returns.
    const html = renderWithDetail({
      state: 'running',
      attention: null,
      delivery_history: readDeliveryHistory([HISTORY[0], { ...HISTORY[1], pr_number: 0 }]),
    })
    expect(html).not.toContain('data-testid="delivery-history-panel"')
    expect(textOf(html)).not.toContain('交付历史')
    expect(textOf(html)).not.toContain('第 1 轮')
  })

  it('renders no history panel or round wording for a task without delivery_history', () => {
    const html = renderWithDetail({ state: 'merged', attention: null })
    expect(html).not.toContain('data-testid="delivery-history-panel"')
    expect(textOf(html)).not.toContain('交付历史')
    expect(textOf(html)).not.toContain('第 1 轮')
    expect(textOf(html)).toContain('No human actions are available while the task is merged.')
    expect(html).not.toContain('data-testid="action-continue"')
  })

  it('offers the continue control only for a merged task carrying the partial-delivery record', () => {
    const merged = /<button[^>]*data-testid="action-continue"[^>]*>/.exec(
      renderWithDetail({ state: 'merged', attention: null, partial_delivery: { turn_id: 12 } }),
    )?.[0]
    expect(merged).not.toBeUndefined()
    expect(merged).not.toContain(' disabled=')
    for (const state of ['queued', 'running', 'cancelled'] as const) {
      const html = renderWithDetail({ state, attention: null, partial_delivery: { turn_id: 12 } })
      expect(html).not.toContain('data-testid="action-continue"')
    }
  })
})
