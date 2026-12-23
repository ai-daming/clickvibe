// Shared contracts for the operations & observation area (issue #628).
// Every subview — implemented now or in a downstream wave — receives the
// same props shape, so the shell stays the single owner of the shared
// project filter and of the workspace jump contract.

/** The five ops subviews in their canonical order. */
export type OpsSubview = 'overview' | 'runtime' | 'posts' | 'logs' | 'storage'

export const OPS_SUBVIEWS: { id: OpsSubview; label: string }[] = [
  { id: 'overview', label: '工单总览' },
  { id: 'runtime', label: '运行态' },
  { id: 'posts', label: '留言板' },
  { id: 'logs', label: '原始日志' },
  { id: 'storage', label: '存储与回收' },
]

/**
 * The workspace jump target: open the conversation / development dialog of
 * one project+issue. `issue` is the plain Issue ID string (for example
 * "628"), not a URL. `nonce` lets the requester re-fire the same target —
 * App keys its effect on the nonce, not on the identity.
 */
export interface FocusIssue {
  project: string
  issue: string
  nonce: number
}

/**
 * Props every ops subview receives from the shell. `project` is the shared
 * filter ('' = all projects); `onOpenIssue` jumps to the requirement
 * workspace for one project+issue, including when no related session
 * exists yet (the workspace then lands on the starter page).
 */
export interface OpsViewProps {
  projects: string[]
  project: string
  onProjectChange: (project: string) => void
  onOpenIssue: (project: string, issue: string) => void
}
