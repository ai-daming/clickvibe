import type { ConvView, Item, ProjectStatusView } from '../../api/types'
import { convTitle } from '../../lib/derive'
import { todoEntries, type TodoEntry } from '../todoModel'
import { parseGraphRef } from '../ops/dependencyGraphModel'
import type { RuntimeStatus, RuntimeTeam } from '../ops/runtimeModel'

// Issue #1084 / #1136: the workbench home is bound to the sidebar's
// currently selected project only. This module is the pure projection
// shared by the component and its tests — no fetches, no React.
// Every projection filters strictly on that project: an unknown or empty
// project yields empty rows, never a fallback to all projects.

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

/** Intake rows for the selected project only; empty scope yields none. */
export function sessionRows(convs: ConvView[], scope: string): WorkbenchSessionRow[] {
  return convs
    .filter((c) => c.project === scope)
    .map((c) => ({ conv: c, title: convTitle(c), project: c.project }))
}

/** Merge queue cards of the selected project; empty scope yields none. */
export function scopedQueueProjects(status: RuntimeStatus | null, scope: string): ProjectStatusView[] {
  if (!status || !scope) return []
  return status.projects.filter((p) => p.name === scope)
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

/** Drop dependency references owned by another project, keeping same-project
 *  references (and unparseable entries, so unknown dependency details stay
 *  explicit) with their original blocking/waiting field. */
function projectRefs(refs: string[] | undefined, project: string): string[] | undefined {
  if (!Array.isArray(refs)) return refs
  const kept = refs.filter((ref) => {
    const parsed = typeof ref === 'string' ? parseGraphRef(ref) : null
    return parsed === null || parsed.project === project
  })
  return kept.length === refs.length ? refs : kept
}

/** The workbench dependency boundary: every item and every dependency slot
 *  belongs to the sidebar's current project. Cross-project references never
 *  reach the shared dependency graph or the workbench detail panel; the
 *  shared graph's own off-scope rendering stays unchanged for its other
 *  entries. */
export function scopeWorkbenchItems(items: Item[], project: string): Item[] {
  if (!project) return []
  return items
    .filter((it) => it.project === project)
    .map((it) => {
      const blocked_by = projectRefs(it.blocked_by, project)
      const waiting_for = projectRefs(it.waiting_for, project)
      if (blocked_by === it.blocked_by && waiting_for === it.waiting_for) return it
      return { ...it, blocked_by, waiting_for }
    })
}

export function workbenchItemKey(item: Item): string {
  return `${item.project}#${item.issue.id}`
}
