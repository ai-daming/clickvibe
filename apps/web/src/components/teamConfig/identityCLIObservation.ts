// #1087 aggregation of the real #1079 CLI / model-catalog observations from
// GET /api/status runners (mirrors protocol.RunnerCapabilities.cli_tools /
// model_catalog and their contracts in
// apps/internal/protocol/runner_cli_capabilities.go). This replaces the
// earlier provider-level login speculation with the actual "Agent CLI 工具 →
// 模型" two-level observation.
//
// Observation semantics (stated once, used everywhere below):
//  - Only ONLINE Runners count. Offline Runners' last-reported blocks are
//    never presented as current facts (matching RunnerCapabilitiesPanel).
//  - An absent cli_tools / model_catalog list reads as NOT REPORTED
//    (unknown) — never as unavailable, never as ready.
//  - Within a reported list, a CLI absent from the list stays unknown;
//    state 'available' counts as observed available, 'unavailable' as known
//    unavailable, 'unknown' as unknown. Missing/unknown and known
//    unavailable are kept apart and never folded together.
//  - The model catalog is per CLI: a present entry lists observed models; a
//    present entry with an empty/absent models list reads as "no models
//    observed", distinct from a whole absent catalog. Models are a union
//    across online Runners; the count of Runners reporting is not folded
//    into the model list.
//  - This is observational availability only. It is NOT pre-save
//    capability validation: no such endpoint exists (see api/team.ts).

import type { RunnerStatusView } from '../../api/types'

// Trusted CLI identifiers (protocol validCLIToolName).
export const TRUSTED_CLIS = ['claude', 'codex', 'pi'] as const

export interface CLIObservationSummary {
  id: string
  // Online Runners whose reported observation says available / unavailable.
  available: number
  unavailable: number
  // Online Runners that reported a cli_tools list but no concluded state
  // for this CLI: an explicit 'unknown' entry or absence from the list.
  // 缺报 (whole list absent) is tracked at aggregate level instead.
  unknown: number
}

export interface CLICatalogSummary {
  cli: string
  // Sorted union of observed model names across online Runners.
  models: string[]
}

export interface CLIObservationAggregate {
  // True when at least one ONLINE Runner reported a cli_tools list at all.
  // False means no observation arrived (legacy Runner/Server): every CLI
  // stays unknown and the UI must say the data is unavailable, never count
  // zeros as facts.
  cliObserved: boolean
  // True when at least one ONLINE Runner reported a model_catalog list.
  catalogObserved: boolean
  // Number of online Runners seen in /api/status.
  onlineRunners: number
  clis: CLIObservationSummary[]
  catalog: CLICatalogSummary[]
}

export function aggregateCLIObservations(
  runners: RunnerStatusView[],
): CLIObservationAggregate {
  const summaries = new Map<string, CLIObservationSummary>()
  const ensure = (id: string): CLIObservationSummary => {
    let s = summaries.get(id)
    if (!s) {
      s = { id, available: 0, unavailable: 0, unknown: 0 }
      summaries.set(id, s)
    }
    return s
  }
  for (const id of TRUSTED_CLIS) ensure(id)

  const catalogModels = new Map<string, Set<string>>()
  const aggregate: CLIObservationAggregate = {
    cliObserved: false,
    catalogObserved: false,
    onlineRunners: 0,
    clis: [],
    catalog: [],
  }

  for (const runner of runners) {
    if (!runner.online) continue
    aggregate.onlineRunners += 1
    const caps = runner.capabilities
    if (!caps) continue

    if (Array.isArray(caps.cli_tools)) {
      aggregate.cliObserved = true
      const seen = new Set<string>()
      for (const tool of caps.cli_tools) {
        if (typeof tool?.name !== 'string' || tool.name === '' || seen.has(tool.name)) continue
        seen.add(tool.name)
        const summary = ensure(tool.name)
        if (tool.state === 'available') summary.available += 1
        else if (tool.state === 'unavailable') summary.unavailable += 1
        else summary.unknown += 1
      }
      // A trusted CLI absent from a reported list stays unknown, never
      // inferred available or unavailable.
      for (const id of TRUSTED_CLIS) {
        if (!seen.has(id)) ensure(id).unknown += 1
      }
    }

    if (Array.isArray(caps.model_catalog)) {
      aggregate.catalogObserved = true
      const seen = new Set<string>()
      for (const entry of caps.model_catalog) {
        if (typeof entry?.cli !== 'string' || entry.cli === '' || seen.has(entry.cli)) continue
        seen.add(entry.cli)
        const models = catalogModels.get(entry.cli) ?? new Set<string>()
        if (Array.isArray(entry.models)) {
          for (const m of entry.models) {
            if (typeof m === 'string' && m !== '') models.add(m)
          }
        }
        catalogModels.set(entry.cli, models)
      }
    }
  }

  // Trusted CLIs first (fixed order), then any defensively accepted extra
  // reported name, alphabetically.
  aggregate.clis = [...summaries.values()].sort((a, b) => {
    const ai = TRUSTED_CLIS.indexOf(a.id as (typeof TRUSTED_CLIS)[number])
    const bi = TRUSTED_CLIS.indexOf(b.id as (typeof TRUSTED_CLIS)[number])
    if (ai !== -1 && bi !== -1) return ai - bi
    if (ai !== -1) return -1
    if (bi !== -1) return 1
    return a.id < b.id ? -1 : 1
  })

  aggregate.catalog = [...catalogModels.entries()]
    .map(([cli, models]) => ({ cli, models: [...models].sort() }))
    .sort((a, b) => (a.cli < b.cli ? -1 : a.cli > b.cli ? 1 : 0))
  return aggregate
}
