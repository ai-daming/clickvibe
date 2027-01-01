// DTOs mirroring the Server's /api/* JSON contract. All fields the UI reads
// are optional-friendly: older servers may omit derived fields and the UI
// must still render from what exists.

import type { ReplayConversationMessage, ReplayMemberAction } from '../components/replay/contracts'
import type { UsageDetailView, UsageRowView } from '../components/ops/usageContract'

export interface Issue {
  id: string
  title: string
  body: string
  url?: string
  closed?: boolean
  // RFC3339 creation instant (protocol.Issue.CreatedAt). Optional: older
  // servers omit it and open-list ordering (#959) degrades to stable input
  // order instead of inferring one from the number or an update time.
  created_at?: string
}

export interface PR {
  id: string
  url?: string
  branch: string
  head: string
  base: string
  merged?: boolean
  closed?: boolean
}

export interface Proposal {
  title: string
  body: string
  reason?: string
  digest: string
  id?: string
}

export interface ProgressSummary {
  stage: string
  pulse: string
  needs_action: boolean
  terminal?: boolean
  active_at?: string
  issue_url?: string
  pr_url?: string
  members?: MemberProgress[]
}

export interface MemberProgress {
  role: string
  id: string
  // queued, running, idle, stopped
  state: string
  // Whitelisted current activity label; absent when none applies.
  activity?: string
  // Seconds this member has spent in the current round; omitted when 0.
  elapsed_seconds?: number
}

// ---- shared runtime & reported usage facts (issue #832) ----
// Mirrors protocol/runtime_facts.go. Optional fields stay optional so older
// servers and pre-existing records decode cleanly: absent means unproven,
// never zero, stopped or unexecuted.

export type FirstStartKind = 'team-start' | 'queue-verification'
export type StartMissingReason = 'unstarted' | 'unproven' | 'archive-unreadable'
export type LatestModelSource = 'snapshot' | 'last-reported'

export interface FirstStart {
  started_at: string
  kind: FirstStartKind
  session?: string
}

// LatestModel names one provable model observation. Only source "snapshot"
// may be displayed as the current model; "last-reported" is historical.
export interface LatestModel {
  model: string
  provider?: string
  source: LatestModelSource
  occurred_at?: string
  session?: string
  instance?: string
}

// RunFacts is one run round's display skeleton. Start and start_missing are
// exclusive; seconds nil/absent means unprovable, a present 0 is measured.
export interface RunFacts {
  session?: string
  instance?: string
  start?: FirstStart
  start_missing?: StartMissingReason
  seconds?: number
}

// UsageSummary reuses the existing /api/usage row shape for a compact scoped
// total. Gaps lists archive scopes that could not be read.
export interface UsageSummary extends UsageRowView {
  gaps?: LogGapView[]
}

// MemberFacts is keyed by (session, id), never by member name alone.
export interface MemberFacts {
  session?: string
  id: string
  role?: string
  seconds?: number
  usage?: UsageSummary
  latest_model?: LatestModel
}

// Raw wire shape of the embedded /api/usage report (protocol.UsageReport);
// details/gaps are omitted when empty. The usage view normalizes it with
// normalizeUsageReport into UsageReportView before display.
export interface RuntimeUsageReport {
  generated: string
  time_zone: string
  rows: UsageRowView[]
  details?: UsageDetailView[]
  gaps?: LogGapView[]
}

export interface RuntimeReport {
  first_start?: FirstStart
  start_missing?: StartMissingReason
  runs?: RunFacts[]
  run_history_incomplete?: boolean
  members?: MemberFacts[]
  usage?: RuntimeUsageReport
  gaps?: LogGapView[]
}

export interface ApprovalStats {
  files: number
  additions: number
  deletions: number
}

export interface ApprovalFileChange {
  path: string
  additions: number
  deletions: number
  // Binary files carry no applicable line counts; counts read as 0.
  binary?: boolean
}

export interface ApprovalContext {
  reason?: string
  protected_paths?: string[]
  reapproval_reason?: string
  source?: string
  stats?: ApprovalStats
  delivery_summary?: string
  review_summary?: string
  ci_status?: string
  // Candidate binding: the exact head commit these facts describe and the
  // baseline they were measured against. Optional: legacy servers omit them.
  head?: string
  base?: string
  // Per-file change detail for that same head/base pair; binary files set
  // binary and leave counts at 0. Absent means unavailable — see
  // detail_unavailable for the reason, and keep using stats.
  files?: ApprovalFileChange[]
  detail_unavailable?: string
}

// Server-confirmed execution result or active Lead question. Question is
// present only when the server verified the concrete question; kind alone
// never proves a business question exists. Older servers omit the whole fact.
export interface ResultFact {
  kind?: string
  detail?: string
  question?: string
  wait_id?: string
}

// ---- Issue #1027: environment block facts on the original issue page ----
// Mirrors protocol.EnvBlock. Optional everywhere: a record without these
// facts (historical or unaffected) keeps its exact existing rendering.
// kind distinguishes a real network error from a proved missing tool, an
// unknown condition, a temporarily offline runner and a hard platform
// mismatch; a not-yet-claimed issue with no suitable machine is never
// rendered as a run failure.
export type EnvBlockKind = 'missing' | 'platform_mismatch' | 'unknown_condition' | 'runner_offline' | 'network_error'

export interface EnvCondition {
  tool: string
  required?: string
  actual?: string
  satisfied?: boolean
  // The Runner can prepare this itself: the page says so instead of asking
  // the user to configure anything by hand.
  auto_provisionable?: boolean
  origin?: string
}

export interface EnvCommand {
  stage?: string
  argv?: string[]
  note?: string
}

// The in-place re-verify affordance the Server attaches when a re-verify may
// proceed. Sent back through the existing POST /api/actions with action
// 'env_reverify'; expected_status/expected_wait_id bind the click to the
// waiting instance the user saw.
export interface EnvReverifyOffer {
  action: string
  expected_status?: string
  expected_wait_id?: string
  // Verify-scope binding: ties the re-verify to the platform-verify record
  // the user saw. Sent only when present.
  verify_request_id?: string
}

export interface EnvVerifyBlock {
  platform?: string
  candidates?: string[]
  commands?: EnvCommand[]
  untested_reason?: string
  outcome?: string
}

export interface EnvBlock {
  stage: string
  kind: EnvBlockKind
  detail?: string
  commands?: EnvCommand[]
  conditions?: EnvCondition[]
  recoverable?: boolean
  reverify?: EnvReverifyOffer
  verify?: EnvVerifyBlock
  updated_at?: string
}

// Server-side settlement result of an env_reverify action.
export interface EnvReverifyResult {
  accepted: boolean
  state?: string
  detail?: string
}

export interface Item {
  question_id?: string
  result?: ResultFact
  project: string
  issue: Issue
  status: string
  detail?: string
  // Structured automatic-wait fields: wait_kind distinguishes CI checks from
  // external retries; wait_next is the RFC3339 next moment rendered locally.
  // Only automatic waits carry wait_kind: a dependency wait leaves it unset
  // and signals through waiting_for instead.
  wait_kind?: string
  wait_next?: string
  // Accumulated actually-executing seconds across all runs (running and
  // merge-queue verification; waits, pauses, approvals and unanswered
  // questions excluded). Optional: legacy servers omit it and it reads as 0.
  run_seconds?: number
  // RFC3339 start instant of the current execution round, present only
  // while actively executing. Absent on legacy records and whenever there
  // is no running clock — fall back to run_seconds alone, never extrapolate
  // without it.
  run_started_at?: string
  // Optional lease expiry caps the open execution segment.
  run_until?: string
  // Optional shared runtime facts (#832): the issue's first provable start
  // or why no start is shown (unstarted/unproven/archive-unreadable), and
  // the compact deduplicated issue usage summary. Absent on older servers.
  first_start?: FirstStart
  start_missing?: StartMissingReason
  usage?: UsageSummary
  // Dependency references the item is actually waiting on right now, same
  // format as blocked_by. Present only on a dependency wait: an admission
  // or label block, a CI wait or a retry leaves it unset even when
  // blocked_by lists open items. Optional: legacy servers omit it and it
  // reads as not waiting on dependencies.
  waiting_for?: string[]
  // Dependency references known for the item (native open blockers plus
  // declared dependencies), same normalization — listed regardless of the
  // block cause; see waiting_for for what it is actually waiting on.
  // Optional: legacy servers omit it and it reads as no known dependencies.
  blocked_by?: string[]
  // Issue #974: server-computed display annotation — the issue's stored
  // original creation time is at or before this project's verified
  // enrollment boundary. The project issue list (开放/历史/全部 and search)
  // drops such rows; every other consumer of the same /api/items read
  // (TodoPage, the dependency graph, OpsOverview) keeps the original facts.
  // Optional: legacy servers omit it and it reads as not pre-enrollment.
  pre_enrollment?: boolean
  pr: PR
  proposal?: Proposal
  progress?: ProgressSummary
  // Server decision facts for a pending approval. Older persisted records
  // may omit it; the UI degrades to explicit placeholders.
  approval?: ApprovalContext
  // Evidence-backed terminal state (#843, protocol.HistoryOutcome), present
  // only on /api/items/history records: delivered requires real completion
  // evidence; closed and cancelled come from the source host and business
  // facts. Open records and older servers omit it — absence is never read
  // as a terminal state.
  outcome?: HistoryOutcome
  env_block?: EnvBlock
}

export type HistoryOutcome = 'delivered' | 'closed' | 'cancelled'

// One page of GET /api/items/history?project=&cursor= (protocol.HistoryPage).
// next_cursor is an opaque continuation token present only when another page
// exists. partial/reason mark that the source could only be covered
// incompletely and name the known scope; a failed continuation keeps the
// records already loaded on the client.
export interface HistoryPageResponse {
  items?: Item[]
  next_cursor?: string
  partial?: boolean
  reason?: string
}

export interface Attachment {
  name: string
  ref: string
  id?: string
  content_type?: string
  size?: number
  description?: string
}

// One specific record on one associated ticket (#953 wave 1). Ordinary
// assistant messages may carry one so the console can link the reply to the
// exact ticket record it came from. The locator reuses existing record
// identities only — a host comment ID, a journaled team-event ID or a
// progress source OID — never free text; exactly one locator is set and the
// Server re-checks it against the request's project. The issue must be one
// of the conversation's own associations (see ConversationIssue); the
// client never infers or writes associations.
export interface TicketRecordRef {
  issue_id: string
  // Host comment record (Comment.ID). Absent unless the record is a comment.
  comment_id?: string
  // Journaled team event (Event.ID). Absent unless the record is an event.
  event_id?: string
  // Development-progress source commit (full Git OID, see the protocol's
  // JobProgress.Sources). Absent unless the record is a progress source.
  commit_oid?: string
  // Matching desk todo: the issue ID of the open Item on /api/items.
  // Absent when the record has no matching open todo.
  todo_id?: string
  // A pending ask on that todo (Item.question_id, also the direct-answer
  // binding on /api/actions). Absent otherwise.
  question_id?: string
}

// Target of an explicit reply or a separately edited note (#953 wave 1).
// Adds no new write path: an explicit reply keeps going through POST
// /api/actions (reusing question_id and expected_wait_id); a note keeps
// going through the existing explicit issue comment write with its
// request_id verification. Absent narrowing keeps the legacy
// conversation-wide behaviour.
export interface TalkTarget {
  conversation_id: string
  issue_id?: string
  todo_id?: string
}

export interface Message {
  // id/seq are the connector's stable message identity/order when present.
  // The console uses them to tell a newly journaled message from an older
  // identical line already in history.
  id?: string
  seq?: number
  draft_version?: number
  at: string
  role: string // user | assistant | server | lead | private
  text: string
  // Bound Web uploads keep a local attachment-only carrier with the round's
  // request id; the issue discussion merges those bytes onto the comment.
  // Lead questions also carry their request id so the console can match the
  // desk's live question_id before offering the question's options.
  request_id?: string
  // Explicit answer choices offered with a Lead question. Absent for
  // ordinary comments and old servers; never inferred from the question
  // text.
  options?: string[]
  // #1065: the one option this question recommends, as written in the same
  // options list. Absent on legacy questions and ordinary comments; the
  // console never invents a recommendation and renders none when the value
  // does not match an offered option.
  recommended_option?: string
  // The question a direct option reply answered. Ordinary handwritten
  // replies omit it.
  question_id?: string
  // Specific ticket record this message refers to. Present only on
  // assistant messages proven to come from one record; ordinary replies
  // and old servers omit it.
  record?: TicketRecordRef
  attachments?: Attachment[]
}

export interface Duplicate {
  id: string
  title: string
}

export interface DraftView {
  version: number
  title: string
  body: string
  duplicates?: Duplicate[]
}

export interface DraftRecord extends DraftView {
  at: string
}

export interface ConfirmRecord {
  issue_id: string
  url?: string
  title?: string
  at: string
}

export interface RoundEvent {
  seq?: number
  phase?: string
  summary?: string
  at?: string
}

// Issue #957: one complete issue contract inside the conversation's active
// multi-item ProposalScope. Mirrors dialog.Proposal's JSON; local_id is the
// scope-local identity and depends_on references other items of the same
// scope, never guessed issue numbers.
export interface ProposalItemView {
  local_id: string
  request_id?: string
  title: string
  body: string
  keep_ignored?: boolean
  depends_on?: string[]
  duplicates?: Duplicate[]
  decision?: string
  reuse?: string
}

// Issue #957: the complete exact scope agreed for the current start round.
export interface ProposalScopeView {
  version?: number
  issue_digest?: string
  items: ProposalItemView[]
}

// Issue #957: the Connector-owned durable scope bound to the current
// start-round token. Absent means the conversation has no active multi-item
// scope and keeps the legacy single-item behaviour. Paused records an
// explicit user deferral: the scope stays visible but its start entry is
// invalidated until the user resumes.
export interface ActiveScopeView {
  round: string
  scope: ProposalScopeView
  paused?: boolean
}

// One item's durable outcome inside a start group (#957). Mirrors
// protocol.DeskItemState; `unknown` is a write whose result could not be
// determined and is never rendered as success.
export type DeskItemStateView = 'pending' | 'created' | 'reused' | 'released' | 'partially-released' | 'blocked' | 'unknown'

export interface ScopeItemOutcomeView {
  local_id: string
  key?: string
  // Durable item title captured from the authorizing scope at start time.
  // Local ids can repeat across starts, and an unconfirmed item has no issue
  // ID to join, so a previous group's title never comes from the current
  // active scope.
  title?: string
  state: DeskItemStateView
  issue_id?: string
  reused?: boolean
  kept_ignored?: boolean
  depends_on?: string[]
  withdrawn?: boolean
}

// One durable receipt of a single start of the active scope (#957). Each
// start appends its own group; a later start never replaces an earlier
// group's recorded facts.
export interface StartGroupView {
  id: string
  round: string
  revision?: number
  items: ScopeItemOutcomeView[]
  phase: 'running' | 'done' | 'failed'
  reason?: string
  updated_at: string
}

// One settled start group's rendered delivery summary (#958): the exact
// group identity, the facts version and the Server-rendered deterministic
// text. Display-only: the client shows the text verbatim and never
// recomputes a count, a completion or a deployment fact.
export interface DeliverySummaryView {
  group_id: string
  version: string
  text: string
}

export interface RoundState {
  state: 'running' | 'done' | 'failed'
  seq?: number
  ref?: string
  events?: RoundEvent[]
  error?: string
}

// One server-verified association of a conversation with an issue (#952).
// Display-only data: the Server creates associations; the web client never
// infers or writes them.
export interface ConversationIssue {
  id: string
  url?: string
  at?: string
}

export interface ConvView {
  id: string
  kind: string
  project: string
  issue_id?: string
  issue_url?: string
  // Server-controlled opt-in (#952): the private requirements thread stays
  // usable after create/reuse/close. Absent or false keeps the legacy
  // single-issue routes and behaviour unchanged.
  continued_discussion?: boolean
  // Server-verified associations, including the legacy first issue
  // (issue_id). Read-only; navigation must never create an association.
  issues?: ConversationIssue[]
  reused?: boolean
  archived_at?: string
  // Bounded pre-archive list title captured at seal time (first user
  // sentence per the existing rule); absent in older archives, which the
  // list falls back to「已归档会话」for. Never a message body.
  archive_title?: string
  messages: Message[]
  drafts: DraftRecord[]
  confirms: Record<string, ConfirmRecord>
  dev_round?: string
  // Issue #957: the active multi-item scope and its appended per-start
  // receipts. Absent in older servers reads as none — the client never
  // infers a group or a scope, and renders only these server facts.
  active_scope?: ActiveScopeView
  start_groups?: StartGroupView[]
  // #958: settled start groups' rendered delivery summaries, one per group.
  // Absent in older servers reads as none — the client never infers one.
  delivery_summaries?: DeliverySummaryView[]
  round?: RoundState
  updated_at: string
  // Present on /api/issues/discussion responses: the desk's current item
  // (including a closed issue absent from /api/items).
  item?: Item
}

export interface ProjectsResponse {
  version?: string
  projects: string[]
  model_enabled: boolean
  round_timeout_ms?: number
}

export interface ItemsResponse {
  items: Item[]
}

// POST /api/conversations/talk request body (#953). The conversation is
// the only address for ordinary input — the console never sends public
// comments from the main composer. `record` optionally names one specific
// ticket record the question quotes (a removable reference picked on the
// ticket detail); the Connector verifies the locator against the request's
// project (and the conversation's own associations when the conversation
// already exists) and never turns it into a ticket comment.
export interface TalkRequest {
  project: string
  conversation_id: string
  text?: string
  attachments?: Attachment[]
  record?: TicketRecordRef
}

export interface TalkTurn {
  conversation_id: string
  reply: string
  question?: string
  draft?: DraftView
  item?: Item
  ready_to_develop?: boolean
  dev_round?: string
}

export interface ConfirmResult {
  issue: Issue
}

// ---- collaboration view (GET /api/logs/collaboration) ----

export interface CollabDelegation {
  round?: number
  assigned?: boolean
  done?: boolean
  task?: string
  summary?: string
  // Legacy alias kept for older payloads, mirroring the replay parser.
  result?: string
  commits?: string[]
  failures?: number
  stopped?: boolean
  commands?: number
}

export interface CollabAdoption {
  round?: number
  candidate?: string
  commits?: string[]
}

export interface CollabArtifact {
  file?: string
  digest?: string
  round?: number
  status?: string
  artifact_status?: string
  artifact_pinned?: boolean
}

export interface CollabLink {
  with: string
  sent?: number
  received?: number
}

export interface CollabMember {
  id: string
  session?: string
  role?: string
  specialist?: string
  name?: string
  version?: string
  active?: boolean
  rounds?: CollabDelegation[]
  adoptions?: CollabAdoption[]
  artifacts?: CollabArtifact[]
  messages?: CollabLink[]
  // Own recent meaningful actions, newest first, server caps at 3 (#831).
  actions?: ReplayMemberAction[]
  // Viewable messages involving this member, newest first (#831).
  conversation?: ReplayConversationMessage[]
  reviews?: number[]
}

export interface ReviewRound {
  round?: number
  reviewer?: string
  decision?: string
  kind?: string
  summary?: string
  object?: string
}

export interface Finding {
  id?: string
  severity?: string
  status?: string
  unit?: string
  summary?: string
}

export interface CollabReview {
  rounds: ReviewRound[]
  findings?: Finding[]
  ready: boolean
  reasons?: string[]
  approval?: number
}

export interface CollabDelivery {
  hold?: string
  partial?: string
  pending?: string
  pr?: PR
  review?: ReviewRound
}

export interface CollabReport {
  project: string
  issue: string
  members: CollabMember[]
  unattributed?: number
  archive_incomplete?: boolean
  active_session?: string
  review: CollabReview
  delivery?: CollabDelivery
  progress?: ProgressSummary
  snapshot?: TeamSnapshotView
  runtime?: RuntimeReport
  latest_event?: { time: string; agent: string; kind: string }
}

// ---- operations & observation DTOs (issue #628) ----
// Shared contracts for the five ops subviews, mirroring the JSON payloads
// of GET /api/status, GET /api/storage, GET /api/posts and GET /api/logs.
// Optional fields follow the Server's omitempty/pointer fields; Go nil
// slices/maps may arrive as JSON null and must be normalized at the view's
// fetch boundary (the same pattern as normalizeConvView).

export interface ChannelStatusView {
  state: string
  at?: string | null
}

export interface QueueWaitView {
  kind: string
  fault: boolean
  count: number
  next: string
  reason?: string
}

export interface QueueEntryView {
  issue: string
  position?: number
  stage: string
  drifts: number
  note?: string
  wait?: QueueWaitView
}

export interface ProjectStatusView {
  name: string
  kind: string
  base: string
  manual?: boolean
  require_spec?: boolean
  queue: QueueEntryView[]
  queue_error?: boolean
  queue_partial?: boolean
  repo?: string
  approval?: ApprovalView
}

export interface ApprovalView {
  mode: 'manual' | 'branch' | 'paths' | 'auto' | 'unknown'
  protected_branches: string[]
  protected_paths: string[]
  error?: string
}

// One candidate's trial delivery judgment (#847, GET /api/approval/preview).
// A trial computation only: it never writes configuration and never stands
// in for the effective rule or an approval. mode 'unknown' carries a bounded
// error reason instead of a guess.
export interface ApprovalPreviewView {
  project: string
  target_branch: string
  head?: string
  base?: string
  mode: 'manual' | 'branch' | 'paths' | 'auto' | 'unknown'
  branch_wide?: boolean
  reason?: string
  protected_paths_hit?: string[]
  error?: string
  comparison?: ApprovalComparisonView
}

// One hypothetical mode's trial for the same verified candidate (#847
// scenario 15). mode 'unknown' carries a bounded error reason instead of a
// guess, and no trial ever reads as a saved or effective setting.
export interface ApprovalTrialView {
  mode: 'manual' | 'branch' | 'paths' | 'auto' | 'unknown'
  branch_wide?: boolean
  reason?: string
  protected_paths_hit?: string[]
  error?: string
}

export interface ApprovalComparisonView {
  auto: ApprovalTrialView
  rules: ApprovalTrialView
  manual: ApprovalTrialView
}

// Issue #1064: observed capability states carried by RunnerSnapshot.
// 'ready'/'unavailable' are confirmed observations and carry no reason;
// 'unknown' always carries one fixed safe reason. Absent fields or an
// absent capabilities block stay unknown (older Runner/Server), never
// unavailable.
export type CapabilityState = 'ready' | 'unavailable' | 'unknown'
export type CapabilityReason = 'probe-failed' | 'probe-unsupported'

// One provider's observed model-login availability (mirrors
// protocol.ModelLoginCapability). Provider ids are the fixed public set
// {zhipu, openai, anthropic}; unknown ids are rejected as malformed input.
export interface ModelLoginCapabilityView {
  id: string
  state: CapabilityState
  reason?: CapabilityReason
}

// The Intake entry's observed availability (mirrors
// protocol.IntakeCapability). Its restricted entry id is "intake".
export interface IntakeCapabilityView {
  state: CapabilityState
  reason?: CapabilityReason
}

// One additional entry's observed availability (mirrors the
// protocol entries array). The trusted entry id set is fixed; the
// "intake" entry is only ever carried by the dedicated intake field and
// is rejected as malformed inside entries.
export interface EntryCapabilityView {
  id: string
  state: CapabilityState
  reason?: CapabilityReason
}

// Issue #1079: observations for AI CLI probes, discovered models and the
// two custom-path classes. These use the literal available/unavailable/
// unknown vocabulary (distinct from #1064's ready state). Unknown carries
// probe-failed/probe-unsupported; unavailable carries one reason from the
// fixed allowlist, which #1132 extends with runtime-missing (a missing
// runtime dependency such as Node.js).
export type ObservationState = 'available' | 'unavailable' | 'unknown'
export type ObservationReason =
  | 'not-found'
  | 'sandbox-refused'
  | 'timeout'
  | 'config-invalid'
  | 'path-invalid'
  | 'runtime-missing'
  | 'probe-failed'
  | 'probe-unsupported'

export type CLIAuthState = 'configured' | 'missing' | 'unknown'

export interface CLIAuthObservationView {
  state: CLIAuthState
  reason?: CapabilityReason
}

export interface SandboxObservationView {
  state: ObservationState
  reason?: ObservationReason
}

export interface CLIToolObservationView {
  name: string
  state: ObservationState
  reason?: ObservationReason
  version?: string
  auth?: CLIAuthObservationView
  sandbox?: SandboxObservationView
}

export interface CLIModelsView {
  cli: string
  models: string[]
}

export type RunnerPathKind = 'toolchain' | 'cli'

export interface PathToolView {
  name: string
  version?: string
}

export interface PathObservationView {
  kind: RunnerPathKind
  index: number
  state: ObservationState
  reason?: ObservationReason
  tools?: PathToolView[]
}

// The optional, non-sensitive capability block one online Runner reports
// with its heartbeat (mirrors protocol.RunnerCapabilities). A missing
// model_logins list means no login state was reported; an explicit empty
// list means a successful observation with zero logins. Neither the
// platform nor Intake is inferred from a missing field. The #1079
// cli_tools / model_catalog lists follow the same rule: absent reads as
// not reported, never as unavailable.
export interface RunnerCapabilitiesView {
  platform?: { goos: string; goarch: string }
  model_logins?: ModelLoginCapabilityView[]
  intake?: IntakeCapabilityView
  entries?: EntryCapabilityView[]
  // #1079 additive blocks; absent stays unknown/not reported.
  cli_tools?: CLIToolObservationView[]
  model_catalog?: CLIModelsView[]
  custom_paths?: PathObservationView[]
}

export interface RunnerStatusView {
  id: string
  name?: string
  capacity: number
  active: number
  version: string
  started_at: string
  last_seen: string
  online: boolean
  // Optional: older Runners and Servers omit it; absence stays unknown,
  // and the Server omits it for offline Runners. Any value that somehow
  // reaches an offline card is displayed only as last-reported history.
  capabilities?: RunnerCapabilitiesView
  // Issue #1082: the Runner declares the custom-path push/retest contract
  // with "paths-v1". Absent on older Runners; only meaningful when online.
  paths_support?: string
}

// ---- Issue #1082: four-tier model configuration management API ----

export interface IdentityModelView {
  cli: string
  model?: string
  effort?: string
}

export interface ModelsConfigView {
  global: IdentityModelView | null
  projects: Record<string, IdentityModelView>
  runners: Record<string, IdentityModelView>
}

export interface ModelsConfigResultView {
  ok: boolean
  matched_runners: string[]
}

export interface ModelCapabilityIssueView {
  runner: string
  state: string
  reason: string
}

// ---- Issue #1082: per-Runner custom-path management API ----

export interface RunnerPathConfigView {
  runner_id: string
  online: boolean
  paths_support: boolean
  revision: number
  paths: { kind: RunnerPathKind; index: number; path: string }[]
  last_report?: {
    revision: number
    results: PathObservationView[]
    at?: string
    current: boolean
  }
}

export interface RunnerPathWriteResultView {
  runner_id: string
  revision: number
  status: 'probed' | 'offline' | 'timeout' | 'cancelled'
  results?: PathObservationView[]
  diagnostic?: string
}

export interface RunnerPathInputView {
  kind: RunnerPathKind
  path: string
}

export interface MemberSnapshotView {
  id: string
  role: string
  state: string
  activity?: string
  elapsed_seconds: number
  idle_seconds: number
  tool_active: boolean
  context_bytes: number
  rotations: number
  // Live current-model observation only; absent means unproven, never carried
  // over from a last-reported usage fact (#832).
  model?: string
  provider?: string
}

export interface TeamSnapshotView {
  // Optional run association proven by the snapshot (#832).
  session?: string
  instance?: string
  used_seconds: number
  limit_seconds: number
  paused: boolean
  watchdog_seconds: number
  rotate_bytes: number
  members: MemberSnapshotView[]
}

export interface TeamStatusView {
  project: string
  issue: string
  title?: string
  stage?: string
  runner_id?: string
  runner_name?: string
  ttl_seconds: number
  waiting: boolean
  started: boolean
  snapshot?: TeamSnapshotView
}

// One bounded, redacted audit preservation gap (mirrors protocol.AuditGap).
// Scope derives only from the recorded project/issue; an unrouted fact stays
// "*" and never invents a route. preserved_at names a durable copy; at names
// an unpreserved failure observation.
export interface AuditGapView {
  scope: string
  event_id?: string
  preserved_at?: string
  at?: string
  reason: string
}

// Bounded public view of audit facts held for supplement (mirrors
// protocol.AuditPreservationStatus). Optional: a legacy server omits it and
// the view keeps its existing render without the audit section.
export interface AuditPreservationView {
  pending: number
  complete: boolean
  gaps?: AuditGapView[]
  truncated?: boolean
  unpreserved?: number
  last_unpreserved?: AuditGapView
  diagnostic?: string
}

// Issue #982: one configured project's row of the Runner 与 Team per-project
// task overview (opt-in via GET /api/status?project_tasks=1). available is
// omitted when the per-project availability read fails, in which case a
// bounded, redacted diagnostic replaces it; a missing count must never be
// shown as 0. present-but-empty array and explicit zeros stay representable.
export interface ProjectTaskSummaryView {
  project: string
  running: number
  available?: number
  available_error?: string
}

export interface StatusResponse {
  runners: RunnerStatusView[]
  teams: TeamStatusView[]
  projects: ProjectStatusView[]
  channels: { intake: ChannelStatusView; feishu: ChannelStatusView }
  audit_preservation?: AuditPreservationView
  // Opt-in only: plain /api/status callers never receive this envelope;
  // when present it covers every configured project, including real zeros.
  project_tasks?: ProjectTaskSummaryView[]
}

export interface StorageEntryView {
  label: string
  kind: string
  bytes: number
  state: string
  age_seconds: number
  confirmed_dead: boolean
  cache_id?: string
  counted_in_admin?: boolean
  reason?: string
  eligible_at?: string | null
  estimated_bytes?: number | null
}

export interface StorageDiskView {
  state: string
  total_bytes: number
  free_bytes: number
  inodes_total: number
  inodes_free: number
  reason?: string
}

export interface StorageDirFact {
  label: string
  kind: string
  bytes: number
  state: string
  share_pct?: number
  reason?: string
}

export interface ServerStorageScopeView {
  at: string
  stale: boolean
  total_bytes: number
  state: string
  dirs: StorageDirFact[]
}

export interface StorageTrendPoint {
  at: string
  total_bytes: number
  admin_bytes: number
  // 数值字段可为 null：当对应 state 为 unknown/missing 时，实测值未知，
  // 绝不伪造 0（旧后端无 state 字段时总为实测数值）。
  build_cache_bytes: number | null
  disk_used_pct: number | null
  inode_used_pct: number | null
  disk_state?: string
  cache_state?: string
  inode_state?: string
  total_state?: string
}

export interface ReclaimFact {
  at: string
  freed_bytes: number | null
  reclaimable_bytes: number | null
  consecutive_failures: number
  reason: string
  stale: boolean
}

export interface StorageAlertView {
  kind: string
  label: string
  detail: string
  scope?: StorageScopeRef
}

export interface RunnerStorageView {
  id: string
  at: string
  stale: boolean
  admin_bytes: number
  admin_state: string
  workspaces: StorageEntryView[]
  build_cache?: StorageEntryView
  other?: StorageEntryView[]
  disk: StorageDiskView
  consecutive_failures: number
  last_failure?: string
  last_reclaim_at: string | null
  freed_bytes: number | null
  truncated: boolean
}

export interface CleanupEntryView {
  scope: string
  owner: string
  target: string
  kind?: string
  path?: string
  reason: string
  action?: string
  reclaimable?: boolean
  eligible_at?: string | null
  estimated_bytes: number
  released_bytes?: number
  failure?: string
  estimated_allocated_bytes?: number
  released_allocated_bytes?: number
}

export interface CleanupBatchView {
  batch: string
  scope: string
  owner?: string
  project?: string
  issue?: string
  at: string
  state?: string
  entries: CleanupEntryView[]
  estimated_bytes: number
  released_bytes?: number
  failure?: string
  reconciled?: boolean
  estimated_allocated_bytes?: number
  released_allocated_bytes?: number
}

export interface RetentionView {
  at: string
  batches: CleanupBatchView[]
  runs: CleanupBatchView[]
}

export interface StorageScopeRef {
  source: string
  project?: string
  issue?: string
}

export type StorageInventoryKind =
  | 'online_events'
  | 'issue_archive'
  | 'native_sessions'
  | 'system_evidence'
  | 'index'
  | 'artifacts'
  | 'workspace'
  | 'cache'
  | 'temporary_copy'

export interface StorageGrowthWindow {
  measured_days: number
  bytes_per_day: number | null
}

export interface StorageGrowth {
  days_7: StorageGrowthWindow
  days_30: StorageGrowthWindow
}

export interface StorageInventoryGroup {
  scope: StorageScopeRef
  kind: StorageInventoryKind
  allocated_bytes: number | null
  growth?: StorageGrowth
}

export interface StorageInventoryEntry {
  scope: StorageScopeRef
  kind: StorageInventoryKind
  retention: 'permanent' | 'expiring' | 'rebuildable' | 'unknown'
  reason: string
  logical_bytes: number | null
  stored_bytes: number | null
  allocated_bytes: number | null
  pending_supplement?: number
  expires_at?: string
}

export interface StorageInventoryView {
  at: string
  stale: boolean
  truncated: boolean
  groups: StorageInventoryGroup[]
  entries: StorageInventoryEntry[]
}

export interface StorageLogBudgetView {
  limit_bytes: number
  warning_pct: number
  warning_days: number
  at?: string
  allocated_bytes: number | null
  growth?: StorageGrowth
  projected_limit_at?: string
}

export interface StorageFailureView {
  at: string
  scope: StorageScopeRef
  kind:
    | 'collection_stale'
    | 'collection_failed'
    | 'permission_denied'
    | 'disk_pressure'
    | 'inode_pressure'
    | 'write_failed'
    | 'reclaim_failed'
    | 'history_unavailable'
  reason: string
  safe_action?: string
  pending_supplement?: number
}

export interface StorageHistoryEvent {
  id: string
  at: string
  scope: StorageScopeRef
  kind:
    | 'version_change'
    | 'config_change'
    | 'process_fault'
    | 'archive_gap'
    | 'supplement'
    | 'recovery'
    | 'reclaim'
  outcome?: string
  detail?: string
  version?: string
  cleanup_batch?: string
}

export interface StorageHistoryView {
  events: StorageHistoryEvent[]
  truncated: boolean
}

export interface StorageResponse {
  generated_at: string
  total_bytes: number
  total_state: string
  runners: RunnerStorageView[]
  server?: ServerStorageScopeView
  deploy: ReclaimFact | null
  git: Record<string, ReclaimFact>
  trend: StorageTrendPoint[]
  alerts: StorageAlertView[]
  notes?: string[]
  retention?: RetentionView
  inventory?: StorageInventoryView
  log_budget?: StorageLogBudgetView
  failures?: StorageFailureView[]
  history?: StorageHistoryView
}

export interface BoardFilterView {
  id?: string
  project?: string
  issue?: string
  worker?: string
  mine?: boolean
  sort?: 'newest' | 'quoted'
  pinned?: boolean
  limit?: number
  before?: string
}

export interface BoardQuoteView {
  id: string
  project: string
  issue: string
  author_display: string
  role: string
  excerpt: string
}

export interface PostView {
  id: string
  agent: string
  role: string
  op: string
  text?: string
  query?: string
  filter?: BoardFilterView
  quotes?: string[]
  time: string
  project: string
  issue: string
  profile?: { id?: string; name?: string } | null
  author_display?: string
  quote_previews?: BoardQuoteView[]
  quote_count?: number
  pinned?: boolean
  pinned_at?: string
  // RFC3339 expiry of an active time-limited pin (#979). Omitted for
  // permanent pins, expired topics, and legacy servers.
  pin_expires_at?: string
  next_before?: string
}

export interface PostsResponse {
  posts: PostView[]
}

// BoardReadView is one archived board-read record (/api/board-reads, ported
// from #699): Profile carries the reader's display name when known.
export interface BoardReadView {
  id: string
  time: string
  project: string
  issue: string
  role: string
  agent: string
  profile?: { name?: string } | null
  post_ids: string[]
}

export interface BoardReadsResponse {
  reads: BoardReadView[]
}

export interface LogProfileView {
  id: string
  name: string
  description?: string
}

// Frozen member identity recorded on an event (protocol.MemberInstance):
// the definition ID and content version identify guidance; the name is
// display only.
export interface LogMemberView {
  specialist?: string
  name?: string
  version?: string
}

export interface LogCIFailureView {
  job: string
  cause?: string
  log?: string
  url?: string
}

export interface LogCIDiagnosisView {
  head: string
  failed?: LogCIFailureView[]
  note?: string
}

export interface LogAuditView {
  source?: string
  entry?: string
  actor?: string
  request_id?: string
  message_id?: string
  version?: string
  outcome?: string
  reason?: string
  effect?: string
  ci?: LogCIDiagnosisView
}

// One bounded, redacted scope that was not scanned or could not be read.
// From/To bound the affected range when the archive proves it; an empty
// pair means the range is unknown (never a substituted query time).
export interface LogGapView {
  scope: string
  reason: string
  from?: string
  to?: string
}

export interface LogCoverageView {
  snapshot?: string
  through?: string
}

export interface LogOriginView {
  // online, archive, segment, artifact, original or missing
  storage: string
  phase?: string
  archive?: string
  segment?: string
  digest?: string
  path?: string
  size?: number
  download_url?: string
}

export interface LogAttachmentView {
  digest: string
  kind?: string
  path?: string
  status?: string
  pinned?: boolean
  size?: number
  download_url?: string
}

// One file cited by a journal summary, with the resolved availability of
// its content-addressed original (online, missing or corrupt). A
// download_url exists only for an online original.
export interface LogJournalFileView {
  rel: string
  digest: string
  size?: number
  status: string
  download_url?: string
}

// Read-only projection of one `kind=journal` summary event. Empty kind
// names a CLI launch; lifecycle/message/tool/check/scene name shared
// evidence producers. Delegation and Attempt are distinct recorded facts:
// delegation is the member's dispatch round, attempt is the actual launch
// attempt; a missing value is unknown, never inferred from the other.
export interface LogJournalView {
  version?: number
  kind?: string
  session?: string
  member?: string
  role?: string
  delegation?: number
  instance?: string
  launch?: number
  attempt?: number
  cli?: string
  model?: string
  argv_key?: string
  started_at?: string
  ended_at?: string
  outcome?: string
  cause?: string
  gaps?: string[]
  files?: LogJournalFileView[]
}

export interface LogEventView {
  id: string
  time: string
  kind: string
  agent: string
  role: string
  text: string
  profile?: LogProfileView
  project?: string
  issue?: string
  to?: string
  session?: string
  delegation?: number
  member?: LogMemberView
  commits?: string[]
  candidate?: string
  review_round?: number
  call?: string
  provider?: string
  model?: string
  result?: string
  pr?: string
  archive_phase?: string
  artifact_status?: string
  artifact_pinned?: boolean
  audit?: LogAuditView
  // Additive index-list projection (GET /api/logs index mode). `summary`
  // is bounded and `text_omitted` says the full body lives in `origin`;
  // it is never a silent truncation.
  summary?: string
  text_omitted?: boolean
  origin?: LogOriginView
  attachments?: LogAttachmentView[]
}

// GET /api/logs/event expands one scoped event: the full authoritative
// body, where it lives and the published attachments it references. A
// journal summary event also carries its additive structured projection.
export interface LogOriginalView {
  event: LogEventView
  origin: LogOriginView
  attachments?: LogAttachmentView[]
  journal?: LogJournalView
}

export interface LogsResponse {
  // Legacy full-body reads return {events}; index reads (page/cursor/q or
  // an additive filter) add coverage/complete/incomplete and next_cursor.
  // Index items keep the LogEventView metadata plus summary/text_omitted
  // /origin/attachments.
  events: LogEventView[]
  next_cursor?: string
  coverage?: LogCoverageView
  complete?: boolean
  incomplete?: LogGapView[]
}
