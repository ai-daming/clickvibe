/**
 * Route adapter for `/tasks/:id` (loaded lazily by the router so the main
 * chunk never carries the detail feature).
 *
 * This is the only place the page's injected dependencies are bound to the
 * real app singletons:
 * - `RunLogPanel` — the virtualized trace/NDJSON/Prompt log panel,
 * - `LazyRunMarkdown` — the lazily code-split Streamdown renderer (used for
 *   the review report behind its own Suspense fallback),
 * - `subscribeToEvents` — the main session-scoped SSE subscription shared
 *   with the shell (the page matches frames by payload; log progress never
 *   triggers detail refreshes).
 */

import { Suspense } from 'react'
import { Navigate, useParams } from 'react-router'
import { subscribeToEvents } from '@/stream/use-event-stream'
import { RunLogPanel } from './run-log-panel'
import { TaskDetailPage } from './task-detail-page'
import { LazyRunMarkdown } from './trace'

function RouteMarkdown({ children }: { children: string }) {
  return (
    <Suspense fallback={<p role="status">Loading report…</p>}>
      <LazyRunMarkdown>{children}</LazyRunMarkdown>
    </Suspense>
  )
}

export default function TaskDetailRoute() {
  const { id } = useParams()
  if (typeof id !== 'string' || id === '') return <Navigate to="/tasks" replace />
  return (
    <TaskDetailPage taskId={id} LogPanel={RunLogPanel} Markdown={RouteMarkdown} subscribeToEvents={subscribeToEvents} />
  )
}
