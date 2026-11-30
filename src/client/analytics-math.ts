/**
 * #196 cross-node stats aggregation over the contract `Stats` payload.
 *
 * Rules (per contract /stats description): rates come from RAW numerators and
 * denominators — never averaged from per-node ratios. Daily counts are summed
 * by UTC date across nodes. Costs keep "unknown" (null pricing) strictly
 * distinct from a known zero. Nodes that failed or are offline are reported
 * separately and excluded from totals, and the aggregate is flagged partial.
 */

export interface StatsWindow {
  from: string
  to: string
  days: number
}

export interface DailyThroughput {
  date: string
  merged: number
  completed: number
}

export interface NodeSlotStat {
  node_id: string
  slot_used_seconds: number
  capacity_slot_seconds: number
  avg_slot_util: number | null
}

export interface BreakdownEntry {
  phase: string
  role: string
  backend: string
  model: string
  input_tokens: number
  output_tokens: number
  cache_tokens: number
  cost_usd?: number | null
  /** True when the group contributed at least one known-cost entry. */
  cost_known?: boolean
  /** Entries inside the group whose pricing is unknown. */
  cost_unknown_entries?: number
}

export interface StatsPayload {
  range?: string
  window?: StatsWindow
  human_machine?: { human_wait_seconds?: number; machine_run_seconds?: number; ratio?: number | null }
  throughput?: {
    merged_count?: number
    completed_count?: number
    days?: number
    per_day?: number | null
    daily?: DailyThroughput[]
  }
  lead_time?: { total_seconds?: number; sample_count?: number; avg_seconds?: number | null }
  review?: {
    total_rounds?: number
    reviewed_count?: number
    first_pass_count?: number
    first_pass_rate?: number | null
    avg_rounds?: number | null
  }
  blocked?: { reason_counts?: Record<string, number> }
  nodes?: NodeSlotStat[]
  breakdown?: BreakdownEntry[]
  cost?: { known_usd?: number; known_count?: number; unknown_count?: number }
}

export type NodeStatsOutcome =
  | { node_id: string; status: 'ok'; stats: StatsPayload }
  | { node_id: string; status: 'failed'; error: string }
  | { node_id: string; status: 'offline' }

/** Basic shape validation: malformed / upstream-mismatched payloads must never silently read as complete zeros. */
export function validateStatsPayload(stats: unknown, expectedRange: '7d' | '30d'): string | null {
  if (typeof stats !== 'object' || stats === null || Array.isArray(stats)) return 'stats payload is not an object'
  const s = stats as StatsPayload
  if (s.range !== expectedRange) return `stats range '${String(s.range)}' does not match requested '${expectedRange}'`
  if (typeof s.window !== 'object' || s.window === null || typeof s.window.days !== 'number') {
    return 'stats window missing or malformed'
  }
  const days = s.window.days
  if (expectedRange === '7d' && days !== 7) return `window days ${days} does not match 7d range`
  if (expectedRange === '30d' && days !== 30) return `window days ${days} does not match 30d range`
  if (typeof s.window.from !== 'string' || typeof s.window.to !== 'string') return 'stats window bounds missing'
  // from/to must be real UTC window bounds: parseable timestamps, explicitly
  // UTC, aligned to UTC day boundaries, with duration exactly days * 86400000.
  const fromRaw = s.window.from
  const toRaw = s.window.to
  if (!fromRaw.endsWith('Z') || !toRaw.endsWith('Z')) return 'window bounds must be UTC (Z) timestamps'
  const fromMs = Date.parse(fromRaw)
  const toMs = Date.parse(toRaw)
  if (!Number.isFinite(fromMs) || !Number.isFinite(toMs)) return 'window bounds are not valid timestamps'
  const aligned = (ms: number) => {
    const d = new Date(ms)
    return d.getUTCHours() === 0 && d.getUTCMinutes() === 0 && d.getUTCSeconds() === 0 && d.getUTCMilliseconds() === 0
  }
  if (!aligned(fromMs) || !aligned(toMs)) return 'window bounds must align to UTC day boundaries'
  if (toMs - fromMs !== days * 86_400_000) return 'window duration does not equal days × 24h'
  if (typeof s.human_machine !== 'object' || s.human_machine === null) return 'human_machine missing'
  if (typeof s.throughput !== 'object' || s.throughput === null) return 'throughput missing'
  if (typeof s.throughput.merged_count !== 'number' || typeof s.throughput.completed_count !== 'number') {
    return 'throughput counts missing'
  }
  if (typeof s.lead_time !== 'object' || s.lead_time === null || typeof s.lead_time.sample_count !== 'number') {
    return 'lead_time missing or malformed'
  }
  if (typeof s.review !== 'object' || s.review === null || typeof s.review.reviewed_count !== 'number') {
    return 'review missing or malformed'
  }
  if (typeof s.blocked !== 'object' || s.blocked === null || typeof s.blocked.reason_counts !== 'object') {
    return 'blocked missing or malformed'
  }
  if (!Array.isArray(s.nodes) || !Array.isArray(s.breakdown)) return 'nodes/breakdown missing'
  if (typeof s.cost !== 'object' || s.cost === null || typeof s.cost.known_count !== 'number') {
    return 'cost missing or malformed'
  }
  return null
}

export interface AggregatedStats {
  included: string[]
  failed: Array<{ node_id: string; error: string }>
  offline: string[]
  partial: boolean
  window: StatsWindow | null
  human_machine: { human_wait_seconds: number; machine_run_seconds: number; ratio: number | null }
  throughput: {
    merged_count: number
    completed_count: number
    days: number
    per_day: number | null
    daily: DailyThroughput[]
  }
  lead_time: { total_seconds: number; sample_count: number; avg_seconds: number | null }
  review: {
    total_rounds: number
    reviewed_count: number
    first_pass_count: number
    first_pass_rate: number | null
    avg_rounds: number | null
  }
  blocked: { reason_counts: Record<string, number> }
  nodes: NodeSlotStat[]
  utilization: { used: number; capacity: number; ratio: number | null }
  breakdown: BreakdownEntry[]
  cost: { known_usd: number; known_count: number; unknown_count: number }
}

function num(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : 0
}

function ratioOf(numerator: number, denominator: number): number | null {
  return denominator > 0 ? numerator / denominator : null
}

export function aggregateNodeStats(outcomes: NodeStatsOutcome[], expectedRange: '7d' | '30d'): AggregatedStats {
  const included: string[] = []
  const failed: Array<{ node_id: string; error: string }> = []
  const offline: string[] = []
  const validated: Array<Extract<NodeStatsOutcome, { status: 'ok' }>> = []
  // Exact UTC window prefilter: only the FIRST valid node's from/to/days is
  // the reference; any other payload with a shifted window never enters the
  // accumulation loop at all.
  let referenceWindow: StatsWindow | null = null
  for (const o of outcomes) {
    if (o.status === 'ok') {
      const problem = validateStatsPayload(o.stats, expectedRange)
      if (problem) {
        failed.push({ node_id: o.node_id, error: problem })
        continue
      }
      const win = o.stats.window as StatsWindow
      // Bounds compared as exact parsed UTC times (equivalent spellings of
      // the same instant are allowed); days must match the reference too.
      const sameInstant = (a: string, b: string) => Date.parse(a) === Date.parse(b)
      if (referenceWindow === null) {
        referenceWindow = win
      } else if (
        !sameInstant(referenceWindow.from, win.from) ||
        !sameInstant(referenceWindow.to, win.to) ||
        referenceWindow.days !== win.days
      ) {
        failed.push({ node_id: o.node_id, error: 'stats window does not match the aggregated UTC window' })
        continue
      }
      included.push(o.node_id)
      validated.push(o)
    } else if (o.status === 'offline') offline.push(o.node_id)
    else failed.push({ node_id: o.node_id, error: o.error })
  }
  const ok = validated

  // Window days come from the validated shared reference window, never from
  // arbitrary upstream per-node metric fields.
  let humanWait = 0
  let machineRun = 0
  let merged = 0
  let completed = 0
  let days = referenceWindow ? referenceWindow.days : 0
  let leadSeconds = 0
  let leadSamples = 0
  let rounds = 0
  let reviewed = 0
  let firstPass = 0
  let knownUsd = 0
  let knownCount = 0
  let unknownCount = 0
  const daily = new Map<string, DailyThroughput>()
  const reasons = new Map<string, number>()
  const slots: NodeSlotStat[] = []
  const breakdown = new Map<string, BreakdownEntry & { _knownCost: number; _unknown: number; _knownCount: number }>()

  for (const o of ok) {
    const s = o.stats
    humanWait += num(s.human_machine?.human_wait_seconds)
    machineRun += num(s.human_machine?.machine_run_seconds)
    merged += num(s.throughput?.merged_count)
    completed += num(s.throughput?.completed_count)
    for (const d of s.throughput?.daily ?? []) {
      const acc = daily.get(d.date) ?? { date: d.date, merged: 0, completed: 0 }
      acc.merged += num(d.merged)
      acc.completed += num(d.completed)
      daily.set(d.date, acc)
    }
    leadSeconds += num(s.lead_time?.total_seconds)
    leadSamples += num(s.lead_time?.sample_count)
    rounds += num(s.review?.total_rounds)
    reviewed += num(s.review?.reviewed_count)
    firstPass += num(s.review?.first_pass_count)
    for (const [reason, count] of Object.entries(s.blocked?.reason_counts ?? {})) {
      reasons.set(reason, (reasons.get(reason) ?? 0) + num(count))
    }
    for (const n of s.nodes ?? []) {
      const used = num(n.slot_used_seconds)
      const capacity = num(n.capacity_slot_seconds)
      slots.push({
        node_id: n.node_id,
        slot_used_seconds: used,
        capacity_slot_seconds: capacity,
        // Always recompute from raw used/capacity, never the returned ratio.
        avg_slot_util: ratioOf(used, capacity),
      })
    }
    for (const b of s.breakdown ?? []) {
      const key = `${b.phase}|${b.role}|${b.backend}|${b.model}`
      const acc = breakdown.get(key) ?? {
        ...b,
        input_tokens: 0,
        output_tokens: 0,
        cache_tokens: 0,
        cost_usd: null,
        _knownCost: 0,
        _unknown: 0,
        _knownCount: 0,
      }
      acc.input_tokens += num(b.input_tokens)
      acc.output_tokens += num(b.output_tokens)
      acc.cache_tokens += num(b.cache_tokens)
      if (typeof b.cost_usd === 'number' && Number.isFinite(b.cost_usd)) {
        acc._knownCost += b.cost_usd
        acc._knownCount += 1
      } else acc._unknown += 1
      breakdown.set(key, acc)
    }
    knownUsd += num(s.cost?.known_usd)
    knownCount += num(s.cost?.known_count)
    unknownCount += num(s.cost?.unknown_count)
  }

  const grouped: BreakdownEntry[] = [...breakdown.values()].map((b) => ({
    phase: b.phase,
    role: b.role,
    backend: b.backend,
    model: b.model,
    input_tokens: b.input_tokens,
    output_tokens: b.output_tokens,
    cache_tokens: b.cache_tokens,
    // Mixed groups keep the summed known subtotal (known zero + null stays a
    // known subtotal, e.g. $0.00) with the unknown entries counted separately.
    cost_usd: b._knownCount > 0 ? b._knownCost : b._unknown > 0 ? null : 0,
    cost_known: b._knownCount > 0,
    cost_unknown_entries: b._unknown,
  }))
  const used = slots.reduce((sum, n) => sum + n.slot_used_seconds, 0)
  const capacity = slots.reduce((sum, n) => sum + n.capacity_slot_seconds, 0)

  return {
    included,
    failed,
    offline,
    partial: failed.length + offline.length > 0,
    window: referenceWindow,
    human_machine: {
      human_wait_seconds: humanWait,
      machine_run_seconds: machineRun,
      ratio: ratioOf(humanWait, machineRun),
    },
    throughput: {
      merged_count: merged,
      completed_count: completed,
      days,
      // #192 emits per_day from completed_count: aggregate the same way.
      per_day: days > 0 ? completed / days : null,
      daily: [...daily.values()].sort((a, b) => a.date.localeCompare(b.date)),
    },
    lead_time: {
      total_seconds: leadSeconds,
      sample_count: leadSamples,
      avg_seconds: ratioOf(leadSeconds, leadSamples),
    },
    review: {
      total_rounds: rounds,
      reviewed_count: reviewed,
      first_pass_count: firstPass,
      first_pass_rate: ratioOf(firstPass, reviewed),
      avg_rounds: ratioOf(rounds, reviewed),
    },
    blocked: { reason_counts: Object.fromEntries([...reasons.entries()].sort(([a], [b]) => a.localeCompare(b))) },
    nodes: slots,
    utilization: { used, capacity, ratio: ratioOf(used, capacity) },
    breakdown: grouped,
    cost: { known_usd: knownUsd, known_count: knownCount, unknown_count: unknownCount },
  }
}

/** Human-readable seconds, e.g. 39600 → "11.0h". */
export function formatSeconds(seconds: number | null): string {
  if (seconds === null || !Number.isFinite(seconds)) return '—'
  if (seconds < 60) return `${Math.round(seconds)}s`
  if (seconds < 3600) return `${(seconds / 60).toFixed(1)}m`
  if (seconds < 86400) return `${(seconds / 3600).toFixed(1)}h`
  return `${(seconds / 86400).toFixed(1)}d`
}
