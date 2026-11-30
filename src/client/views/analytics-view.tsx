import React from 'react'
import { aggregateNodeStats, formatSeconds, type NodeStatsOutcome, type StatsPayload } from '../analytics-math.ts'
import { apiNodeStats } from '../settings-client.ts'
import type { DaemonNodeSnapshot } from '../daemon-client.ts'

/**
 * #196 statistics dashboard: one allowlisted `stats` call per configured node,
 * each settling independently. Collection is keyed by stable serialized node
 * targets/health + range ONLY; rendered totals always carry the scope they
 * were computed for, so a range/target switch never labels previous totals as
 * current. Excluded (failed/offline/mismatched-window) nodes are reported
 * instead of silently dropped.
 */

interface AnalyticsViewProps {
  nodes: DaemonNodeSnapshot[]
}

const RANGES = [
  { value: '7d', label: '近 7 天' },
  { value: '30d', label: '近 30 天' },
] as const

interface CollectionState {
  /** Exact scope key the outcomes belong to; render only when it matches. */
  scope: string
  loading: boolean
  outcomes: NodeStatsOutcome[]
}

function pct(value: number | null): string {
  return value === null ? '—' : `${(value * 100).toFixed(1)}%`
}

function Kpi(props: { label: string; value: string; hint?: string }) {
  return (
    <div className="cv-task-item">
      <div className="cv-wish-meta">
        <span>{props.label}</span>
      </div>
      <div className="cv-task-head">
        <span className="cv-task-title">{props.value}</span>
        {props.hint ? <span className="cv-hint">{props.hint}</span> : null}
      </div>
    </div>
  )
}

export function AnalyticsView(props: AnalyticsViewProps) {
  const { nodes } = props
  const [range, setRange] = React.useState<'7d' | '30d'>('7d')
  // Stable JSON serialization of range + sorted [nodeId, endpoint, online]
  // targets; never a fresh array reference in deps.
  const scopeKey = React.useMemo(
    () =>
      JSON.stringify([
        range,
        nodes
          .map((n) => [n.node_id, n.endpoint ?? '', n.ok && n.node_info?.healthy !== false])
          .sort((a, b) => String(a[0]).localeCompare(String(b[0]))),
      ]),
    [range, nodes],
  )
  const [collection, setCollection] = React.useState<CollectionState>({ scope: '', loading: false, outcomes: [] })

  React.useEffect(() => {
    const configured = nodes.map((n) => n.node_id)
    if (configured.length === 0) {
      setCollection({ scope: scopeKey, loading: false, outcomes: [] })
      return
    }
    let cancelled = false
    setCollection((prev) => (prev.scope === scopeKey ? prev : { scope: scopeKey, loading: true, outcomes: [] }))
    void Promise.all(
      nodes.map(async (node): Promise<NodeStatsOutcome> => {
        if (!node.ok || node.node_info?.healthy === false) return { node_id: node.node_id, status: 'offline' }
        try {
          const stats = (await apiNodeStats(node.node_id, range)) as StatsPayload
          return { node_id: node.node_id, status: 'ok', stats }
        } catch (err) {
          return { node_id: node.node_id, status: 'failed', error: err instanceof Error ? err.message : String(err) }
        }
      }),
    ).then((outcomes) => {
      // Associate results with the exact scope requested; superseded or
      // unmounted runs never overwrite the current scope's state.
      if (!cancelled) setCollection({ scope: scopeKey, loading: false, outcomes })
    })
    return () => {
      cancelled = true
    }
    // Deps: stable serialized scope key only — never the fresh nodes array
    // reference (the key already encodes targets/endpoint/health + range).
  }, [scopeKey])

  const current = collection.scope === scopeKey ? collection : { scope: scopeKey, loading: true, outcomes: [] }
  const agg = React.useMemo(() => aggregateNodeStats(current.outcomes, range), [current.outcomes, range])
  const showTotals = !current.loading && agg.included.length > 0

  if (nodes.length === 0) {
    return (
      <div className="cv-empty">
        <span className="cv-empty-title">统计看板</span>
        <span className="cv-empty-desc">尚未配置 Daemon 节点：在「设置」中登记节点后即可查看跨节点统计。</span>
      </div>
    )
  }

  return (
    <>
      <div className="cv-group-head">
        <span>
          统计范围{' '}
          {RANGES.map((r) => (
            <button
              key={r.value}
              type="button"
              className="cv-pill"
              data-active={range === r.value ? 'true' : 'false'}
              onClick={() => setRange(r.value)}
            >
              {r.label}
            </button>
          ))}
        </span>
        <span>{current.loading ? '采集中…' : `包含 ${agg.included.length}/${nodes.length} 个节点`}</span>
      </div>

      {agg.partial ? (
        <div className="cv-hint" role="status">
          部分节点未计入汇总：{agg.offline.length > 0 ? `离线 ${agg.offline.join('、')}；` : ''}
          {agg.failed.length > 0 ? `排除 ${agg.failed.map((f) => `${f.node_id}（${f.error}）`).join('、')}；` : ''}
          以下数字仅覆盖包含的节点。
        </div>
      ) : null}

      {!current.loading && agg.included.length === 0 ? (
        <div className="cv-empty">
          <span className="cv-empty-title">没有可用的统计数据</span>
          <span className="cv-empty-desc">所有节点均离线或被排除，无法给出可信汇总（不展示推测性数字）。</span>
        </div>
      ) : null}

      {showTotals && agg.window ? (
        <div className="cv-hint">
          数据窗口 {agg.window.from.slice(0, 10)} → {agg.window.to.slice(0, 10)}（UTC，{agg.window.days} 天，按请求范围
          {range === '7d' ? '近 7 天' : '近 30 天'}）
        </div>
      ) : null}

      {showTotals ? (
        <>
          <div className="cv-task-list">
            <Kpi
              label="人机时间比"
              value={agg.human_machine.ratio === null ? '—' : agg.human_machine.ratio.toFixed(2)}
              hint={`人等待 ${formatSeconds(agg.human_machine.human_wait_seconds)} / 机器运行 ${formatSeconds(agg.human_machine.machine_run_seconds)}`}
            />
            <Kpi
              label="平均交付时长"
              value={formatSeconds(agg.lead_time.avg_seconds)}
              hint={`样本 ${agg.lead_time.sample_count}`}
            />
            <Kpi
              label="Review 平均轮次"
              value={agg.review.avg_rounds === null ? '—' : agg.review.avg_rounds.toFixed(2)}
              hint={`审查任务 ${agg.review.reviewed_count}`}
            />
            <Kpi
              label="首轮通过率"
              value={pct(agg.review.first_pass_rate)}
              hint={`首轮通过 ${agg.review.first_pass_count}/${agg.review.reviewed_count}`}
            />
            <Kpi
              label="吞吐"
              value={`${agg.throughput.completed_count} completed`}
              hint={
                agg.throughput.per_day === null
                  ? `merged ${agg.throughput.merged_count}`
                  : `日均完成 ${agg.throughput.per_day.toFixed(2)} · merged ${agg.throughput.merged_count}`
              }
            />
            <Kpi
              label="槽位利用率"
              value={pct(agg.utilization.ratio)}
              hint={`占用 ${formatSeconds(agg.utilization.used)} / 容量 ${formatSeconds(agg.utilization.capacity)}`}
            />
            <Kpi
              label="Token 成本（已知部分）"
              value={agg.cost.known_count === 0 ? '未知' : `$${agg.cost.known_usd.toFixed(2)}`}
              hint={`可计价条目 ${agg.cost.known_count}${agg.cost.unknown_count > 0 ? `，未知单价条目 ${agg.cost.unknown_count}（未计入，费用拆解不完整）` : ''}`}
            />
          </div>

          {agg.cost.unknown_count > 0 ? (
            <div className="cv-hint">费用数据不完整：{agg.cost.unknown_count} 个条目无法计价，已从金额小计中排除。</div>
          ) : null}

          {Object.keys(agg.blocked.reason_counts).length > 0 ? (
            <section aria-label="阻塞原因">
              <div className="cv-group-head">
                <span>阻塞原因分布</span>
              </div>
              <div className="cv-group-list">
                {Object.entries(agg.blocked.reason_counts).map(([reason, count]) => (
                  <div key={reason} className="cv-task-item">
                    <div className="cv-task-head">
                      <span>{reason}</span>
                      <span className="cv-pill cv-pill-muted">{count}</span>
                    </div>
                  </div>
                ))}
              </div>
            </section>
          ) : null}

          {agg.throughput.daily.length > 0 ? (
            <section aria-label="吞吐趋势">
              <div className="cv-group-head">
                <span>吞吐趋势（UTC 按日）</span>
              </div>
              <div className="cv-group-list">
                {agg.throughput.daily.map((d) => (
                  <div key={d.date} className="cv-task-item">
                    <div className="cv-wish-meta cv-mono">
                      <span>{d.date}</span>
                    </div>
                    <div className="cv-task-head">
                      <span className="cv-task-title">merged {d.merged}</span>
                      <span className="cv-hint">completed {d.completed}</span>
                    </div>
                  </div>
                ))}
              </div>
            </section>
          ) : null}

          {agg.breakdown.length > 0 ? (
            <section aria-label="Token 拆解">
              <div className="cv-group-head">
                <span>Token / 费用拆解{agg.cost.unknown_count > 0 ? '（费用不完整）' : ''}</span>
              </div>
              <div className="cv-group-list">
                {agg.breakdown.map((b) => (
                  <div key={`${b.phase}|${b.role}|${b.backend}|${b.model}`} className="cv-task-item">
                    <div className="cv-task-head">
                      <span className="cv-task-title">{`${b.phase} · ${b.backend} · ${b.model}`}</span>
                      <span className="cv-pill cv-pill-muted">{b.role}</span>
                    </div>
                    <div className="cv-wish-meta">
                      <span>in {b.input_tokens.toLocaleString()}</span>
                      <span>out {b.output_tokens.toLocaleString()}</span>
                      <span>cache {b.cache_tokens.toLocaleString()}</span>
                      <span>
                        {b.cost_known
                          ? `已知费用 $${(b.cost_usd ?? 0).toFixed(2)}${(b.cost_unknown_entries ?? 0) > 0 ? ` +${b.cost_unknown_entries ?? 0} 条未知` : ''}`
                          : '费用未知'}
                      </span>
                    </div>
                  </div>
                ))}
              </div>
            </section>
          ) : null}

          {agg.nodes.length > 0 ? (
            <section aria-label="节点槽位">
              <div className="cv-group-head">
                <span>各节点槽位利用率</span>
              </div>
              <div className="cv-group-list">
                {agg.nodes.map((n) => (
                  <div key={n.node_id} className="cv-task-item">
                    <div className="cv-task-head">
                      <span className="cv-mono">{n.node_id}</span>
                      <span className="cv-pill cv-pill-muted">{pct(n.avg_slot_util)}</span>
                    </div>
                  </div>
                ))}
              </div>
            </section>
          ) : null}
        </>
      ) : null}
    </>
  )
}
