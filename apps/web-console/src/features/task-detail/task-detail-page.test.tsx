import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToString } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'

import { useSessionStore } from '@/session/store'
import { ActorPanel } from './actor-panel'
import { type TaskActorsData, taskActorsKey, taskDetailKey } from './task-detail-api'
import type { TaskDetailData } from './task-detail-model'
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
      target_files: [],
      changed_files: ['src/a.ts'],
      tokens_in: 1200,
      tokens_out: 340,
      duration_ms: 252000,
      started_at: '2026-02-10T08:01:00Z',
      finished_at: '2026-02-10T08:05:12Z',
      actor_id: '',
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
      id: 12,
      task_id: 't-abc',
      status: 'running',
      backend: 'codex',
      model: 'gpt-5',
      session_id: 's3',
      pid: 4242,
      attempt: 2,
      target_files: ['src/x.ts'],
      changed_files: ['src/x.ts'],
      tokens_in: 900,
      tokens_out: 120,
      duration_ms: 0,
      started_at: '2026-02-10T09:20:00Z',
      role: 'reviewer',
    },
  ],
}

const ACTORS: TaskActorsData = {
  task_id: 't-abc',
  actors: [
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

function StubLogPanel({ taskId, runId, backend }: { taskId: string; runId: number; backend?: string }) {
  return (
    <div data-testid="log-panel-stub" data-run-id={runId} data-backend={backend ?? ''} data-task={taskId}>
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

function renderPage(cache: QueryClient = makeCache()): string {
  return renderToString(
    <MemoryRouter initialEntries={['/tasks/t-abc']}>
      <QueryClientProvider client={cache}>
        <TaskDetailPage taskId="t-abc" LogPanel={StubLogPanel} Markdown={StubMarkdownComponent} />
      </QueryClientProvider>
    </MemoryRouter>,
  )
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
    token: 'test-token',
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
    token: null,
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

  it('renders three keyboard-accessible tabs with roving tabindex', () => {
    const html = renderPage()
    expect(html).toContain('role="tablist"')
    expect(html).toContain('aria-label="Task sections"')
    for (const id of ['overview', 'actors', 'logs']) {
      expect(html).toContain(`data-testid="tab-${id}"`)
      expect(html).toContain(`id="tab-${id}"`)
      expect(html).toContain(`aria-controls="panel-${id}"`)
    }
    expect(html).toMatch(/aria-selected="true"[^>]*data-testid="tab-overview"/)
    const actorsTab = /<button[^>]*data-testid="tab-actors"[^>]*>/.exec(html)?.[0] ?? ''
    expect(actorsTab).toContain('tabindex="-1"')
  })

  it('keeps every panel mounted so controls, drafts and the log panel survive tab toggles', () => {
    const html = renderPage()
    // Active overview content…
    expect(html).toContain('data-testid="panel-overview"')
    // …and the hidden actors/logs panels are still fully rendered in HTML.
    expect(html).toContain('data-testid="panel-actors"')
    expect(html).toContain('Implemented the page skeleton.')
    expect(html).toContain('data-testid="panel-logs"')
    expect(html).toContain('data-testid="log-panel-stub"')
  })

  it('hides inactive mobile panels via hidden or an inert measurable offscreen container for logs', () => {
    const html = renderPage()
    // Overview is the active tab; the actors panel is plain `hidden`.
    const actors = /<div[^>]*data-testid="panel-actors"[^>]*>/.exec(html)?.[0] ?? ''
    expect(actors).toContain('hidden')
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
    expect(html).toContain('data-run-id="12"')
    expect(html).toContain('4m 12s')
    expect(html).toContain('1.2k in / 340 out')
  })

  it('selects the newest run by default and passes taskId/runId/backend to LogPanel', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="run-select"')
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-run-id="12"/)
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-backend="codex"/)
    expect(html).toMatch(/data-testid="log-panel-stub"[^>]*data-task="t-abc"/)
    expect(html).toMatch(/<option[^>]*value="12"[^>]*selected=""/)
  })

  it('renders selected run timing, tokens and changed files', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="selected-run"')
    expect(html).toContain('data-run-id="12"')
    expect(html).toContain('src/x.ts')
    expect(html).toContain('900 in / 120 out')
  })

  it('shows the open attention prompt', () => {
    const html = renderPage()
    expect(html).toContain('data-testid="attention-card"')
    expect(textOf(html)).toContain('attention #42')
    expect(html).toContain('Where should the retry button live?')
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
  })

  it('fits the h-dvh flex main without page-level layout', () => {
    const html = renderPage()
    expect(html).toMatch(/data-testid="task-detail-page"[^>]*class="[^"]*h-full[^"]*min-h-0/)
    expect(html).toMatch(/data-testid="task-panels"[^>]*class="[^"]*flex-1/)
  })
})

describe('TaskDetailPage composition (desktop >=1024px)', () => {
  it('renders all three columns in flow without inert log containers', () => {
    ;(globalThis as { window?: unknown }).window = { matchMedia: matchMediaStub(true) }
    const html = renderPage()
    expect(html).toMatch(/data-testid="task-panels"[^>]*class="[^"]*grid grid-cols-\[minmax\(0,1\.05fr\)/)
    const logs = /<div[^>]*data-testid="panel-logs"[^>]*>/.exec(html)?.[0] ?? ''
    expect(logs).not.toContain('-left-[9999px]')
    expect(logs).toContain('aria-hidden="false"')
    expect(logs).toContain('data-offscreen="false"')
    // The mobile tablist stays in the DOM but is desktop-hidden via CSS.
    expect(html).toContain('lg:hidden')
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
  })

  it('shows the local read error with a manual retry for a failed snapshot', async () => {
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

  it('offers a local actionable retry for a failed refresh even with cached data', () => {
    const html = renderToString(<TaskRefreshError onRetry={() => {}} />)
    expect(html).toContain('data-testid="task-refresh-error"')
    expect(html).toContain('data-testid="task-refresh-retry"')
    expect(html).toContain('Retry refresh')
    expect(html).toContain('outdated')
  })
})
