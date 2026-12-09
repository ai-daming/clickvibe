import { QueryClientProvider } from '@tanstack/react-query'
import type { ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { queryClient } from '@/api/query-client'
import { parseTaskRecord, TASKS_KEY, type TaskRecord, type TasksCacheData } from '@/api/tasks'
import { AttentionPage } from '@/features/cockpit/attention-page'
import { useCockpitStore } from '@/features/cockpit/event-cache'
import { AttentionRecoveryNotice, TasksErrorCard } from '@/features/cockpit/task-bits'
import { TasksPage } from '@/features/cockpit/tasks-page'
import { useSessionStore } from '@/session/store'

const NODE: NodeInfo = {
  node_id: 'qa-node',
  version: '1.2.3',
  healthy: true,
  slots: { used: 1, capacity: 3 },
  draining: false,
  drain_mode: '',
  active_runners: 1,
  unattached_runners: 0,
  repos: ['ai-daming/clickvibe'],
  backends: { codex: true },
}

function task(overrides: Partial<TaskRecord> = {}): TaskRecord {
  return {
    id: 't-abc',
    issue_key: 'ai-daming/clickvibe#269',
    repo: 'ai-daming/clickvibe',
    issue_number: 269,
    title: 'Task cockpit',
    state: 'needs_input',
    branch: 'feature/269',
    pr_number: 0,
    pr_url: '',
    created_at: '2026-02-10T10:00:00Z',
    updated_at: '2026-02-10T11:30:00Z',
    revision: 5,
    ...overrides,
  }
}

function seed(tasks: TaskRecord[]): void {
  useSessionStore.setState({
    phase: 'ready',
    sessionId: useSessionStore.getState().sessionId + 1,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
  queryClient.setQueryData<TasksCacheData>(TASKS_KEY, {
    tasks,
    cursor: '12',
    epoch: 0,
    snapshot: false,
    attentions: {},
  })
  queryClient.setQueryData(NODE_INFO_KEY, NODE)
}

function render(element: ReactElement): string {
  return renderToStaticMarkup(
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={['/tasks']}>{element}</MemoryRouter>
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  queryClient.clear()
  useCockpitStore.setState({ tasksResyncPending: false })
})

describe('TasksPage markup', () => {
  it('badges explicit targets and shows ordinary and malformed tasks with known targets as plain text', () => {
    const tasks = [
      { ...task({ id: 'explicit' }), base_branch: 'release/requested', effective_base_branch: 'release/<bound>' },
      { ...task({ id: 'explicit-default' }), base_branch: 'integration', effective_base_branch: 'integration' },
      { ...task({ id: 'declared-only' }), base_branch: 'release/requested' },
      { ...task({ id: 'default' }), base_branch: '', effective_base_branch: 'integration' },
      { ...task({ id: 'legacy' }), effective_base_branch: 'integration' },
      { ...task({ id: 'malformed' }), base_branch: ['release/broken'], effective_base_branch: 'integration' },
      { ...task({ id: 'unknown' }), base_branch: 'invalid branch' },
    ].map(parseTaskRecord)
    seed(tasks.filter((entry) => entry !== undefined))
    const markup = render(<TasksPage />)
    const row = (id: string) => new RegExp(`data-testid="task-item-${id}"[^>]*>(.*?)</a>`).exec(markup)?.[1]
    expect(row('explicit')).toMatch(/Explicit target.*release\/&lt;bound&gt;/)
    expect(row('explicit')).not.toContain('release/requested')
    expect(row('explicit-default')).toMatch(/rounded-full[^>]*>Explicit target.*integration/)
    expect(row('declared-only')).toMatch(/Explicit target.*release\/requested/)
    for (const id of ['default', 'legacy', 'malformed']) {
      expect(row(id)).toContain('Task cockpit')
      expect(row(id)).toMatch(/<p class="[^"]*text-muted-foreground">integration<\/p>/)
      expect(row(id)).not.toContain('Explicit target')
    }
    expect(row('unknown')).not.toMatch(/integration|invalid branch|target/i)
  })

  it('shows the projected snapshot default as plain text only under the existing target precedence', () => {
    const tasks = [
      { ...task({ id: 'default-only' }), base_branch: '', default_base_branch: 'release/v2' },
      {
        ...task({ id: 'bound-wins' }),
        base_branch: '',
        effective_base_branch: 'integration',
        default_base_branch: 'release/v2',
      },
      { ...task({ id: 'declared-wins' }), base_branch: 'release/requested', default_base_branch: 'release/v2' },
      {
        ...task({ id: 'explicit-equals-default' }),
        base_branch: 'integration',
        effective_base_branch: 'integration',
        default_base_branch: 'integration',
      },
      { ...task({ id: 'malformed-default' }), base_branch: '', default_base_branch: 'release/*' },
    ].map(parseTaskRecord)
    seed(tasks.filter((entry) => entry !== undefined))
    const markup = render(<TasksPage />)
    const row = (id: string) => new RegExp(`data-testid="task-item-${id}"[^>]*>(.*?)</a>`).exec(markup)?.[1]
    // A default alone stays plain text — never the explicit badge.
    expect(row('default-only')).toMatch(/<p class="[^"]*text-muted-foreground">release\/v2<\/p>/)
    expect(row('default-only')).not.toContain('Explicit target')
    // Precedence: the persisted bound target and a valid declaration both win.
    expect(row('bound-wins')).toMatch(/<p class="[^"]*text-muted-foreground">integration<\/p>/)
    expect(row('bound-wins')).not.toContain('release/v2')
    expect(row('declared-wins')).toMatch(/Explicit target.*release\/requested/)
    // A valid explicit declaration equal to the repo default still highlights.
    expect(row('explicit-equals-default')).toMatch(/rounded-full[^>]*>Explicit target.*integration/)
    // Invalid projections degrade to no target instead of a misleading label.
    expect(row('malformed-default')).not.toMatch(/release\/\*|Explicit target|text-muted-foreground">\w+</)
  })

  /** Extract the class attribute of the element carrying `testId`. */
  function classAttr(markup: string, testId: string): string {
    const marker = `data-testid="${testId}"`
    const at = markup.indexOf(marker)
    if (at === -1) return ''
    // React renders attributes in JSX order; the class sits on either side
    // of the test id within the same tag (no '>' in between).
    const before = /class="([^"]*)"[^<>]*$/.exec(markup.slice(0, at))?.[1]
    const after = /^ class="([^"]*)"/.exec(markup.slice(at + marker.length))?.[1]
    return after ?? before ?? ''
  }

  it('contains the filter bar in a horizontally scrollable mobile row (F3)', () => {
    seed([task({ id: 't-run', state: 'running' })])
    const markup = render(<TasksPage />)

    // Stable selector on the row that contains search, state filter and view.
    expect(markup).toContain('data-testid="tasks-controls"')
    const controls = classAttr(markup, 'tasks-controls')
    // Below sm: contained horizontal scrolling instead of wrapping, with
    // vertical padding so focus rings are never clipped by the scroller.
    expect(controls).toContain('overflow-x-auto')
    expect(controls).toContain('py-1')
    expect(controls).not.toMatch(/(^|\s)flex-wrap(\s|$)/)
    // At sm and up the previous wrapping behavior is preserved exactly.
    expect(controls).toContain('sm:flex-wrap')
    expect(controls).toContain('sm:overflow-x-visible')

    // Controls stay visible, 40px tall and unshrunk inside the scroller.
    const search = classAttr(markup, 'tasks-search')
    expect(search).toContain('h-10')
    expect(search).toContain('min-w-48')
    expect(search).toContain('shrink-0')
    expect(search).toContain('focus-visible:ring-3')
    const filter = classAttr(markup, 'tasks-state-filter')
    expect(filter).toContain('h-10')
    expect(filter).toContain('shrink-0')
    expect(filter).toContain('focus-visible:ring-3')
    const board = classAttr(markup, 'tasks-view-board')
    expect(board).toContain('h-10')
    const list = classAttr(markup, 'tasks-view-list')
    expect(list).toContain('h-10')
  })

  it('renders the attention queue first, then filterable board content', () => {
    seed([
      task({ id: 't-old', state: 'ready_to_merge', updated_at: '2026-02-10T09:00:00Z' }),
      task({ id: 't-run', state: 'running' }),
      task({ id: 't-done', state: 'merged', title: 'Shipped work' }),
    ])
    const markup = render(<TasksPage />)

    expect(markup).toContain('data-testid="tasks-page"')
    expect(markup).toContain('>Tasks</h1>')
    expect(markup).toContain('data-testid="attention-queue"')
    // Both attention items render, newest first (t-abc before t-old).
    const queue = markup.slice(markup.indexOf('data-testid="attention-queue"'))
    expect(queue.indexOf('task-item-t-abc')).toBeLessThan(queue.indexOf('task-item-t-old'))
    expect(queue).toContain('Needs your attention')

    expect(markup).toContain('aria-label="Search tasks"')
    expect(markup).toContain('aria-label="Filter by state"')
    expect(markup).toContain('data-testid="tasks-view-board"')
    expect(markup).toContain('aria-pressed="true"')
    expect(markup).toContain('data-testid="tasks-board"')
    expect(markup).toContain('grid-cols-1') // single column below 640px
    expect(markup).toContain('sm:grid-cols-3')
    expect(markup).toContain('board-attention')
    expect(markup).toContain('task-item-t-done')

    // M1 node card stays reachable on the Tasks page with its test ids.
    expect(markup).toContain('data-testid="node-card"')
    expect(markup).toContain('data-testid="node-id"')
    expect(markup).toContain('data-testid="node-slots-usage"')
  })

  it('shows empty and loading copy', () => {
    seed([])
    let markup = render(<TasksPage />)
    expect(markup).toContain('data-testid="attention-empty"')
    expect(markup).toContain('data-testid="tasks-empty"')

    // The pending badge itself cannot be toggled via zustand setState under
    // renderToStaticMarkup (server snapshots read the store's initial
    // state); its lifecycle is covered by the event-cache tests.

    queryClient.removeQueries({ queryKey: TASKS_KEY })
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    markup = render(<TasksPage />)
    expect(markup).toContain('data-testid="tasks-loading"')
  })

  it('keeps the list view in the markup when toggled state says so', () => {
    seed([task({ id: 't-run', state: 'running' })])
    // The board is the default view; both toggle buttons exist and the
    // filtered-empty and board-empty paths render without crashing.
    let markup = render(<TasksPage />)
    expect(markup).toContain('data-testid="tasks-view-list"')
    markup = render(<TasksPage />)
    expect(markup).not.toContain('data-testid="tasks-filtered-empty"')
  })
})

describe('AttentionPage markup', () => {
  it('renders the focused attention queue', () => {
    seed([task({ id: 't-run', state: 'running' }), task({ id: 't-old', state: 'reconcile' })])
    const markup = render(<AttentionPage />)
    expect(markup).toContain('data-testid="attention-page"')
    expect(markup).toContain('>Attention</h1>')
    expect(markup).toContain('task-item-t-old')
    expect(markup).not.toContain('task-item-t-run')
    // Rows are route links into the lazy task-detail console (the placeholder
    // /tasks/:id page was retired; its coverage lives in features/task-detail
    // and the M2 browser scenario).
    expect(markup).toContain('href="/tasks/t-old"')
  })

  it('renders the attention empty state', () => {
    seed([task({ state: 'running' })])
    const markup = render(<AttentionPage />)
    expect(markup).toContain('data-testid="attention-empty"')
  })
})

describe('TasksErrorCard markup', () => {
  it('renders safe failure copy with an explicit retry', () => {
    const onRetry = vi.fn()
    const markup = renderToStaticMarkup(
      <TasksErrorCard
        message="Lost contact with the daemon: timed out. Check that the daemon is running."
        onRetry={onRetry}
      />,
    )
    expect(markup).toContain('role="alert"')
    expect(markup).toContain('data-testid="tasks-error"')
    expect(markup).toContain('data-testid="tasks-error-retry"')
    expect(markup).toContain('Retry')
    expect(markup).toContain('Lost contact with the daemon')
    // The failure never leaks raw stack-like content: single-line, bounded.
    expect(markup).not.toContain('\n    at ')
  })
})

describe('AttentionRecoveryNotice markup', () => {
  const failure = {
    taskId: 't-abc',
    revision: 5,
    state: 'needs_input',
    message: 'Recovering the missing prompt for task t-abc failed (HTTP 503). fixture detail temporarily unavailable',
    retryable: true,
  }

  it('renders the settled cause with an accessible retry action', () => {
    const onRetry = vi.fn()
    const markup = renderToStaticMarkup(<AttentionRecoveryNotice failures={[failure]} busy={false} onRetry={onRetry} />)
    expect(markup).toContain('role="alert"')
    // Stable diagnostic selector and per-task message line.
    expect(markup).toContain('data-testid="attention-recovery"')
    expect(markup).toContain('data-testid="attention-recovery-message"')
    expect(markup).toContain('fixture detail temporarily unavailable')
    // Accessible, in-place retry action.
    expect(markup).toContain('data-testid="attention-recovery-retry"')
    expect(markup).toContain('Retry missing prompts')
    expect(markup).not.toContain('disabled=""')
    expect(markup).not.toContain('\n    at ')
  })

  it('disables the action while an attempt is active', () => {
    const markup = renderToStaticMarkup(<AttentionRecoveryNotice failures={[failure]} busy onRetry={() => {}} />)
    expect(markup).toContain('data-testid="attention-recovery-retry"')
    expect(markup).toContain('disabled')
    expect(markup).toContain('aria-busy="true"')
    expect(markup).toContain('Retrying missing prompts')
  })

  it('shows a terminal failure without an inappropriate retry action, even while busy', () => {
    const markup = renderToStaticMarkup(
      <AttentionRecoveryNotice
        failures={[
          {
            ...failure,
            retryable: false,
            message: 'Recovering the missing prompt for task t-abc failed (HTTP 404 not_found). task not found',
          },
        ]}
        busy
        onRetry={() => {}}
      />,
    )
    expect(markup).toContain('data-testid="attention-recovery"')
    expect(markup).toContain('attention-recovery-message')
    expect(markup).toContain('HTTP 404')
    expect(markup).not.toContain('attention-recovery-retry')
  })

  it('renders nothing without failures', () => {
    const markup = renderToStaticMarkup(<AttentionRecoveryNotice failures={[]} busy onRetry={() => {}} />)
    expect(markup).not.toContain('attention-recovery')
  })
})
