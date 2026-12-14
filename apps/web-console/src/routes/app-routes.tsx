import { MousePointerClick } from 'lucide-react'
import { lazy, Suspense } from 'react'
import { Navigate, Route, Routes } from 'react-router'
import { AppShell } from '@/components/app-shell'
import { BoardActivityView } from '@/features/board/board-activity-view'
import { BoardAgentView } from '@/features/board/board-agent'
import { BoardAgentDirectory } from '@/features/board/board-agent-directory'
import { BoardPairView } from '@/features/board/board-agent-pair'
import { BoardPage, BoardReservedView } from '@/features/board/board-page'
import { BoardPostsView } from '@/features/board/board-post'
import { BoardPostDetail } from '@/features/board/board-post-detail'
import { BoardReadDetail } from '@/features/board/board-read-detail'
import { AttentionPage, TasksPage } from '@/features/cockpit'
import { WorkerRecommendations } from '@/features/cockpit/worker-recommendations'
import { IntakePage } from '@/features/intake/intake-page'
import { MaintenancePage } from '@/features/maintenance/maintenance-page'
import { SettingsPage } from '@/features/settings/settings-page'
import { StatsPage } from '@/features/stats/stats-page'

/** The detail feature is code-split away from the main shell chunk. */
const TaskDetailRoute = lazy(() => import('@/features/task-detail/task-detail-route'))

function NotFound() {
  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6">
      <div className="flex items-center gap-2">
        <MousePointerClick aria-hidden className="size-5 text-primary" />
        <h1 className="text-lg font-semibold">Page not found</h1>
      </div>
      <p className="mt-2 text-sm text-muted-foreground">
        This console section does not exist. Use the navigation to pick a section.
      </p>
    </div>
  )
}

/**
 * Direct routes render without a server round-trip: the daemon's static
 * handler falls back to index.html for extension-less paths, and this router
 * maps the location to the matching section.
 */
export function AppRoutes() {
  return (
    <Routes>
      <Route element={<AppShell />}>
        <Route index element={<Navigate to="/tasks" replace />} />
        <Route path="tasks" element={<TasksPage />} />
        <Route
          path="tasks/:id"
          element={
            <Suspense
              fallback={
                <div role="status" className="grid h-full place-items-center p-4 text-sm text-muted-foreground">
                  Loading task…
                </div>
              }
            >
              <TaskDetailRoute />
            </Suspense>
          }
        />
        <Route path="intakes" element={<IntakePage />} />
        <Route path="intakes/:id" element={<IntakePage />} />
        {/**
         * Board (issue #484): URL-scoped read-only observation views. State
         * lives in the child path + search params (repo/agent/peer/q/sort/
         * cursor and per-list cursors), so native browser history restores
         * the exact prior view and paging. timeline/network mount the
         * integrated replay/network view (BoardActivityView) through the
         * BoardPage activityView seam; agents and pair mount its timeline
         * surface in their slots.
         */}
        <Route path="board" element={<BoardPage activityView={BoardActivityView} />}>
          <Route index element={<Navigate to="/board/agents" replace />} />
          <Route path="agents" element={<BoardAgentView />} />
          <Route path="pair" element={<BoardPairView />} />
          <Route path="directory" element={<BoardAgentDirectory />} />
          <Route path="posts" element={<BoardPostsView />} />
          <Route path="posts/:id" element={<BoardPostDetail />} />
          <Route path="reads/:id" element={<BoardReadDetail />} />
          <Route path="timeline" element={<BoardReservedView kind="timeline" />} />
          <Route path="network" element={<BoardReservedView kind="network" />} />
        </Route>
        <Route path="attention" element={<AttentionPage />} />
        <Route path="worker-recommendations" element={<WorkerRecommendations />} />
        <Route path="maintenance" element={<MaintenancePage />} />
        <Route path="settings" element={<SettingsPage />} />
        <Route path="stats" element={<StatsPage />} />
        <Route path="*" element={<NotFound />} />
      </Route>
    </Routes>
  )
}
