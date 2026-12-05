import type { ApiFailure } from '@/lib/api-error'
import { getJson } from '@/lib/http'

/** `GET /api/v1/stats?range=7d|30d` payload (docs/contracts/daemon-api.openapi.yaml). */
export const STATS_PATH = '/api/v1/stats'

/** Ranges the daemon accepts (anything else answers 400 invalid_range). */
export const STATS_RANGES = ['7d', '30d'] as const
export type StatsRange = (typeof STATS_RANGES)[number]

export interface RepoUsage {
  repo: string
  /** OpenAPI enum: lead | worker | reviewer. */
  role: UsageRole
  backend: string
  model: string
  tokens_in: number
  tokens_out: number
  duration_ms: number
}

export type UsageRole = 'lead' | 'worker' | 'reviewer'

function isUsageRole(value: unknown): value is UsageRole {
  return value === 'lead' || value === 'worker' || value === 'reviewer'
}

export interface StatsMetrics {
  from: string
  /** Merged tasks inside the window; denominates the two rates below. */
  throughput: number
  no_intervention_rate: number
  /** null when no agent time was recorded in the window (not a zero). */
  human_wait_to_agent_ratio: number | null
  human_wait_ms: number
  agent_duration_ms: number
  average_review_rounds: number
  /** Measured worker share of token usage; null when no usage was recorded. */
  worker_token_share: number | null
  usage: RepoUsage[]
}

export interface StatsSnapshot {
  range: StatsRange
  stats: StatsMetrics
}

/** Distinct cache entry per window: the two ranges never clobber each other. */
export function statsQueryKey(range: StatsRange) {
  return ['stats', range] as const
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value)
}

/** int64 fields (counts and durations) must arrive as integers. */
function isInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value)
}

function isRepoUsage(value: unknown): value is RepoUsage {
  if (typeof value !== 'object' || value === null) return false
  const row = value as Partial<RepoUsage>
  return (
    typeof row.repo === 'string' &&
    isUsageRole(row.role) &&
    typeof row.backend === 'string' &&
    typeof row.model === 'string' &&
    isInteger(row.tokens_in) &&
    isInteger(row.tokens_out) &&
    isInteger(row.duration_ms)
  )
}

/** Measured worker share is a bounded fraction: null or a finite [0, 1]. */
function isWorkerShare(value: unknown): boolean {
  return value === null || (isFiniteNumber(value) && value >= 0 && value <= 1)
}

function isStatsMetrics(value: unknown): value is StatsMetrics {
  if (typeof value !== 'object' || value === null) return false
  const stats = value as Partial<StatsMetrics>
  return (
    typeof stats.from === 'string' &&
    isInteger(stats.throughput) &&
    isFiniteNumber(stats.no_intervention_rate) &&
    (stats.human_wait_to_agent_ratio === null || isFiniteNumber(stats.human_wait_to_agent_ratio)) &&
    isInteger(stats.human_wait_ms) &&
    isInteger(stats.agent_duration_ms) &&
    isFiniteNumber(stats.average_review_rounds) &&
    isWorkerShare(stats.worker_token_share) &&
    Array.isArray(stats.usage) &&
    stats.usage.every(isRepoUsage)
  )
}

/**
 * Validate the actual snapshot shape and the daemon's echoed range: a
 * cached or misrouted response for the other window must never render as
 * this one. An empty usage array is a valid, meaningful shape.
 */
export function isStatsSnapshot(value: unknown, range: StatsRange): value is StatsSnapshot {
  if (typeof value !== 'object' || value === null) return false
  const snapshot = value as Partial<StatsSnapshot>
  return snapshot.range === range && isStatsMetrics(snapshot.stats)
}

/** Fetch one rolling-window stats snapshot; shape/range violations are bounded failures. */
export async function fetchStats(
  range: StatsRange,
  token: string,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<StatsSnapshot> {
  // `range` is a closed union, so it needs no URL encoding.
  const snapshot = await getJson<unknown>({ token, path: `${STATS_PATH}?range=${range}`, fetchImpl, signal })
  if (!isStatsSnapshot(snapshot, range)) {
    throw {
      kind: 'malformed',
      status: 200,
      message: 'The stats snapshot was missing required fields or the wrong window.',
    } satisfies ApiFailure
  }
  return snapshot
}
