// Shared display contract for the V4 team surfaces (issue #841, first wave):
// the issue right rail, the standalone team dialog opened from the list /
// dependency graph, and the per-member detail view all render the same facts
// from one shape. This module only defines types — loading, joining raw API
// responses into TeamDetailData, UI and downstream tests live in later waves.
//
// Source mapping (never invent a value that the source did not prove):
// - project / issue: the request's exact (project, issue) scope.
// - runner: /api/status teams[].runner_id / runner_name for this issue.
// - firstStart / startMissing: RuntimeReport.first_start / start_missing
//   (Item.first_start / start_missing carries the same facts).
// - runSeconds / runStartedAt: Item.run_seconds / Item.run_started_at.
// - usage: Item.usage compact issue summary; usageDetails:
//   RuntimeReport.usage.details (per-request model/time/original anchors).
// - gaps / archiveIncomplete / activeSession / snapshot: RuntimeReport.gaps,
//   ReplayReport.archive_incomplete / active_session / snapshot.
// - groups[].run: RuntimeReport.runs joined by session; groups[].members:
//   ReplayMember + RuntimeReport.Members + snapshot member joined strictly by
//   (session, id), never by same name across runs.
// - a member's actions / conversation: ReplayMember.actions / conversation.
// - usage / latestModel / cumulativeSeconds: MemberFacts.usage /
//   latest_model / seconds. Only LatestModel source "snapshot" is current.
// - elapsedSeconds / state / activity / toolActive: the live snapshot bound
//   to the current run. When no valid current snapshot is available, the
//   server-sanitized ProgressSummary.members are a provable fallback for
//   the active session's state / activity / elapsedSeconds only (never
//   toolActive). Absence is unknown, never stopped, zero or unexecuted.

import type {
  FirstStart,
  LatestModel,
  LogGapView,
  RunFacts,
  StartMissingReason,
  TeamSnapshotView,
  UsageSummary,
} from '../../api/types'
import type { OpsLocateTarget } from '../ops/contracts'
import type { UsageDetailView } from '../ops/usageContract'
import type {
  ReplayConversationMessage,
  ReplayMemberAction,
} from '../replay/contracts'

// Wire vocabularies mirrored from protocol/runtime_facts.go (#832).
export const START_TEAM = 'team-start'
export const START_QUEUE = 'queue-verification'
export const START_MISSING_UNSTARTED = 'unstarted'
export const START_MISSING_UNPROVEN = 'unproven'
export const START_MISSING_ARCHIVE = 'archive-unreadable'
export const MODEL_SOURCE_SNAPSHOT = 'snapshot'
export const MODEL_SOURCE_REPORTED = 'last-reported'

/** Exact (project, issue) identity every team surface is bound to. */
export interface TeamSurfaceScope {
  project: string
  issue: string
}

/** Identity of one actual member instance: same-named members of different
 * runs or reclaimed teams stay separate. */
export interface TeamMemberKey {
  session: string
  id: string
}

/** Identity of the Runner currently serving the issue, when known. */
export interface TeamRunnerRef {
  id?: string
  name?: string
}

/** One actual member's merged display facts. Absent raw facts stay absent. */
export interface TeamMemberSummary extends TeamMemberKey {
  role?: string
  specialist?: string
  name?: string
  goal?: string
  version?: string
  /** Member of the active session as recorded by the collaboration report. */
  active?: boolean
  /** Current-run live observation; absent means not observed, never stopped. */
  state?: string
  activity?: string
  toolActive?: boolean
  /** Current-round elapsed seconds from the live snapshot only. */
  elapsedSeconds?: number
  /** Cumulative archived actually-executing seconds; absent is unprovable,
   * 0 is a measured zero. */
  cumulativeSeconds?: number
  /** Newest provable model; source distinguishes current vs last-reported. */
  latestModel?: LatestModel
  /** Deduplicated reported usage for this member; absent is not a zero row. */
  usage?: UsageSummary
  /** This member's own recent actions, newest first (server caps at 3). */
  actions?: ReplayMemberAction[]
  /** Viewable messages involving this member, newest first; body is read
   * through /api/logs/event, never carried here. */
  conversation?: ReplayConversationMessage[]
}

/** One run's team group. The current run is kept separate from reclaimed /
 * earlier runs of the same issue; members are never merged across sessions. */
export interface TeamRunGroup {
  session: string
  /** True only for the session the current lease/report names as active. */
  current: boolean
  /** Proven start / settled seconds for this run round, when available. */
  run?: RunFacts
  members: TeamMemberSummary[]
}

export type TeamSection =
  | 'collaboration'
  | 'runtime'
  | 'snapshot'
  | 'runner'
  | 'usage'
  | 'messages'
  | 'original'

/** One bounded local failure/hint; other verified sections stay visible. */
export interface TeamNotice {
  section: TeamSection
  message: string
  /** Request/record locator the failure belongs to, when known. */
  request?: string
  /** Member the failure isolates to, when one member is affected. */
  member?: TeamMemberKey
}

/** Shared team-detail data consumed by the rail, dialog and member detail. */
export interface TeamDetailData extends TeamSurfaceScope {
  runner?: TeamRunnerRef
  /** Issue-level provable first start, or why it is not shown. */
  firstStart?: FirstStart
  startMissing?: StartMissingReason
  /** Issue accumulated settled execution seconds (Item.run_seconds). */
  runSeconds?: number
  /** Current execution segment start instant, when actively executing. */
  runStartedAt?: string
  /** Expiry of the current execution segment, when known. */
  runUntil?: string
  runHistoryIncomplete?: boolean
  /** Compact issue-level reported usage total (Item.usage). */
  usage?: UsageSummary
  /** Per-request usage details for descending to call time/model/source. */
  usageDetails?: UsageDetailView[]
  /** Runtime archive read gaps; usage gaps stay in usage.gaps. */
  gaps?: LogGapView[]
  archiveIncomplete?: boolean
  /** Legacy team events that predate the session marker (history insufficient;
   * never merged into a same-named member). */
  unattributed?: number
  /** Active session marker; absent/empty means no active team is proven. */
  activeSession?: string
  /** Live snapshot for the current run; absence is not proof of stopped. */
  snapshot?: TeamSnapshotView
  /** Groups ordered current run first, then recorded earlier runs. */
  groups: TeamRunGroup[]
  /** Local section failures/hints (never replace verified facts above). */
  notices?: TeamNotice[]
}

/** Right-sidebar team section props (inside Canvas / issue workspace). */
export interface TeamRailProps extends TeamSurfaceScope {
  data?: TeamDetailData | null
  loading?: boolean
  /** Whole collaboration read failure; distinct from a missing/empty team. */
  error?: string | null
  onRetry?: () => void
  /** Opens the standalone team dialog for this same scope. */
  onOpenTeam: () => void
  /** Optional member drill-down entry from a rail row. */
  onSelectMember?: (member: TeamMemberKey) => void
  onLocate?: (target: OpsLocateTarget) => void
}

/** Standalone team dialog props (openable from the list, graph or rail). */
export interface TeamDialogProps extends TeamSurfaceScope {
  data?: TeamDetailData | null
  loading?: boolean
  error?: string | null
  onRetry?: () => void
  onClose: () => void
  /** Optional initial member key; absent opens the team overview. */
  initialMember?: TeamMemberKey | null
  onLocate?: (target: OpsLocateTarget) => void
  onOpenIssue?: (project: string, issue: string) => void
}

/** Per-member detail props: full visible content, calls, model and source. */
export interface TeamMemberDetailProps extends TeamSurfaceScope {
  member: TeamMemberSummary
  /** Per-request details proved for this member/run. */
  usageDetails?: UsageDetailView[]
  usageLoading?: boolean
  /** Local usage failure; member's verified facts stay visible. */
  usageError?: string | null
  onClose: () => void
  onLocate?: (target: OpsLocateTarget) => void
  onOpenIssue?: (project: string, issue: string) => void
}
