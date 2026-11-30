import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { aggregateNodeStats, type NodeStatsOutcome, type StatsPayload } from '../src/client/analytics-math.ts'

function statsFor(nodeId: string, overrides: Partial<StatsPayload>): NodeStatsOutcome {
  const base: StatsPayload = {
    range: '7d',
    window: { from: '2026-02-07T00:00:00Z', to: '2026-02-14T00:00:00Z', days: 7 },
    human_machine: { human_wait_seconds: 0, machine_run_seconds: 0, ratio: null },
    throughput: { merged_count: 0, completed_count: 0, days: 7, per_day: null, daily: [] },
    lead_time: { total_seconds: 0, sample_count: 0, avg_seconds: null },
    review: { total_rounds: 0, reviewed_count: 0, first_pass_count: 0, first_pass_rate: null, avg_rounds: null },
    blocked: { reason_counts: {} },
    nodes: [],
    breakdown: [],
    cost: { known_usd: 0, known_count: 0, unknown_count: 0 },
    ...overrides,
  }
  return { node_id: nodeId, status: 'ok', stats: base }
}

describe('cross-node stats aggregation (#196)', () => {
  it('weights ratios from raw numerators/denominators across two very different sample sizes', () => {
    // Node A: 10 reviewed tasks, 20 rounds, 4 first-pass.
    // Node B: 2 reviewed tasks, 2 rounds, 2 first-pass.
    const agg = aggregateNodeStats(
      [
        statsFor('a', {
          review: { total_rounds: 20, reviewed_count: 10, first_pass_count: 4, first_pass_rate: 0.4, avg_rounds: 2.0 },
          lead_time: { total_seconds: 360_000, sample_count: 10, avg_seconds: 36_000 },
          human_machine: { human_wait_seconds: 10_000, machine_run_seconds: 100_000, ratio: 0.1 },
        }),
        statsFor('b', {
          review: { total_rounds: 2, reviewed_count: 2, first_pass_count: 2, first_pass_rate: 1.0, avg_rounds: 1.0 },
          lead_time: { total_seconds: 20_000, sample_count: 2, avg_seconds: 10_000 },
          human_machine: { human_wait_seconds: 8_000, machine_run_seconds: 2_000, ratio: 4.0 },
        }),
      ],
      '7d',
    )
    // avg_rounds = 22/12 ≈ 1.833 — NOT the mean of per-node ratios (1.5).
    assert.equal(agg.review.reviewed_count, 12)
    assert.equal(agg.review.total_rounds, 22)
    assert.ok(Math.abs((agg.review.avg_rounds ?? 0) - 22 / 12) < 1e-9)
    assert.equal(agg.review.first_pass_count, 6)
    assert.ok(Math.abs(agg.review.first_pass_rate! - 0.5) < 1e-9)
    // lead time re-averaged from summed totals: 380000 / 12.
    assert.equal(agg.lead_time.sample_count, 12)
    assert.ok(Math.abs((agg.lead_time.avg_seconds ?? 0) - 380_000 / 12) < 1e-9)
    // human-machine ratio from summed seconds: 18000 / 102000 — not the mean of 0.1 and 4.0.
    assert.ok(Math.abs((agg.human_machine.ratio ?? 0) - 18_000 / 102_000) < 1e-9)
    assert.equal(agg.partial, false)
    assert.deepEqual(agg.included, ['a', 'b'])
  })

  it('sums daily counts by UTC date, blocked reasons, and token breakdown; keeps unknown cost distinct from zero', () => {
    const agg = aggregateNodeStats(
      [
        statsFor('a', {
          throughput: {
            merged_count: 3,
            completed_count: 4,
            days: 7,
            per_day: 3 / 7,
            daily: [
              { date: '2026-02-08', merged: 2, completed: 3 },
              { date: '2026-02-09', merged: 1, completed: 1 },
            ],
          },
          blocked: { reason_counts: { spec_question: 4, review_failed: 1 } },
          breakdown: [
            {
              phase: 'worker',
              role: 'worker',
              backend: 'codex',
              model: 'gpt-5.1-codex',
              input_tokens: 100,
              output_tokens: 10,
              cache_tokens: 5,
              cost_usd: 2.0,
            },
            {
              phase: 'reviewer',
              role: 'reviewer',
              backend: 'claude',
              model: 'claude-sonnet-4-5',
              input_tokens: 50,
              output_tokens: 5,
              cache_tokens: 0,
              cost_usd: null,
            },
          ],
          cost: { known_usd: 2.0, known_count: 1, unknown_count: 1 },
          nodes: [{ node_id: 'a', slot_used_seconds: 1000, capacity_slot_seconds: 4000, avg_slot_util: 0.25 }],
        }),
        statsFor('b', {
          throughput: {
            merged_count: 1,
            completed_count: 1,
            days: 7,
            per_day: 1 / 7,
            daily: [{ date: '2026-02-08', merged: 1, completed: 1 }],
          },
          blocked: { reason_counts: { spec_question: 2, dependency: 3 } },
          breakdown: [
            {
              phase: 'worker',
              role: 'worker',
              backend: 'codex',
              model: 'gpt-5.1-codex',
              input_tokens: 200,
              output_tokens: 20,
              cache_tokens: 10,
              cost_usd: 0,
            },
          ],
          cost: { known_usd: 0, known_count: 1, unknown_count: 0 },
          nodes: [{ node_id: 'b', slot_used_seconds: 500, capacity_slot_seconds: 1000, avg_slot_util: 0.5 }],
        }),
      ],
      '7d',
    )
    assert.deepEqual(agg.throughput.daily, [
      { date: '2026-02-08', merged: 3, completed: 4 },
      { date: '2026-02-09', merged: 1, completed: 1 },
    ])
    assert.equal(agg.throughput.merged_count, 4)
    // per_day follows #192 semantics: completed / shared window days.
    assert.equal(agg.throughput.per_day, 5 / 7)
    assert.deepEqual(agg.blocked.reason_counts, { dependency: 3, review_failed: 1, spec_question: 6 })
    assert.equal(agg.cost.known_usd, 2)
    assert.equal(agg.cost.unknown_count, 1)
    // Grouped worker entry: 2.0 + known 0 = 2.0 (known zero adds, never faked).
    const worker = agg.breakdown.find((b) => b.phase === 'worker')
    assert.equal(worker?.cost_usd, 2)
    assert.equal(worker?.input_tokens, 300)
    // Reviewer entry had only unknown pricing → null, counted unknown.
    const reviewer = agg.breakdown.find((b) => b.phase === 'reviewer')
    assert.equal(reviewer?.cost_usd, null)
    // Utilization from summed raw numerators/denominators: 1500 / 5000.
    assert.ok(Math.abs((agg.utilization.ratio ?? 0) - 0.3) < 1e-9)
    assert.equal(agg.nodes.length, 2)
    // Per-node util recomputed from raw used/capacity, not the returned ratio.
    const nodeB = agg.nodes.find((n) => n.node_id === 'b')
    assert.ok(Math.abs((nodeB?.avg_slot_util ?? 0) - 500 / 1000) < 1e-9)
    // Known zero + unknown group stays a known subtotal with unknown entries counted.
    assert.equal(worker?.cost_known, true)
    assert.equal(worker?.cost_unknown_entries, 0)
    assert.equal(reviewer?.cost_known, false)
    assert.equal(reviewer?.cost_unknown_entries, 1)
  })

  it('reports failed/offline nodes separately, excludes them from totals, and flags partial scope', () => {
    const agg = aggregateNodeStats(
      [
        statsFor('a', { throughput: { merged_count: 2, completed_count: 2, days: 7, per_day: 2 / 7, daily: [] } }),
        { node_id: 'b', status: 'offline' },
        { node_id: 'c', status: 'failed', error: 'stats request failed' },
      ],
      '7d',
    )
    assert.deepEqual(agg.included, ['a'])
    assert.deepEqual(agg.offline, ['b'])
    assert.deepEqual(agg.failed, [{ node_id: 'c', error: 'stats request failed' }])
    assert.equal(agg.partial, true)
    assert.equal(agg.throughput.merged_count, 2)
  })

  it('excludes mismatched windows and malformed payloads instead of combining them', () => {
    const good = statsFor('a', {
      review: { total_rounds: 7, reviewed_count: 7, first_pass_count: 7, first_pass_rate: 1, avg_rounds: 1 },
    })
    const wrongWindow = statsFor('b', {
      window: { from: '2026-01-07T00:00:00Z', to: '2026-02-14T00:00:00Z', days: 30 },
    })
    const malformed: NodeStatsOutcome = {
      node_id: 'c',
      status: 'ok',
      stats: { range: '7d' } as StatsPayload, // missing required sections
    }
    const agg = aggregateNodeStats([good, wrongWindow, malformed], '7d')
    assert.deepEqual(agg.included, ['a'])
    assert.equal(agg.partial, true)
    assert.ok(agg.failed.some((f) => f.node_id === 'b' && f.error.includes('30')))
    assert.ok(agg.failed.some((f) => f.node_id === 'c'))
    // Excluded nodes contribute nothing: review totals come only from node a.
    assert.equal(agg.review.reviewed_count, 7)
    // Same days but a SHIFTED exact UTC window (from/to) is also excluded —
    // never combined into totals even when the day count matches.
    const shifted = statsFor('d', {
      window: { from: '2026-02-10T00:00:00Z', to: '2026-02-17T00:00:00Z', days: 7 },
      review: { total_rounds: 30, reviewed_count: 30, first_pass_count: 30, first_pass_rate: 1, avg_rounds: 1 },
    })
    // Malformed UTC bounds: not day-aligned, and duration ≠ days × 24h.
    const unaligned = statsFor('e', {
      window: { from: '2026-02-07T05:30:00Z', to: '2026-02-14T00:00:00Z', days: 7 },
      review: { total_rounds: 9, reviewed_count: 9, first_pass_count: 9, first_pass_rate: 1, avg_rounds: 1 },
    })
    const badDuration = statsFor('f', {
      window: { from: '2026-02-07T00:00:00Z', to: '2026-02-12T00:00:00Z', days: 7 },
      review: { total_rounds: 9, reviewed_count: 9, first_pass_count: 9, first_pass_rate: 1, avg_rounds: 1 },
    })
    const aggShifted = aggregateNodeStats([good, shifted, unaligned, badDuration], '7d')
    assert.deepEqual(aggShifted.included, ['a'])
    // Nonzero counts from excluded windows never enter the totals.
    assert.equal(aggShifted.review.reviewed_count, 7)
    assert.equal(aggShifted.review.total_rounds, 7)
    assert.equal(agg.window?.from, '2026-02-07T00:00:00Z')
    assert.ok(aggShifted.failed.some((f) => f.node_id === 'e'))
    assert.ok(aggShifted.failed.some((f) => f.node_id === 'f'))
  })

  it('never coerces empty data into known values: no samples means null rates', () => {
    const agg = aggregateNodeStats([], '7d')
    assert.equal(agg.included.length, 0)
    assert.equal(agg.human_machine.ratio, null)
    assert.equal(agg.review.first_pass_rate, null)
    assert.equal(agg.review.avg_rounds, null)
    assert.equal(agg.lead_time.avg_seconds, null)
    assert.equal(agg.throughput.per_day, null)
    assert.equal(agg.utilization.ratio, null)
    assert.equal(agg.cost.known_usd, 0)
    assert.equal(agg.window, null)
  })
})
