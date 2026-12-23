// Cross-entry locate helpers emitted by the replay view (issue #646).
// Fields follow the shared LogLocate contract; digest/delegation/to are the
// additive keys agreed with the logs owner (the cast bridges the wave).
import type { OpsLocateTarget } from '../ops/contracts'
import type { LogLocate, UsageLocate } from '../ops/locate'

export type ReplayLogLocate = LogLocate & { digest?: string; delegation?: number; to?: string }

export function logTarget(project: string, issue: string, patch: ReplayLogLocate): OpsLocateTarget {
  // The runtime object carries the agreed keys (digest/delegation); the
  // cast only bridges the wave boundary until locate.ts exposes them.
  return { view: 'logs', locate: { project, issue, ...patch } as LogLocate }
}

export function usageTarget(project: string, issue: string, patch: UsageLocate = {}): OpsLocateTarget {
  return { view: 'usage', locate: { project, issue, ...patch } }
}
