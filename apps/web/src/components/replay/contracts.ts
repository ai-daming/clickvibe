// Read-only collaboration replay contracts (issue #646). Every field is
// the Server projection's own field name; optional fields stay optional so
// an older Server omits them rather than inventing zeros.
import type {
  PR,
  ProgressSummary,
  RuntimeReport,
  TeamSnapshotView,
} from '../../api/types'

export interface ReplayFinding {
  id?: string
  severity?: string
  title?: string
  detail?: string
  status?: string
  basis?: string
}

export interface ReplayAssignment {
  member?: string
  reviewer?: string
  guidance?: string
  kind?: string
  scope?: string
}

export interface ReplayReview {
  decision: string
  message?: string
  summary?: string
  head?: string
  base?: string
  digest?: string
  round?: number
  reviewer?: string
  member?: string
  guidance?: string
  kind?: string
  scope?: string
  assigned?: string
  invite?: number
  acceptance?: string
  object?: string
  object_digest?: string
  evidence?: string
  architecture?: string
  findings?: ReplayFinding[]
  assignments?: ReplayAssignment[]
}

/** One verified human-approval credential record (delivery.approval/approvals). */
export interface ReplayApproval {
  head?: string
  base?: string
  source?: string
  actor?: string
  request_id?: string
  message_id?: string
}

/** The persisted automatic backoff of the current delivery chain. */
export interface ReplayWait {
  kind?: string
  reason?: string
  count?: number
  first?: string
  next?: string
  explicit_until?: string
  fault?: boolean
  approval?: boolean
  progress?: string
  rewrite?: boolean
}

export interface ReplayDelivery {
  hold?: string
  partial?: string
  pending?: string
  pr?: PR
  review?: ReplayReview
  approval?: ReplayApproval
  approvals?: ReplayApproval[]
}

export interface ReplayDelegation {
  round: number
  assigned?: boolean
  done?: boolean
  task?: string
  summary?: string
  commits?: string[]
  failures?: number
  stopped?: boolean
  commands?: number
}

export interface ReplayAdoption {
  round?: number
  candidate?: string
  commits?: string[]
}

export interface ReplayArtifact {
  file?: string
  digest?: string
  round?: number
  status?: string
  artifact_status?: string
  artifact_pinned?: boolean
}

export interface ReplayMessageLink {
  with: string
  sent?: number
  received?: number
}

/** One bounded team chat message projected by GET /api/logs/collaboration. */
export interface ReplayTeamChatMessage {
  id?: string
  time?: string
  /** Claim round that produced the message; empty string means unknown claim. */
  session?: string
  from: string
  role?: string
  /** "all" for a group message, otherwise the private counterpart member. */
  to: string
  /** @-mentioned member ids; absent on legacy events means no mentions. */
  mentions?: string[]
  text: string
}

export interface ReplayTeamChat {
  messages: ReplayTeamChatMessage[]
  /** Total team messages after filtering, including the truncated tail. */
  total: number
  truncated: boolean
}

export interface ReplayConversationMessage {
  id?: string
  time?: string
  from: string
  to?: string
  missing?: boolean
}

export interface ReplayMemberAction {
  id?: string
  time: string
  kind: string
  text?: string
  to?: string
  round?: number
}

export interface ReplayMember {
  id: string
  session?: string
  role?: string
  specialist?: string
  name?: string
  version?: string
  active?: boolean
  rounds?: ReplayDelegation[]
  adoptions?: ReplayAdoption[]
  artifacts?: ReplayArtifact[]
  messages?: ReplayMessageLink[]
  conversation?: ReplayConversationMessage[]
  actions?: ReplayMemberAction[]
  reviews?: number[]
}

export interface ReplayRecap {
  phase_ms?: { lead?: number; worker?: number; reviewer?: number }
  model_rounds?: number
  watchdog_terminations?: number
  context_rotations?: number
  circuit_breaks?: number
  queue_drifts?: number
}

export interface ReplayMilestone {
  at: string
  actor: string
  summary: string
}

export interface ReplayProgressMember {
  role: string
  id: string
  state: string
  activity?: string
  elapsed_seconds?: number
}

export interface ReplayProgress extends ProgressSummary {
  members?: ReplayProgressMember[]
  milestones?: ReplayMilestone[]
}

export interface ReplayReviewData {
  rounds: ReplayReview[]
  findings?: ReplayFinding[]
  ready: boolean
  reasons?: string[]
  approval?: number
  stale_resets?: ReplayFinding[]
  legacy_delivery?: boolean
}

export interface ReplayReport {
  project: string
  issue: string
  members: ReplayMember[]
  unattributed?: number
  archive_incomplete?: boolean
  active_session?: string
  review: ReplayReviewData
  delivery?: ReplayDelivery
  progress?: ReplayProgress
  latest_event?: { time?: string; agent?: string; kind?: string }
  snapshot?: TeamSnapshotView
  runtime?: RuntimeReport
  team_chat?: ReplayTeamChat
  recap?: ReplayRecap
  wait?: ReplayWait
  lane?: ReplayLane
  /** Bounded notes about optional sections withheld as malformed. */
  notes: string[]
}


/** Queue-carried candidate facts when the delivery has moved to the merge queue. */
export interface ReplayLane {
  stage?: string
  note?: string
  head?: string
  base?: string
  branch?: string
  review?: ReplayReview
  approval?: ReplayApproval
}
