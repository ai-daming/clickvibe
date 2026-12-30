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
//    (缺报) — never as unavailable, never as ready. 缺报, unknown and
//    known unavailable are three distinct buckets and are never folded
//    together: a CLI is only "known unavailable" when every online Runner
//    explicitly reported it unavailable (zero unknown, zero 缺报).
//  - Within a reported list, a CLI absent from the list stays unknown;
//    state 'available' counts as observed available, 'unavailable' as known
//    unavailable, 'unknown' as unknown.
//  - The model catalog is per CLI. Model counts follow the same online
//    Runner: a model is only counted "CLI 在线可用且已上报" when THAT SAME
//    Runner reports the CLI 'available' AND lists the model in its catalog.
//    A Runner that lists the model without reporting the CLI available is
//    counted separately (never cross-counted into the available number), as
//    is a Runner reporting the CLI available without listing the model.
//  - This is observational availability only (#1079 facts). It is NOT
//    pre-save capability validation: no such endpoint exists (see
//    api/team.ts). The final save-time verdict belongs to the Server (#1082).

import type { RunnerStatusView } from '../../api/types'

// Trusted CLI identifiers (protocol validCLIToolName).
export const TRUSTED_CLIS = ['claude', 'codex', 'pi'] as const

export interface CLIObservationSummary {
  id: string
  // Online Runners whose reported cli_tools observation says
  // available / unavailable.
  available: number
  unavailable: number
  // Online Runners that reported a cli_tools list but no concluded state
  // for this CLI: an explicit 'unknown' entry or absence from the list.
  unknown: number
  // Online Runners that did not report a cli_tools list at all (缺报).
  // Tracked apart from unknown: silence is not a conclusion.
  notReported: number
}

// Per-model observation counts for one CLI, each bucket restricted to the
// SAME online Runner's CLI state and its own catalog (no cross-counting).
export interface ModelObservationSummary {
  model: string
  // Runners reporting this CLI 'available' AND listing the model.
  cliAvailableListed: number
  // Runners listing the model without reporting the CLI 'available'
  // (unavailable, unknown, or a reported list without this CLI).
  listedCLINotAvailable: number
  // Runners reporting this CLI 'available' but not listing the model
  // (no catalog entry for the CLI, or the model absent from it).
  cliAvailableNotListed: number
}

export interface CLICatalogSummary {
  cli: string
  // Sorted union of observed model names across online Runners (raw
  // #1079 facts; the UI filters unsaveable names out of new options).
  models: string[]
  // Per-model same-runner counts, same order as models.
  entries: ModelObservationSummary[]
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

type CLIRunnerState = 'available' | 'unavailable' | 'unknown' | 'not-reported'

interface RunnerFacts {
  // False when this Runner reported no cli_tools list at all (缺报);
  // an explicit empty list still counts as reported (states stay empty).
  cliListReported: boolean
  states: Map<string, Exclude<CLIRunnerState, 'not-reported'>>
  catalog: Map<string, Set<string>>
}

// True only when every online Runner explicitly reported the CLI
// unavailable — no unknown, no 缺报 remains.
export function cliKnownUnavailable(s: CLIObservationSummary): boolean {
  return s.available === 0 && s.unavailable > 0 && s.unknown === 0 && s.notReported === 0
}

export function aggregateCLIObservations(
  runners: RunnerStatusView[],
): CLIObservationAggregate {
  const summaries = new Map<string, CLIObservationSummary>()
  const ensure = (id: string): CLIObservationSummary => {
    let s = summaries.get(id)
    if (!s) {
      s = { id, available: 0, unavailable: 0, unknown: 0, notReported: 0 }
      summaries.set(id, s)
    }
    return s
  }
  for (const id of TRUSTED_CLIS) ensure(id)

  const catalogModels = new Map<string, Set<string>>()
  const perRunner: RunnerFacts[] = []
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
    if (!caps) {
      // No capabilities block at all: a 缺报 Runner for every CLI.
      perRunner.push({ cliListReported: false, states: new Map(), catalog: new Map() })
      continue
    }

    const facts: RunnerFacts = { cliListReported: false, states: new Map(), catalog: new Map() }

    if (Array.isArray(caps.cli_tools)) {
      facts.cliListReported = true
      aggregate.cliObserved = true
      const seen = new Set<string>()
      for (const tool of caps.cli_tools) {
        if (typeof tool?.name !== 'string' || tool.name === '' || seen.has(tool.name)) continue
        seen.add(tool.name)
        const summary = ensure(tool.name)
        if (tool.state === 'available') {
          summary.available += 1
          facts.states.set(tool.name, 'available')
        } else if (tool.state === 'unavailable') {
          summary.unavailable += 1
          facts.states.set(tool.name, 'unavailable')
        } else {
          summary.unknown += 1
          facts.states.set(tool.name, 'unknown')
        }
      }
      // A trusted CLI absent from a reported list stays unknown, never
      // inferred available or unavailable.
      for (const id of TRUSTED_CLIS) {
        if (!seen.has(id)) {
          ensure(id).unknown += 1
          facts.states.set(id, 'unknown')
        }
      }
    }

    if (Array.isArray(caps.model_catalog)) {
      aggregate.catalogObserved = true
      const seen = new Set<string>()
      for (const entry of caps.model_catalog) {
        if (typeof entry?.cli !== 'string' || entry.cli === '' || seen.has(entry.cli)) continue
        seen.add(entry.cli)
        const models = facts.catalog.get(entry.cli) ?? new Set<string>()
        if (Array.isArray(entry.models)) {
          for (const m of entry.models) {
            if (typeof m === 'string' && m !== '') models.add(m)
          }
        }
        facts.catalog.set(entry.cli, models)
        let global = catalogModels.get(entry.cli)
        if (!global) {
          global = new Set<string>()
          catalogModels.set(entry.cli, global)
        }
        for (const m of models) global.add(m)
      }
    }

    perRunner.push(facts)
  }

  // 缺报: online Runners with no cli_tools report at all (missing
  // capabilities block included) count against every CLI's notReported.
  const notReportedRunners = perRunner.filter((f) => !f.cliListReported).length
  if (notReportedRunners > 0) {
    for (const s of summaries.values()) s.notReported += notReportedRunners
  }

  // Per-model same-runner counts: a model is "CLI 在线可用且已上报" only
  // when that same Runner reports the CLI available and lists the model.
  for (const [cli, models] of catalogModels) {
    const entries = [...models].sort().map((model) => {
      let cliAvailableListed = 0
      let listedCLINotAvailable = 0
      let cliAvailableNotListed = 0
      for (const facts of perRunner) {
        const state: CLIRunnerState =
          facts.states.get(cli) ??
          (facts.cliListReported ? 'unknown' : 'not-reported')
        const listed = facts.catalog.get(cli)?.has(model) ?? false
        if (listed) {
          if (state === 'available') cliAvailableListed += 1
          else listedCLINotAvailable += 1
        } else if (state === 'available') {
          cliAvailableNotListed += 1
        }
      }
      return { model, cliAvailableListed, listedCLINotAvailable, cliAvailableNotListed }
    })
    aggregate.catalog.push({ cli, models: entries.map((e) => e.model), entries })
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

  aggregate.catalog.sort((a, b) => (a.cli < b.cli ? -1 : a.cli > b.cli ? 1 : 0))
  return aggregate
}
