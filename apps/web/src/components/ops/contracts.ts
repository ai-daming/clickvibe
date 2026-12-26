// Shared contracts for the operations & observation area (issue #628).
// Every subview — implemented now or in a downstream wave — receives the
// same props shape, so the shell stays the single owner of the shared
// project filter and of the workspace jump contract. Issue #646 adds the
// cross-entry locate contract: the logs / usage / collab entries navigate
// each other through `OpsLocateTarget` (see ./locate.ts for the model).

import type { LogLocate, UsageLocate } from './locate'
import type { RuntimeStatus } from './runtimeModel'

export const RUNTIME_SUBVIEWS = [
  { id: 'runtime', label: '系统总览' },
  { id: 'runner-team', label: 'Runner 与 Team' },
  { id: 'project-runtime', label: '项目运行状态' },
  { id: 'channels', label: '渠道健康' },
  { id: 'audit', label: '审计留证' },
] as const

export type RuntimeSubview = (typeof RUNTIME_SUBVIEWS)[number]
export type OpsSubview = 'overview' | RuntimeSubview['id'] | 'posts' | 'logs' | 'storage' | 'usage'

export const OPS_SUBVIEWS: { id: OpsSubview; label: string }[] = [
  { id: 'overview', label: '工单总览' },
  ...RUNTIME_SUBVIEWS,
  { id: 'posts', label: 'Agent 留言板' },
  { id: 'logs', label: '原始日志' },
  { id: 'storage', label: '存储与回收' },
  { id: 'usage', label: '模型用量' },
]

export interface BoardScope {
  view: 'posts' | 'members'
  member: string
  keyword: string
  pinnedOnly?: boolean
}

export const DEFAULT_BOARD_SCOPE: BoardScope = { view: 'posts', member: '', keyword: '', pinnedOnly: false }

/**
 * The workspace jump target: open the conversation / development dialog of
 * one project+issue. `issue` is the plain Issue ID string (for example
 * "628"), not a URL. `nonce` lets the requester re-fire the same target —
 * App keys its effect on the nonce, not on the identity. `restoreConfig`
 * is set only when the focus is a history return onto the very entry the
 * rules page was opened from (#946/#847 F1): the workspace then restores
 * the rules page on that entry's address instead of the desk.
 */
export interface FocusIssue {
  project: string
  issue: string
  nonce: number
  restoreConfig?: { project: string; issue: string }
}

/**
 * A cross-entry navigation request (issue #646). `logs` re-filters the
 * reusable log list; `usage` jumps to the usage view; `collab` opens the
 * single-issue collaboration replay (delegates to `onOpenIssue`). The
 * shell resolves targets — views never import each other, so entries
 * cannot grow mutually overlapping lists.
 */
export type OpsLocateTarget =
  | { view: 'logs'; locate: LogLocate }
  | { view: 'usage'; locate: UsageLocate }
  | { view: 'collab'; project: string; issue: string }

/**
 * Props every ops subview receives from the shell. `project` is the shared
 * filter ('' = all projects); `onOpenIssue` jumps to the requirement
 * workspace for one project+issue, including when no related session
 * exists yet (the workspace then lands on the starter page).
 * `onLocate` / `initialLocate` carry the #646 cross-entry navigation;
 * subviews that do not participate simply ignore them.
 *
 * `initialCollab` is shell→logs only: when the shell resolves a `collab`
 * locate target it lands on the logs subview and hands the replay
 * (project+issue, closed issues included) to OpsLogs, which opens its
 * inline CollabView. It is consumed once at mount; the shell remounts
 * the view for a new target.
 */
export interface OpsViewProps {
  lockedProject?: boolean
  projects: string[]
  project: string
  onProjectChange: (project: string) => void
  onOpenIssue: (project: string, issue: string) => void
  /** Fire a cross-entry locate (optional until a view wires it). */
  onLocate?: (target: OpsLocateTarget) => void
  /** Incoming locate for this subview; the shell keys remounts on it. */
  initialLocate?: LogLocate | UsageLocate | null
  /** Shell→logs only: open the inline replay for this project+issue. */
  initialCollab?: { project: string; issue: string } | null
}

/** Runtime pages share the full snapshot. The system project filter is
 * separate from the project and issue passed to the workspace jump.
 */
export interface RuntimeViewProps extends Pick<OpsViewProps, 'project' | 'onOpenIssue' | 'onLocate'> {
  status: RuntimeStatus
}
