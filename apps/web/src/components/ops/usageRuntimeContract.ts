import type { UsageGapView } from './usageContract'

// Mirror of the admin-only runtime projection (protocol.UsageRuntimeReport).
// See apps/internal/protocol/runtime_usage.go for the authoritative semantics:
// live facts / current-config defaults / recent archived executions never
// merge; actual-vs-default is a CURRENT comparison, never back-dated;
// unknown is never filled in; the whole surface is admin-only.

/** Freshness verdict of one independent source. */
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
  defaults?: UsageRuntimeDefaultView[]
  defaults_reported_at?: string
}

export interface CredentialRefView {
  state: string
  id?: string
  subject?: string
  reason?: string
}

export interface UsageRuntimeDefaultView {
  scope: string
  role: string
  project?: string
  identity?: string
  tier?: UsageRuntimeTier
  candidates?: (Pick<CredentialSelectionView, 'cli' | 'provider' | 'model' | 'credential'> & {
    position: number
    plan_id?: string
    plan_name?: string
  })[]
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
  cli?: string
  default?: string
  default_tier?: UsageRuntimeTier
  credential_id?: string
  /** known (no reason) | unknown + exactly one fixed reason. */
  credential_state?: string
  credential_reason?: string
  plan_id?: string
  plan_name?: string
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
  reported_at?: string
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

/** A recent execution with its final observed selection and original attempts. */
export interface UsageRuntimeExecutionView {
  selection: CredentialSelectionView
  attempts?: CredentialSelectionView[]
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
  credential: CredentialRefView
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

export function isCredentialSelection(raw: unknown): raw is CredentialSelectionView {
  const selection = raw as Partial<CredentialSelectionView> | null
  return Boolean(selection && typeof selection.source === 'string' &&
    selection.launch && typeof selection.launch === 'object' &&
    selection.credential && typeof selection.credential.state === 'string' &&
    typeof selection.kind === 'string' && typeof selection.candidate_position === 'number' &&
    typeof selection.outcome === 'string' &&
    (selection.skipped == null || (Array.isArray(selection.skipped) &&
      selection.skipped.every((skip) => skip && typeof skip.position === 'number'))) &&
    (selection.request_keys == null || (Array.isArray(selection.request_keys) &&
      selection.request_keys.every((key) => typeof key === 'string'))))
}
