import type { ConvView, Item, ProjectStatusView } from '../../api/types'
import { convTitle } from '../../lib/derive'
import { todoEntries, type TodoEntry } from '../todoModel'
import type { RuntimeStatus, RuntimeTeam } from '../ops/runtimeModel'

// Issue #1084: the workbench home aggregates「全部项目 / 单项目」scope,
// the 待我处理 action strip, the 工单与依赖 views and the Intake
// multi-session navigation. This module is the pure projection shared by
// the component and its tests — no fetches, no React.

/** '' is the 全部项目 scope; a project name narrows to that project. */
export function scopedProjects(projects: string[], scope: string): string[] {
  return scope ? projects.filter((p) => p === scope) : [...projects]
}

export const WORKBENCH_STRIP_LIMIT = 4

/** The 待我处理 strip: bounded rows plus the honest total. */
export function pendingStrip(items: Item[]): { entries: TodoEntry[]; total: number } {
  const entries = todoEntries(items)
  return { entries: entries.slice(0, WORKBENCH_STRIP_LIMIT), total: entries.length }
}

export interface WorkbenchSessionRow {
  conv: ConvView
  title: string
  project: string
}

/** Intake multi-session rows for the current scope, newest first as returned. */
export function sessionRows(convs: ConvView[], scope: string): WorkbenchSessionRow[] {
  return convs
    .filter((c) => !scope || c.project === scope)
    .map((c) => ({ conv: c, title: convTitle(c), project: c.project }))
}

/** Merge queue projects for the scope; null/failed reads render no cards. */
export function scopedQueueProjects(status: RuntimeStatus | null, scope: string): ProjectStatusView[] {
  if (!status) return []
  return scope ? status.projects.filter((p) => p.name === scope) : status.projects
}

export function teamQueueCount(status: RuntimeStatus | null, project: string): number {
  return status?.teams.filter((tm) => tm.project === project).length ?? 0
}

/** Live member activity lines (#1068) of one issue's active team. */
export function teamActivityLines(status: RuntimeStatus | null, project: string, issue: string): string[] {
  const team = status?.teams.find((tm) => tm.project === project && tm.issue === issue)
  const members = snapshotMembers(team)
  return members
    .slice(0, 8)
    .map((m) => [m.role, m.activity || m.state].filter((part) => typeof part === 'string' && part.trim()).join('：'))
    .filter(Boolean)
}

/** The snapshot is server-facts only: a malformed one yields no members. */
function snapshotMembers(team: RuntimeTeam | undefined): { role: string; state: string; activity?: string }[] {
  const snap = team?.snapshot
  if (!snap || typeof snap !== 'object' || !Array.isArray((snap as { members?: unknown }).members)) return []
  return ((snap as { members: unknown }).members as { role?: unknown; state?: unknown; activity?: unknown }[]).filter(
    (m) => m && typeof m === 'object' && typeof m.role === 'string' && typeof m.state === 'string',
  ) as { role: string; state: string; activity?: string }[]
}

/** The dependency titles a row waits on, from the open list's blocked_by. */
export function upstreamKeys(item: Item): string[] {
  return (item.blocked_by ?? []).filter((key) => typeof key === 'string' && key.trim())
}

export function workbenchItemKey(item: Item): string {
  return `${item.project}#${item.issue.id}`
}
