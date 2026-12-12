import { MousePointerClick } from 'lucide-react'
import { lazy, Suspense } from 'react'
import { Navigate, Route, Routes } from 'react-router'
import { AppShell } from '@/components/app-shell'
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
