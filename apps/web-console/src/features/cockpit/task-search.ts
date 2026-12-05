import { type TaskRecord } from '@/api/tasks'

/**
 * Shared cockpit task search: one substring matcher over the fields the
 * console exposes — title, repo, issue key, task id and branch — used by
 * both the Tasks page filter and the command palette.
 */
export function taskMatchesQuery(task: TaskRecord, rawQuery: string): boolean {
  const needle = rawQuery.trim().toLowerCase()
  if (needle === '') return true
  const haystack = `${task.title} ${task.repo} ${task.issue_key} ${task.id} ${task.branch}`.toLowerCase()
  return haystack.includes(needle)
}

/**
 * Filter a task list; an empty (or whitespace-only) query returns every
 * task. Returns a new array so callers can slice freely.
 */
export function searchTasks(tasks: readonly TaskRecord[], rawQuery: string): TaskRecord[] {
  const needle = rawQuery.trim().toLowerCase()
  if (needle === '') return [...tasks]
  return tasks.filter((task) => taskMatchesQuery(task, needle))
}

/**
 * Safe `/tasks/:id` route for opaque task ids, or null when the id cannot
 * be linked without escaping React Router's path handling.
 *
 * Task ids are daemon-assigned opaque strings. React Router decodes percent
 * escapes inside a matched param (`%2F` becomes `/`), while browsers and
 * servers fold literal `.`/`..` segments. Linking an id is therefore safe
 * only when the id itself needs no encoding and cannot form extra or dot
 * segments: no `/`, no `%`, no leading dot, plain URL-safe characters.
 */
/** Upper bound of palette result rows rendered at once. */
export const TASK_SEARCH_RESULT_LIMIT = 50

const SAFE_TASK_ID = /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/

export function taskPaletteHref(taskId: string): string | null {
  return SAFE_TASK_ID.test(taskId) ? `/tasks/${taskId}` : null
}
