// Contract mirror of the admin-only runtime projection (issue #1197,
// GET /api/usage/runtime; protocol.UsageRuntimeReport). Wave 1 locks only
// the wire shapes — the Server wave implements the projection and the Web
// wave builds the 「运行与额度」 view on top. See
// apps/internal/protocol/runtime_usage.go for the authoritative semantics:
// live facts / current-config defaults / recent archived executions never
// merge; actual-vs-default is a CURRENT comparison, never back-dated;
// unknown is never filled in; the whole surface is admin-only.

/** Freshness verdict of one independent source. `unprojected` is the
 * wave-1 skeleton's honest state: the contract exists, no data yet. */
export type UsageRuntimeSourceState =
  | 'ok'
  | 'stale'
  | 'offline'
  | 'error'
  | 'unprojected'

export type UsageRuntimeSourceName =
  | 'runners'
  | 'teams'
  | 'defaults'
  | 'executions'

export interface UsageRuntimeSourceView {
  name: UsageRuntimeSourceName | string
  state: UsageRuntimeSourceState
  /** RFC 3339 with offset; empty = the source did not date it. */
  updated_at?: string
  /** Bounded redacted diagnostic, error state only. */
  detail?: string
}

export interface UsageRuntimeRunnerView {
  id: string
  name?: string
  online: boolean
  last_seen?: string
  capacity?: number
  active?: number
}

/** Exact live member fact (TeamSnapshot.member), verbatim from
 * /api/status; carries no credential fields by construction. */
export interface UsageRuntimeMemberLiveFact {
  id: string
  role: string
  state: string
  activity?: string
  elapsed_seconds: number
  idle_seconds: number
  tool_active: boolean
  context_bytes: number
  rotations: number
  /** Only a Team-proven observation; absent = unknown. */
  model?: string
  provider?: string
}

/** Effective current-config tier that contributed the member default. */
export type UsageRuntimeTier =
  | 'identity'
  | 'project'
  | 'runner'
  | 'global'

/** Live member fact joined with the admin-only attributions. Every joined
 * field empty = unproven, never guessed. */
export interface UsageRuntimeMemberView extends UsageRuntimeMemberLiveFact {
  default?: string
  default_tier?: UsageRuntimeTier
  credential_id?: string
  /** known (no reason) | unknown + exactly one fixed reason. */
  credential_state?: string
  credential_reason?: string
  plan_id?: string
}

export interface UsageRuntimeTeamView {
  project: string
  issue: string
  title?: string
  stage?: string
  runner_id?: string
  runner_name?: string
  waiting: boolean
  started: boolean
  /** Exact live team snapshot (session, members, timing) verbatim. */
  snapshot?: TeamSnapshotView
  members: UsageRuntimeMemberView[]
}

/** Evidence-stated failure class of one archived execution; empty = the
 * record proves no failure class (missing evidence is never inferred). */
export type UsageRuntimeFailureClass =
  | 'rate_limited'
  | 'quota_exhausted'
  | 'auth_failed'
  | 'timeout'
  | 'error'
  | 'cooldown_skipped'

/** One recent archived execution: exactly one validated CredentialSelection
 * record (one launch/call identity — retries stay inside it and are never
 * shown as a second switch), plus the #1196 plan citation and the failure
 * class the record's own evidence states. Switch/skip/outcome/locator and
 * the RequestKeys that anchor its requests all stay inside `selection`. */
export interface UsageRuntimeExecutionView {
  selection: CredentialSelectionView
  plan_id?: string
  plan_name?: string
  failure_class?: UsageRuntimeFailureClass
}

export interface UsageRuntimeReportView {
  generated: string
  sources: UsageRuntimeSourceView[]
  runners: UsageRuntimeRunnerView[]
  teams: UsageRuntimeTeamView[]
  executions: UsageRuntimeExecutionView[]
  gaps?: UsageGapView[]
}

// ---- Locally mirrored shapes (kept byte-compatible with the protocol
// JSON; the shared usage contract lives in usageContract.ts) ----

export interface TeamSnapshotView {
  session?: string
  instance?: string
  used_seconds: number
  limit_seconds: number
  paused: boolean
  watchdog_seconds: number
  rotate_bytes: number
  members: UsageRuntimeMemberLiveFact[]
}

/** Mirror of protocol.CredentialSelection (admin-only). */
export interface CredentialSelectionView {
  source: string
  id?: string
  launch: {
    session?: string
    member?: string
    delegation?: number
    launch?: number
    attempt?: number
    instance?: string
  }
  kind: string
  candidate_position: number
  credential: Record<string, unknown>
  cli?: string
  provider?: string
  model?: string
  skipped?: { position: number; reason?: string }[]
  previous_provider?: string
  previous_model?: string
  switch_reason?: string
  outcome: string
  project?: string
  issue?: string
  device?: string
  record_channel?: string
  record_conversation?: string
  record_key?: string
  requests?: number
  reported?: number
  true_zero?: number
  missing?: number
  occurred_at?: string
  request_keys?: string[]
}

// ---- Locate contract (request evidence only) ----
//
// A member or an execution locates its usage details strictly through the
// existing /api/usage dimensions (project, issue, session, role, cli,
// provider, model, and the admin-only credential filter) plus the
// per-request identity: the execution's selection.request_keys cite
// usage.Fact.Key() values, and the client keeps only details whose fact
// key appears there. No new backend filter, no launch-id/time-range
// inference.
export interface UsageRuntimeLocate {
  project?: string
  issue?: string
  session?: string
  role?: string
  cli?: string
  provider?: string
  model?: string
  /** Admin-only credential filter (/api/usage `credential=`). */
  credential?: string
  /** usage.Fact.Key() values the execution itself anchors. */
  requestKeys?: string[]
}
