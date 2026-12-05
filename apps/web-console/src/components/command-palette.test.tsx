import { QueryCache, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it, vi } from 'vitest'
import { TASKS_KEY, type TaskRecord, type TasksCacheData } from '@/api/tasks'
import { CommandPalette, PaletteBody, resolvePaletteKey } from '@/components/command-palette'
import {
  searchTasks,
  TASK_SEARCH_RESULT_LIMIT,
  taskMatchesQuery,
  taskPaletteHref,
} from '@/features/cockpit/task-search'
import { type KeyEventLike } from '@/lib/keyboard'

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

function seed(client: QueryClient, tasks: TaskRecord[]): void {
  // No session token: useTasks sees skipToken and never fetches; the cache
  // data alone drives the render.
  const data: TasksCacheData = { tasks, cursor: '12', epoch: 0, snapshot: false, attentions: {} }
  client.setQueryData(TASKS_KEY, data)
}

function renderBody(client: QueryClient): string {
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={['/tasks']}>
        <PaletteBody inputRef={{ current: null }} onClose={() => {}} />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('CommandPalette trigger', () => {
  it('renders a desktop-only trigger with a shortcut hint at every desktop size', () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const markup = renderToStaticMarkup(
      <MemoryRouter>
        <CommandPalette />
      </MemoryRouter>,
    )
    expect(markup).toContain('data-testid="command-palette-trigger"')
    expect(markup).toContain('Search tasks (Command or Control plus K)')
    // Both chords, announced and visible: the kbd hint shows from sm (640px)
    // up — not only from md.
    expect(markup).toContain('aria-keyshortcuts="Control+K Meta+K"')
    expect(markup).toContain('Ctrl/⌘ K')
    // Desktop-only: hidden below sm, inline-flex from sm up.
    expect(markup).toContain('hidden')
    expect(markup).toContain('sm:inline-flex')
    // Closed palette: no dialog surface, no input, no results.
    expect(markup).not.toContain('data-testid="command-palette-input"')
    expect(markup).not.toContain('data-testid="command-palette-results"')
    // Mounting the shell alone never fetches.
    expect(fetchSpy).not.toHaveBeenCalled()
    fetchSpy.mockRestore()
  })
})

describe('PaletteBody states', () => {
  it('shows the loading state while the snapshot is missing', () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch')
    const markup = renderBody(new QueryClient())
    expect(markup).toContain('data-testid="command-palette-loading"')
    expect(markup).toContain('Loading tasks…')
    expect(fetchSpy).not.toHaveBeenCalled()
    fetchSpy.mockRestore()
  })

  it('renders results with listbox option semantics and visible focus', () => {
    const client = new QueryClient()
    seed(client, [
      task({ id: 't-abc' }),
      task({ id: 't-def', state: 'running', title: 'Runner work', branch: 'feature/270' }),
    ])
    const markup = renderBody(client)
    expect(markup).toContain('data-testid="command-palette-input"')
    expect(markup).toContain('role="combobox"')
    // A div role=listbox whose options ARE the links (no nested focusables).
    expect(markup).toContain('role="listbox"')
    expect(markup).toContain('role="option"')
    expect(markup).toContain('tabindex="-1"')
    expect(markup).toContain('href="/tasks/t-abc"')
    expect(markup).toContain('data-testid="command-result-t-abc"')
    expect(markup).toContain('href="/tasks/t-def"')
    // The active option is announced from the combobox input.
    const active = /aria-activedescendant="([^"]+)"/.exec(markup)?.[1]
    expect(active).toBeTruthy()
    expect(markup).toContain(`id="${active}"`)
    // Visible focus affordances on input and result links.
    expect(markup).toContain('focus-visible:ring-inset')
    expect(markup).toContain('data-testid="command-palette-hint"')
    expect(markup).not.toContain('data-testid="command-palette-empty"')
    expect(markup).not.toContain('data-testid="command-palette-loading"')
  })

  it('renders the redacted query failure without any retry affordance', () => {
    // Shaped like the ApiFailure the query layer produces (redacted fields),
    // carried on an Error as TanStack Query stores it.
    const failure = Object.assign(new Error('daemon snapshot write failed'), {
      kind: 'server' as const,
      status: 500,
      code: 'internal',
      message: 'daemon snapshot write failed',
    })
    const cache = new QueryCache()
    const client = new QueryClient({ queryCache: cache })
    const query = cache.build(client, { queryKey: TASKS_KEY })
    query.setState({ data: undefined, error: failure, status: 'error', fetchStatus: 'idle' })
    const markup = renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/tasks']}>
          <PaletteBody inputRef={{ current: null }} onClose={() => {}} />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(markup).toContain('data-testid="command-palette-error"')
    expect(markup).toContain('data-testid="command-palette-error-message"')
    // Existing redacted, actionable copy; no retry action is offered.
    expect(markup).toContain('Lost contact with the daemon')
    expect(markup).toContain('Check the daemon if the problem persists.')
    expect(markup).not.toContain('Retry')
    expect(markup).not.toContain('refetch')
  })

  it('renders the empty state for a node without tasks', () => {
    const client = new QueryClient()
    seed(client, [])
    const markup = renderBody(client)
    expect(markup).toContain('data-testid="command-palette-empty"')
    expect(markup).toContain('No tasks yet')
  })
})

describe('resolvePaletteKey (arrows/Enter decision)', () => {
  const results = [{ id: 'a' }, { id: 'b' }, { id: 'c' }]

  function key(overrides: Partial<KeyEventLike> = {}): KeyEventLike {
    return {
      key: 'ArrowDown',
      ctrlKey: false,
      metaKey: false,
      altKey: false,
      shiftKey: false,
      defaultPrevented: false,
      target: null,
      ...overrides,
    }
  }

  it('moves with wrap-around via ArrowDown/ArrowUp', () => {
    expect(resolvePaletteKey(key(), results, 0)).toEqual({ kind: 'move', nextIndex: 1 })
    expect(resolvePaletteKey(key(), results, 2)).toEqual({ kind: 'move', nextIndex: 0 })
    expect(resolvePaletteKey(key({ key: 'ArrowUp' }), results, 0)).toEqual({ kind: 'move', nextIndex: 2 })
    expect(resolvePaletteKey(key({ key: 'ArrowUp' }), results, -1)).toEqual({ kind: 'move', nextIndex: 2 })
  })

  it('opens only a safe active result on Enter', () => {
    expect(resolvePaletteKey(key({ key: 'Enter' }), results, 1)).toEqual({ kind: 'open', taskId: 'b' })
    // No active selection, or an unsafe id: Enter is not consumed.
    expect(resolvePaletteKey(key({ key: 'Enter' }), results, -1)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ key: 'Enter' }), [{ id: 'a/b' }], 0)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ key: 'Enter' }), [], 0)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ key: 'Enter' }), [], -1)).toEqual({ kind: 'none' })
  })

  it('ignores modified chords, IME and consumed events', () => {
    for (const mod of [{ ctrlKey: true }, { metaKey: true }, { altKey: true }, { shiftKey: true }]) {
      expect(resolvePaletteKey(key({ ...mod }), results, 0)).toEqual({ kind: 'none' })
      expect(resolvePaletteKey(key({ key: 'Enter', ...mod }), results, 0)).toEqual({ kind: 'none' })
    }
    expect(resolvePaletteKey(key({ isComposing: true }), results, 0)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ keyCode: 229 }), results, 0)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ defaultPrevented: true }), results, 0)).toEqual({ kind: 'none' })
  })

  it('ignores unrelated keys', () => {
    expect(resolvePaletteKey(key({ key: 'j' }), results, 0)).toEqual({ kind: 'none' })
    expect(resolvePaletteKey(key({ key: 'Escape' }), results, 0)).toEqual({ kind: 'none' })
  })
})

describe('taskMatchesQuery / searchTasks', () => {
  const tasks = [
    task({
      id: 't-abc',
      title: 'Task cockpit',
      repo: 'ai-daming/clickvibe',
      branch: 'feature/269',
      issue_key: 'ai-daming/clickvibe#269',
    }),
    task({
      id: 't-def',
      title: 'Runner drain',
      repo: 'ai-daming/other',
      branch: 'fix/drain',
      issue_key: 'ai-daming/other#12',
    }),
  ]

  it('matches title, repo, issue key, id and branch case-insensitively', () => {
    expect(taskMatchesQuery(tasks[0]!, 'COCKPIT')).toBe(true)
    expect(taskMatchesQuery(tasks[1]!, 'other')).toBe(true)
    expect(taskMatchesQuery(tasks[0]!, '#269')).toBe(true)
    expect(taskMatchesQuery(tasks[1]!, 't-def')).toBe(true)
    expect(taskMatchesQuery(tasks[1]!, 'fix/drain')).toBe(true)
    expect(taskMatchesQuery(tasks[0]!, 'runner')).toBe(false)
  })

  it('treats whitespace-only queries as match-all and trims needles', () => {
    expect(searchTasks(tasks, '   ')).toHaveLength(2)
    expect(searchTasks(tasks, '  cockpit  ')).toEqual([tasks[0]])
  })

  it('returns a fresh array and never the input reference', () => {
    const result = searchTasks(tasks, '')
    expect(result).not.toBe(tasks)
    expect(result).toEqual(tasks)
  })

  it('caps rendered results through TASK_SEARCH_RESULT_LIMIT', () => {
    const many = Array.from({ length: TASK_SEARCH_RESULT_LIMIT + 10 }, (_, index) => task({ id: `t-${index}` }))
    const matches = searchTasks(many, 't-')
    expect(matches.length).toBe(TASK_SEARCH_RESULT_LIMIT + 10)
    expect(matches.slice(0, TASK_SEARCH_RESULT_LIMIT)).toHaveLength(TASK_SEARCH_RESULT_LIMIT)
  })
})

describe('taskPaletteHref', () => {
  it('links plain opaque ids', () => {
    expect(taskPaletteHref('3f2a9')).toBe('/tasks/3f2a9')
    expect(taskPaletteHref('Task_1-abc')).toBe('/tasks/Task_1-abc')
  })

  it('rejects ids that could form dot segments, extra segments or escapes', () => {
    expect(taskPaletteHref('..')).toBeNull()
    expect(taskPaletteHref('.')).toBeNull()
    expect(taskPaletteHref('.hidden')).toBeNull()
    expect(taskPaletteHref('a/b')).toBeNull()
    expect(taskPaletteHref('/etc')).toBeNull()
    expect(taskPaletteHref('a%2Fb')).toBeNull()
    expect(taskPaletteHref('a b')).toBeNull()
    expect(taskPaletteHref('')).toBeNull()
    expect(taskPaletteHref(`a`.repeat(129))).toBeNull()
  })
})
