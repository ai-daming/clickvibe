import { useVirtualizer } from '@tanstack/react-virtual'
import { Suspense, useId, useLayoutEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import { normalizeLogLine } from '@/lib/log-normalizer'
import { windowEnd } from './run-log-window'
import { LazyRunMarkdown, TraceRow } from './trace'
import { useRunLog } from './use-run-log'

const views = ['Trace', 'NDJSON', 'Prompt'] as const
type View = (typeof views)[number]
const INLINE_LINE_BYTES = 64 * 1024

interface RunLogPanelProps {
  taskId: string
  runId: number
  backend?: string | undefined
  /** Seed: starting/running runs publish their first log page as live. */
  active?: boolean | undefined
}

export function RunLogPanel(props: RunLogPanelProps) {
  return <RunLogView key={JSON.stringify([props.taskId, props.runId])} {...props} />
}

function downloadLine(raw: string, line: number) {
  const url = URL.createObjectURL(new Blob([raw, '\n'], { type: 'application/x-ndjson' }))
  const link = document.createElement('a')
  link.href = url
  link.download = `run-log-line-${line}.ndjson`
  link.click()
  setTimeout(() => URL.revokeObjectURL(url), 0)
}

function RunLogView({ taskId, runId, backend, active = false }: RunLogPanelProps) {
  const [view, setView] = useState<View>('Trace')
  const scroll = useRef<HTMLDivElement>(null)
  const positioned = useRef<{ view: View; navigation: number; liveEnd?: number | undefined } | undefined>(undefined)
  const lastScrollTop = useRef(0)
  const scrollId = useId()
  const showPrompt = view === 'Prompt'
  const { window, mode, hasMore, behind, scanOffset, navigation, log, prompt, resource } = useRunLog(
    taskId,
    runId,
    showPrompt,
    active,
  )
  const count = window.lines.length
  const end = windowEnd(window)
  const virtualizer = useVirtualizer({
    count: showPrompt ? 0 : count,
    getScrollElement: () => scroll.current,
    getItemKey: (index) => window.start + index,
    estimateSize: () => (view === 'NDJSON' ? 30 : 72),
    anchorTo: 'end',
    followOnAppend: mode === 'live',
    scrollEndThreshold: 64,
    overscan: 8,
  })
  const viewportHeight = virtualizer.scrollRect?.height ?? 0

  useLayoutEffect(() => {
    if (showPrompt || count === 0 || viewportHeight === 0) return
    const previous = positioned.current
    const changedView = previous?.view !== view || previous.navigation !== navigation
    const liveEnd = mode === 'live' ? end : undefined
    positioned.current = { view, navigation, liveEnd }
    if (liveEnd !== undefined && (changedView || previous.liveEnd !== liveEnd)) {
      // A pending virtualizer measurement may emit intermediate scroll events.
      lastScrollTop.current = 0
      virtualizer.scrollToEnd()
    } else if (changedView) {
      virtualizer.scrollToOffset(0)
    }
  }, [count, end, mode, navigation, showPrompt, view, viewportHeight, virtualizer])

  function selectView(next: View) {
    if (next === view) return
    positioned.current = undefined
    virtualizer.measure()
    if (next === 'Prompt' && scroll.current) scroll.current.scrollTop = 0
    setView(next)
  }

  const state = showPrompt ? prompt : log

  return (
    <section aria-label="Run log" data-testid="run-log-panel" className="flex min-h-0 min-w-0 flex-1 flex-col">
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b px-3 py-2">
        <div role="group" aria-label="Run log view" className="flex gap-1">
          {views.map((name) => (
            <Button
              key={name}
              type="button"
              size="sm"
              variant={view === name ? 'secondary' : 'ghost'}
              aria-controls={scrollId}
              aria-pressed={view === name}
              onClick={() => selectView(name)}
            >
              {name}
            </Button>
          ))}
        </div>
        {!showPrompt && count > 0 && (
          <div role="group" aria-label="Run log navigation" className="flex flex-wrap items-center gap-1">
            <span data-testid="run-log-range" className="mr-1 text-xs text-muted-foreground">
              Lines {window.start + 1}–{end}
            </span>
            <Button
              type="button"
              variant="outline"
              size="sm"
              data-testid="run-log-older"
              disabled={window.start === 0 || log.loading}
              onClick={() => void resource?.older()}
            >
              Older
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              data-testid="run-log-newer"
              disabled={!hasMore || log.loading}
              onClick={() => void resource?.newer()}
            >
              Newer
            </Button>
            {mode === 'live' ? (
              <span data-testid="run-log-following" className="ml-1 text-xs text-muted-foreground">
                Following live
              </span>
            ) : (
              <Button
                type="button"
                variant="outline"
                size="sm"
                data-testid="run-log-live"
                disabled={log.loading}
                onClick={() => void resource?.live()}
              >
                Go to live
              </Button>
            )}
          </div>
        )}
      </div>
      {!showPrompt && (scanOffset !== undefined || behind) && (
        <div className="flex shrink-0 items-center gap-2 border-b px-3 py-1.5 text-sm text-muted-foreground">
          {scanOffset !== undefined ? (
            <>
              <span role="status" data-testid="run-log-scan-progress">
                Finding live tail… Read through line {scanOffset}.
              </span>
              <Button
                type="button"
                size="sm"
                variant="outline"
                data-testid="run-log-cancel"
                onClick={() => resource?.cancel()}
              >
                Cancel
              </Button>
            </>
          ) : (
            <span data-testid="run-log-behind">New log entries may be available.</span>
          )}
        </div>
      )}
      {state.error && (
        <div className="flex shrink-0 flex-wrap items-center gap-2 border-b px-3 py-2">
          <p role="alert" className="text-sm text-destructive">
            {showPrompt ? 'Could not load the run prompt.' : 'Could not load the run log.'} {state.error}
          </p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => {
              if (showPrompt) void resource?.loadPrompt(true)
              else void resource?.retry()
            }}
          >
            Retry
          </Button>
        </div>
      )}
      <div
        id={scrollId}
        role="region"
        aria-label={`Run log ${view}`}
        // biome-ignore lint/a11y/noNoninteractiveTabindex: The scroll region must accept keyboard scrolling.
        tabIndex={0}
        ref={scroll}
        data-testid="run-log-scroll"
        onScroll={({ currentTarget }) => {
          const { scrollTop, scrollHeight, clientHeight } = currentTarget
          const movingAway = scrollTop < lastScrollTop.current
          lastScrollTop.current = scrollTop
          // Repositioning toward the tail can emit events before measurements
          // settle. Park only when the viewport moves back into older rows.
          if (!showPrompt && mode === 'live' && movingAway && scrollHeight - clientHeight - scrollTop > 64) {
            resource?.park()
          }
        }}
        className="min-h-0 min-w-0 flex-1 overflow-auto [overflow-anchor:none]"
      >
        {showPrompt ? (
          <div className="px-4 py-3" data-testid="run-log-prompt">
            {prompt.loading && <p role="status">Loading prompt…</p>}
            {!prompt.loading && !prompt.error && prompt.value === '' && <p>The run prompt is empty.</p>}
            {prompt.value && (
              <Suspense fallback={<pre className="whitespace-pre-wrap wrap-anywhere">{prompt.value}</pre>}>
                <LazyRunMarkdown>{prompt.value}</LazyRunMarkdown>
              </Suspense>
            )}
          </div>
        ) : count === 0 ? (
          <div className="px-4 py-3 text-muted-foreground">
            {log.loading ? <p role="status">Loading log…</p> : !log.error && <p>Waiting for log entries.</p>}
          </div>
        ) : (
          <div className="relative w-full" style={{ height: virtualizer.getTotalSize() }} data-testid="run-log-rows">
            {virtualizer.getVirtualItems().map((row) => {
              const { raw, bytes } = window.lines[row.index]!
              const offset = window.start + row.index
              return (
                <div
                  key={`${view}-${row.key}`}
                  data-index={row.index}
                  data-line-offset={offset}
                  data-testid="run-log-row"
                  ref={virtualizer.measureElement}
                  className="absolute top-0 left-0 w-full px-3"
                  style={{ transform: `translateY(${row.start}px)` }}
                >
                  {bytes > INLINE_LINE_BYTES ? (
                    <div className="border-b py-1">
                      <Button type="button" size="sm" variant="outline" onClick={() => downloadLine(raw, offset + 1)}>
                        Download full NDJSON line {offset + 1}
                      </Button>
                      <pre className="mt-1 line-clamp-3 font-mono text-xs whitespace-pre-wrap wrap-anywhere">
                        {raw.slice(0, 1024)}…
                      </pre>
                    </div>
                  ) : view === 'Trace' ? (
                    <TraceRow entry={normalizeLogLine(raw, backend)} />
                  ) : (
                    <pre className="border-b py-1 font-mono text-xs whitespace-pre-wrap wrap-anywhere">{raw}</pre>
                  )}
                </div>
              )
            })}
          </div>
        )}
      </div>
    </section>
  )
}
