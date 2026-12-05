import { Dialog } from '@base-ui/react/dialog'
import { Search } from 'lucide-react'
import { type KeyboardEvent as ReactKeyboardEvent, useEffect, useId, useMemo, useRef, useState } from 'react'
import { Link, useNavigate } from 'react-router'
import { failureMessage, TaskStateBadge } from '@/features/cockpit/task-bits'
import { searchTasks, TASK_SEARCH_RESULT_LIMIT, taskPaletteHref } from '@/features/cockpit/task-search'
import { useTasks } from '@/features/cockpit/use-tasks'
import { type ElementProbe, isPaletteChord, type KeyEventLike } from '@/lib/keyboard'
import { cn } from '@/lib/utils'

/** The palette is a desktop surface; the shell is desktop from `sm` up. */
const DESKTOP_MEDIA_QUERY = '(min-width: 640px)'

/** What the palette does with a key on the search input. */
export type PaletteKeyDecision =
  | { kind: 'none' }
  | { kind: 'move'; nextIndex: number }
  | { kind: 'open'; taskId: string }

/**
 * Arrow/Enter decision for the palette input, extracted pure for unit
 * coverage. Guard order: already-consumed events, IME composition
 * (arrows/Enter belong to the input method), and modified chords
 * (Ctrl/⌘/Alt/Shift+Arrow or +Enter) are all left untouched. Arrows move
 * with wrap-around; Enter opens only when a SAFE active result exists —
 * otherwise (no selection, unsafe id) the key is not consumed.
 */
export function resolvePaletteKey(
  event: KeyEventLike,
  results: ReadonlyArray<{ id: string }>,
  activeIndex: number,
): PaletteKeyDecision {
  if (event.defaultPrevented) return { kind: 'none' }
  if (event.isComposing === true || event.keyCode === 229) return { kind: 'none' }
  if (event.ctrlKey || event.metaKey || event.altKey || event.shiftKey) return { kind: 'none' }
  if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
    if (results.length === 0) return { kind: 'none' }
    const start = activeIndex < 0 ? 0 : activeIndex
    const delta = event.key === 'ArrowDown' ? 1 : -1
    return { kind: 'move', nextIndex: (start + delta + results.length) % results.length }
  }
  if (event.key === 'Enter') {
    const target = activeIndex >= 0 && activeIndex < results.length ? results[activeIndex] : undefined
    if (target === undefined || taskPaletteHref(target.id) === null) return { kind: 'none' }
    return { kind: 'open', taskId: target.id }
  }
  return { kind: 'none' }
}

function currentWindow(): Window | undefined {
  return typeof window === 'undefined' ? undefined : window
}

/** Another modal surface is already up (confirm dialog, menu): stay out. */
function hasForeignDialog(doc: Document): boolean {
  try {
    return doc.querySelector('[role="dialog"]:not([data-command-palette]), [role="alertdialog"], dialog[open]') !== null
  } catch {
    return false
  }
}

/**
 * Global task search palette (signed-in, desktop only).
 *
 * - Mounts the window key listener but NO queries: the tasks observer and
 *   its potential fetch exist only while the dialog is actually open, so
 *   unrelated pages never trigger a request by mounting the shell. While
 *   open it reuses the shared `useTasks` query, whose 15s `staleTime`
 *   already suppresses redundant fetches for fresh cache content.
 * - The explicit Cmd/Ctrl+K chord toggles the palette from any target,
 *   including editable ones; Escape closes via the Base UI dialog, which
 *   also owns focus trapping and focus restoration.
 * - Arrow navigation moves the active row (wrap-around), Enter opens it,
 *   and the active row is scrolled into view when the list overflows.
 */
export function CommandPalette() {
  const [open, setOpen] = useState(false)
  const [desktop, setDesktop] = useState(false)
  const inputRef = useRef<HTMLInputElement>(null)

  // Track the desktop media query so the chord and the trigger follow the
  // same breakpoint as the shell layout.
  useEffect(() => {
    const win = currentWindow()
    if (!win || typeof win.matchMedia !== 'function') return
    let media: MediaQueryList
    try {
      media = win.matchMedia(DESKTOP_MEDIA_QUERY)
    } catch {
      return
    }
    const onChange = (event: MediaQueryListEvent) => setDesktop(event.matches)
    setDesktop(media.matches)
    media.addEventListener('change', onChange)
    return () => media.removeEventListener('change', onChange)
  }, [])

  useEffect(() => {
    if (!desktop) {
      setOpen(false)
      return
    }
    const win = currentWindow()
    if (!win) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (!isPaletteChord(event)) return
      if (hasForeignDialog(win.document)) return
      event.preventDefault()
      setOpen((value) => !value)
    }
    win.addEventListener('keydown', onKeyDown)
    return () => win.removeEventListener('keydown', onKeyDown)
  }, [desktop])

  return (
    <Dialog.Root open={open} onOpenChange={setOpen}>
      <Dialog.Trigger
        data-testid="command-palette-trigger"
        aria-label="Search tasks (Command or Control plus K)"
        aria-keyshortcuts="Control+K Meta+K"
        className="hidden h-9 min-w-0 items-center gap-2 rounded-lg border border-input bg-transparent px-2.5 text-sm text-muted-foreground transition-colors outline-none hover:bg-muted/60 hover:text-foreground focus-visible:border-ring focus-visible:ring-ring/50 focus-visible:ring-3 sm:inline-flex md:w-56"
      >
        <Search aria-hidden className="size-4 shrink-0" />
        <span className="hidden md:inline">Search tasks…</span>
        <kbd
          aria-hidden
          className="ml-auto hidden shrink-0 rounded border bg-muted px-1.5 py-px font-mono text-[10px] text-muted-foreground sm:inline"
        >
          Ctrl/⌘ K
        </kbd>
      </Dialog.Trigger>
      <Dialog.Portal>
        <Dialog.Backdrop className="fixed inset-0 z-40 bg-black/50" />
        <Dialog.Popup
          data-testid="command-palette"
          data-command-palette="true"
          initialFocus={inputRef}
          className="fixed left-1/2 top-[10%] z-50 flex max-h-[min(26rem,80vh)] w-[calc(100%-2rem)] max-w-lg -translate-x-1/2 flex-col overflow-hidden rounded-xl border bg-popover text-popover-foreground shadow-xl"
        >
          <Dialog.Title className="sr-only">Search tasks</Dialog.Title>
          <Dialog.Description className="sr-only">
            Find a task by title, repository, issue, branch or id and jump to its page.
          </Dialog.Description>
          {/* Mounted only while the dialog is open: the shared tasks query
              observer (and any fetch it may start) exists solely then. */}
          {open && <PaletteBody inputRef={inputRef} onClose={() => setOpen(false)} />}
        </Dialog.Popup>
      </Dialog.Portal>
    </Dialog.Root>
  )
}

interface PaletteBodyProps {
  inputRef: React.RefObject<HTMLInputElement | null>
  onClose(): void
}

/** Query + results surface; rendered only while the palette is open. */
export function PaletteBody({ inputRef, onClose }: PaletteBodyProps) {
  const query = useTasks()
  const navigate = useNavigate()
  const listId = useId()
  const listRef = useRef<HTMLDivElement>(null)
  const [rawQuery, setRawQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(0)

  const tasks = useMemo(() => query.data?.tasks ?? [], [query.data])
  const matches = useMemo(() => searchTasks(tasks, rawQuery), [tasks, rawQuery])
  const results = useMemo(() => matches.slice(0, TASK_SEARCH_RESULT_LIMIT), [matches])
  const overflow = matches.length - results.length

  // Keep the active row valid as the query and the underlying snapshot change.
  useEffect(() => {
    setActiveIndex((index) => (results.length === 0 ? -1 : Math.min(Math.max(index, 0), results.length - 1)))
  }, [results])

  // Follow the keyboard selection so it never leaves the scroll viewport.
  useEffect(() => {
    if (activeIndex < 0) return
    const row = listRef.current?.children[activeIndex]
    if (row && typeof row.scrollIntoView === 'function') row.scrollIntoView({ block: 'nearest' })
  }, [activeIndex])

  const optionId = (index: number) => `${listId}-option-${index}`
  const hasResults = query.error === null && results.length > 0
  const activeId = hasResults && activeIndex >= 0 && activeIndex < results.length ? optionId(activeIndex) : undefined

  const openTask = (taskId: string) => {
    const href = taskPaletteHref(taskId)
    if (href === null) return
    onClose()
    navigate(href)
  }

  const onInputKeyDown = (event: ReactKeyboardEvent<HTMLInputElement>) => {
    if (!hasResults) return
    const native = event.nativeEvent
    const decision = resolvePaletteKey(
      {
        key: event.key,
        ctrlKey: event.ctrlKey,
        metaKey: event.metaKey,
        altKey: event.altKey,
        shiftKey: event.shiftKey,
        isComposing: native.isComposing,
        keyCode: native.keyCode,
        defaultPrevented: event.defaultPrevented,
        target: event.target as ElementProbe | null,
      },
      results,
      activeIndex,
    )
    if (decision.kind === 'none') return
    event.preventDefault()
    if (decision.kind === 'move') setActiveIndex(decision.nextIndex)
    else openTask(decision.taskId)
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex shrink-0 items-center gap-2 border-b px-3">
        <Search aria-hidden className="size-4 shrink-0 text-muted-foreground" />
        <input
          ref={inputRef}
          value={rawQuery}
          onChange={(event) => setRawQuery(event.target.value)}
          onKeyDown={onInputKeyDown}
          placeholder="Search title, repo, issue, branch, id…"
          aria-label="Search tasks"
          role="combobox"
          aria-expanded={hasResults}
          aria-autocomplete="list"
          aria-controls={hasResults ? listId : undefined}
          aria-activedescendant={activeId}
          autoComplete="off"
          spellCheck={false}
          data-testid="command-palette-input"
          className="h-12 min-w-0 flex-1 rounded-md bg-transparent text-sm outline-none placeholder:text-muted-foreground focus-visible:ring-2 focus-visible:ring-ring/60 focus-visible:ring-inset"
        />
      </div>

      {query.isPending && query.error === null ? (
        <p role="status" className="px-4 py-6 text-sm text-muted-foreground" data-testid="command-palette-loading">
          Loading tasks…
        </p>
      ) : query.error !== null ? (
        <div role="alert" data-testid="command-palette-error" className="min-w-0 px-4 py-6 text-sm">
          <p
            className="min-w-0 wrap-anywhere text-red-700 dark:text-red-400"
            data-testid="command-palette-error-message"
          >
            {failureMessage(query.error)}
          </p>
        </div>
      ) : results.length === 0 ? (
        <p role="status" className="px-4 py-6 text-sm text-muted-foreground" data-testid="command-palette-empty">
          {tasks.length === 0
            ? 'No tasks yet. Intake arrives through the Feishu bridge and GitHub issues.'
            : 'No tasks match the current search.'}
        </p>
      ) : (
        <div
          ref={listRef}
          id={listId}
          role="listbox"
          aria-label="Task results"
          data-testid="command-palette-results"
          className="min-h-0 flex-1 space-y-0.5 overflow-y-auto p-1.5"
        >
          {results.map((task, index) => {
            const active = index === activeIndex
            const href = taskPaletteHref(task.id)
            const row = (
              <>
                <div className="flex min-w-0 items-center gap-2">
                  <TaskStateBadge state={task.state} />
                  <span className="min-w-0 flex-1 truncate text-sm font-medium">{task.title || task.issue_key}</span>
                </div>
                <p className="mt-0.5 truncate text-xs text-muted-foreground">
                  {task.repo} · #{task.issue_number} · {task.branch || task.id}
                </p>
              </>
            )
            const optionProps = {
              id: optionId(index),
              role: 'option' as const,
              'aria-selected': active,
              'data-active': active ? ('true' as const) : undefined,
            }
            return href === null ? (
              // Opaque ids that cannot form a safe route stay visible
              // but unlinked — never a mangled or escaped URL.
              <div
                key={task.id}
                {...optionProps}
                aria-disabled="true"
                className={cn('min-w-0 rounded-lg', active && 'bg-accent text-accent-foreground')}
              >
                <span className="block px-3 py-2" title="This task id cannot be linked safely.">
                  {row}
                </span>
              </div>
            ) : (
              // The option IS the link (tabIndex -1): listbox semantics with
              // no nested focusable elements. Keyboard movement stays on the
              // input via aria-activedescendant; the active row highlights
              // here, and mouse/⌘-click navigation still works natively.
              <Link
                key={task.id}
                to={href}
                {...optionProps}
                tabIndex={-1}
                onClick={onClose}
                data-testid={`command-result-${task.id}`}
                className={cn(
                  'block min-w-0 rounded-lg px-3 py-2 outline-none focus-visible:ring-2 focus-visible:ring-ring/60 focus-visible:ring-inset',
                  active && 'bg-accent text-accent-foreground',
                )}
              >
                {row}
              </Link>
            )
          })}
        </div>
      )}

      {overflow > 0 && (
        <p
          className="shrink-0 border-t px-4 py-1.5 text-xs text-muted-foreground"
          data-testid="command-palette-overflow"
        >
          Showing the first {results.length} of {matches.length} matches — refine the search to narrow it down.
        </p>
      )}
      <p className="shrink-0 border-t px-3 py-2 text-xs text-muted-foreground" data-testid="command-palette-hint">
        <kbd className="font-mono">↑↓</kbd> navigate · <kbd className="font-mono">↵</kbd> open ·{' '}
        <kbd className="font-mono">esc</kbd> close
      </p>
    </div>
  )
}
