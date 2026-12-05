import { ArrowLeft } from 'lucide-react'
import { Link, useParams } from 'react-router'
import { TaskStateBadge } from '@/features/cockpit/task-bits'
import { useTasks } from '@/features/cockpit/use-tasks'

/**
 * Minimal `/tasks/:id` target: cards link here, the page offers the return
 * link (and the cached title/state). The full task console arrives in a
 * later milestone; no task-detail request is issued.
 */
export function TaskDetailPage() {
  const { id = '' } = useParams()
  const tasks = useTasks().data?.tasks ?? []
  const task = tasks.find((item) => item.id === id)

  return (
    <div className="mx-auto w-full max-w-3xl p-4 sm:p-6" data-testid="task-detail-page">
      <Link
        to="/tasks"
        data-testid="task-back-link"
        className="inline-flex min-h-10 items-center gap-1.5 text-sm font-medium text-primary hover:underline"
      >
        <ArrowLeft aria-hidden className="size-4" />
        Back to tasks
      </Link>
      {task !== undefined ? (
        <div className="mt-4 min-w-0">
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <h1 className="min-w-0 flex-1 wrap-anywhere text-lg font-semibold" data-testid="task-detail-title">
              {task.title || task.issue_key}
            </h1>
            <TaskStateBadge state={task.state} />
          </div>
          <p className="mt-1 truncate text-xs text-muted-foreground">
            {task.repo} · #{task.issue_number}
          </p>
        </div>
      ) : (
        <p className="mt-4 text-sm text-muted-foreground" data-testid="task-detail-empty">
          The full task console arrives in a later milestone.
        </p>
      )}
    </div>
  )
}
