// #1087 model-only helpers for IdentityModelFields. Browser-side mirrors of
// the Go wire shape checks in apps/internal/protocol/identity.go
// (ValidIdentityCLI / ValidIdentityModel / ValidIdentityEffort) so the user
// sees the same shape refusal the Server applies at save time — clearly
// labelled shape-only, never capability validation: whether a Runner
// actually offers a CLI, model or effort level is a dispatch-time capability
// question this module deliberately leaves out. Also aggregates the only
// availability fact the console actually has: provider-level model-login
// observations (protocol.RunnerCapabilities.model_logins, ids fixed to
// zhipu/openai/anthropic) from online Runners. These are login states of
// providers, NOT verified CLI/model pairs, and the Server exposes no
// capability validation endpoint and no project fallback-model endpoint
// (see api/team.ts header) — callers must not present this as pair
// availability.

import type { RunnerStatusView } from '../../api/types'

// Mirrors protocol.ValidIdentityCLI: ^[a-z0-9][a-z0-9._-]{0,63}$.
const CLI_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/

export function validIdentityCLI(s: string): boolean {
  return CLI_RE.test(s)
}

// Mirrors protocol.ValidIdentityModel: at most one '/', each part
// ^[A-Za-z0-9][A-Za-z0-9._-]*$, whole token at most 128 bytes.
export function validIdentityModel(s: string): boolean {
  if (s === '' || s.length > 128) return false
  const parts = s.split('/')
  if (parts.length > 2) return false
  return parts.every(
    (p) => p !== '' && /^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(p),
  )
}

// Mirrors protocol.ValidIdentityEffort: ^[a-z][a-z0-9_-]{0,63}$.
export function validIdentityEffort(s: string): boolean {
  return /^[a-z][a-z0-9_-]{0,63}$/.test(s)
}

// The fixed public provider id set (protocol/runner_capabilities.go).
export const PROVIDER_IDS = ['zhipu', 'openai', 'anthropic'] as const
export type ProviderID = (typeof PROVIDER_IDS)[number]

export interface ProviderLoginSummary {
  id: ProviderID
  // Online Runners whose latest observation says ready / unavailable.
  ready: number
  unavailable: number
  // Online Runners that reported no state for this provider (missing
  // capabilities block, unknown observation or an id outside the fixed
  // set). Unknown is never folded into ready or unavailable.
  unknown: number
}

export interface ProviderLoginAggregate {
  providers: ProviderLoginSummary[]
  // True when at least one ONLINE Runner reported a capabilities block with
  // a model_logins list at all. False means no online Runner reported any
  // login observation (legacy Runner/Server) — every provider stays unknown
  // and the UI must say the data is unavailable, never count zeros as facts.
  observed: boolean
}

// Aggregate provider-level login observations across online Runners only.
// Offline Runners are skipped entirely: their (absent) capabilities are
// never presented as current facts, matching RunnerCapabilitiesPanel.
export function aggregateProviderLogins(
  runners: RunnerStatusView[],
): ProviderLoginAggregate {
  const aggregate: ProviderLoginAggregate = {
    providers: PROVIDER_IDS.map((id) => ({
      id,
      ready: 0,
      unavailable: 0,
      unknown: 0,
    })),
    observed: false,
  }
  const byId = new Map(aggregate.providers.map((p) => [p.id, p]))
  for (const runner of runners) {
    if (!runner.online) continue
    const logins = runner.capabilities?.model_logins
    if (!Array.isArray(logins)) continue
    aggregate.observed = true
    const seen = new Set<string>()
    for (const login of logins) {
      if (!(PROVIDER_IDS as readonly string[]).includes(login.id)) continue
      const summary = byId.get(login.id as ProviderID)!
      if (seen.has(login.id)) continue
      seen.add(login.id)
      if (login.state === 'ready') summary.ready += 1
      else if (login.state === 'unavailable') summary.unavailable += 1
      else summary.unknown += 1
    }
    // Providers absent from a reported list stay unknown, never inferred.
    for (const [id, summary] of byId) {
      if (!seen.has(id)) summary.unknown += 1
    }
  }
  return aggregate
}
