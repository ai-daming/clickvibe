import { useVirtualizer } from '@tanstack/react-virtual'
import { Suspense, useId, useLayoutEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import { normalizeLogLine } from '@/lib/log-normalizer'
import { LazyRunMarkdown, TraceRow } from './trace'
import { rawRunLogLine, useRunLog } from './use-run-log'

const views = ['Trace', 'NDJSON', 'Prompt'] as const
type View = (typeof views)[number]

interface RunLogPanelProps {
  taskId: string
  runId: number
  backend?: string | undefined
}

export function RunLogPanel(props: RunLogPanelProps) {
  return <RunLogView key={JSON.stringify([props.taskId, props.runId])} {...props} />
}

function RunLogView({ taskId, runId, backend }: RunLogPanelProps) {
  const [view, setView] = useState<View>('Trace')
  const [atEnd, setAtEnd] = useState(true)
  const scroll = useRef<HTMLDivElement>(null)
  const positioned = useRef(false)
  const scrollId = useId()
  const showPrompt = view === 'Prompt'
  const { count, pages, log, prompt, retry } = useRunLog(taskId, runId, showPrompt)
  const virtualizer = useVirtualizer({
    count: showPrompt ? 0 : count,
    getScrollElement: () => scroll.current,
    estimateSize: () => (view === 'NDJSON' ? 30 : 72),
    anchorTo: 'end',
    followOnAppend: true,
    scrollEndThreshold: 64,
    overscan: 8,
    onChange: (instance) => {
      if (instance.scrollRect?.height) setAtEnd(instance.isAtEnd())
    },
  })
  const viewportHeight = virtualizer.scrollRect?.height ?? 0

  useLayoutEffect(() => {
    if (!showPrompt && count > 0 && viewportHeight > 0 && !positioned.current) {
      positioned.current = true
      virtualizer.scrollToEnd()
    }
  }, [count, showPrompt, viewportHeight, virtualizer])

  function selectView(next: View) {
    if (next === view) return
    positioned.current = false
    if (scroll.current) scroll.current.scrollTop = 0
    virtualizer.measure()
    setAtEnd(true)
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
        {!showPrompt && count > 0 && !atEnd && (
          <Button type="button" variant="outline" size="sm" onClick={() => virtualizer.scrollToEnd()}>
            Jump to latest
          </Button>
        )}
      </div>
      {state.error && (
        <div className="flex shrink-0 flex-wrap items-center gap-2 border-b px-3 py-2">
          <p role="alert" className="text-sm text-destructive">
            {showPrompt ? 'Could not load the run prompt.' : 'Could not load the run log.'} {state.error}
          </p>
          <Button type="button" size="sm" variant="outline" onClick={() => retry(showPrompt ? 'prompt' : 'log')}>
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
              const raw = rawRunLogLine(pages, row.index)
              return (
                <div
                  key={`${view}-${row.key}`}
                  data-index={row.index}
                  data-testid="run-log-row"
                  ref={virtualizer.measureElement}
                  className="absolute top-0 left-0 w-full px-3"
                  style={{ transform: `translateY(${row.start}px)` }}
                >
                  {view === 'Trace' ? (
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
