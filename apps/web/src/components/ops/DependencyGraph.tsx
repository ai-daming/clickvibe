import { useEffect, useMemo, useState } from 'react'
import type { Item } from '../../api/types'
import {
  buildGraphModel,
  findNode,
  type GraphNode,
} from './dependencyGraphModel'
import {
  firstStartCellText,
  progressCellText,
  rowStatusLabel,
  runnerCellText,
  runCellText,
  teamCellText,
  teamEntryMembers,
  teamEntryOverflow,
  tokensCellText,
} from './projectListModel'
import { memberCapsuleText, memberTitle } from './overviewModel'
import { statusText } from '../../lib/derive'

// Issue #844: the shared dependency graph behind the 工单列表 ⇄ 依赖图
// toggle, used by both the project list page and the system 工单总览.
// Only the current scope's open items become nodes — a delivered or closed
// item disappears together with its connected lines on refresh, from every
// entry. Known dependencies draw as solid lines, live dependency waits as
// orange dashed lines with the arrow direction from upstream to downstream;
// CI checks, retries and capacity waits never become edges because they
// never set waiting_for. References into the scope's own projects whose
// target is closed are historical declarations and stay suppressed;
// references to projects outside the scope surface with their source
// project inside the selected detail only — never as open nodes or edges.
//
// Selection contract: selecting a node opens the detail panel (upstream,
// downstream, wait reason, team) without changing it; every 团队 control
// (on each card and in the detail) only calls onOpenTeam, so viewing
// another node's team never moves the selection. When a selected item
// closes and disappears on refresh the selection is dropped — no action
// can target a vanished node.

const NODE_W = 236
// Fixed card box height: the card holds header + 2-line title + 3 fact rows
// + the waiting/team row. A fixed box keeps the edge anchors honest; values
// that would overflow stay truncated on the card and full in the detail
// panel (or the team dialog).
const NODE_H = 140
const GAP_X = 72
const GAP_Y = 20
const PAD = 16

const TURN_LABEL: Record<string, string> = {
  known: '已知依赖',
  waiting: '实际等待',
}

export default function DependencyGraph({
  items,
  error,
  stale,
  loading,
  now,
  scopeProjects,
  onOpenIssue,
  onOpenTeam,
}: {
  items: Item[]
  error: string | null
  stale: boolean
  loading: boolean
  now: number
  /** Explicit scope: configured projects plus the active project filter.
   *  Omitted, the graph falls back to the open list's own projects. */
  scopeProjects?: string[]
  onOpenIssue: (project: string, issue: string) => void
  /** Optional team dialog entry (#841 contract); without it the team action opens the issue. */
  onOpenTeam?: (project: string, issue: string) => void
}) {
  const model = useMemo(
    () => buildGraphModel(items, scopeProjects),
    [items, scopeProjects],
  )
  const [selected, setSelected] = useState<string | null>(null)

  // A refresh that removes the selected open item drops the selection.
  useEffect(() => {
    if (selected && !findNode(model, selected)) setSelected(null)
  }, [model, selected])

  const node = findNode(model, selected)

  // Layout: one column per layer.
  const layout = useMemo(() => {
    const layers = new Map<number, GraphNode[]>()
    for (const n of model.nodes) {
      const list = layers.get(n.layer) ?? []
      list.push(n)
      layers.set(n.layer, list)
    }
    const maxRows = Math.max(1, ...[...layers.values()].map((l) => l.length))
    const height = maxRows * (NODE_H + GAP_Y) - GAP_Y + PAD * 2
    const positions = new Map<string, { x: number; y: number }>()
    for (const [layer, list] of layers) {
      list.forEach((n, i) => {
        positions.set(n.key, {
          x: PAD + layer * (NODE_W + GAP_X),
          y: PAD + i * (NODE_H + GAP_Y),
        })
      })
    }
    const width =
      PAD * 2 +
      Math.max(0, ...[...layers.keys()].map((l) => l + 1)) *
        (NODE_W + GAP_X) -
      GAP_X
    return { positions, width, height }
  }, [model])

  const openTeam = onOpenTeam ?? onOpenIssue

  const line = (waiting: boolean) =>
    waiting
      ? { stroke: '#ea8a1e', dash: '6 4' }
      : { stroke: 'var(--line, #d4d4d8)', dash: undefined }

  return (
    <div data-testid="dependency-graph" className="space-y-3">
      {/* stale alone is not a failure: a successful read leaves itemsHadResult
          set, so the alert must gate on the actual error and only use stale
          for the wording. */}
      {error && (
        <p role="alert" data-testid="graph-error" className="cv-error">
          {stale ? `刷新失败，图显示的是上次结果：${error}` : error}
        </p>
      )}
      {loading && model.nodes.length === 0 && !error && (
        <p role="status" className="text-sm text-inkMuted">
          正在加载工单…
        </p>
      )}
      <div className="flex flex-wrap items-center gap-3 text-xs text-inkMuted">
        <span className="flex items-center gap-1">
          <svg width="28" height="8" aria-hidden="true">
            <line x1="0" y1="4" x2="28" y2="4" stroke={line(false).stroke} strokeWidth="1.5" />
          </svg>
          实线：已知依赖
        </span>
        <span className="flex items-center gap-1">
          <svg width="28" height="8" aria-hidden="true">
            <line x1="0" y1="4" x2="28" y2="4" stroke="#ea8a1e" strokeWidth="1.5" strokeDasharray="6 4" />
          </svg>
          橙色虚线：实际等待
        </span>
        <span>仅显示当前范围开放工单；已交付或已关闭的工单随刷新移除。</span>
      </div>
      {model.unparsed.length > 0 && (
        <p role="alert" data-testid="graph-unparsed" className="text-xs text-danger">
          有 {model.unparsed.length} 条依赖引用无法解析，已按未知标记，未显示为无依赖。
        </p>
      )}
      {model.nodes.length === 0 && !loading && !error ? (
        <p role="status" className="text-sm text-inkMuted">
          当前范围暂无开放工单
        </p>
      ) : (
        <div className="overflow-x-auto rounded-xl bg-surfaceRaised ring-1 ring-line">
          <div className="relative" style={{ width: layout.width, height: layout.height, minWidth: '100%' }}>
            <svg
              className="pointer-events-none absolute inset-0 h-full w-full"
              aria-hidden="true"
            >
              <defs>
                <marker id="graph-arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
                  <path d="M 0 0 L 8 4 L 0 8 z" fill="context-stroke" />
                </marker>
                <marker id="graph-arrow-wait" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
                  <path d="M 0 0 L 8 4 L 0 8 z" fill="#ea8a1e" />
                </marker>
              </defs>
              {model.edges.map((e) => {
                const a = layout.positions.get(e.from)
                const b = layout.positions.get(e.to)
                if (!a || !b) return null
                const style = line(e.waiting)
                // Upstream → downstream: the arrow points at the dependent node.
                const x1 = a.x + NODE_W
                const y1 = a.y + NODE_H / 2
                const x2 = b.x
                const y2 = b.y + NODE_H / 2
                const mid = (x1 + x2) / 2
                return (
                  <path
                    key={`${e.from}->${e.to}`}
                    d={`M ${x1} ${y1} C ${mid} ${y1}, ${mid} ${y2}, ${x2 - 3} ${y2}`}
                    fill="none"
                    stroke={style.stroke}
                    strokeWidth={e.waiting ? 2 : 1.5}
                    strokeDasharray={style.dash}
                    markerEnd={e.waiting ? 'url(#graph-arrow-wait)' : 'url(#graph-arrow)'}
                    data-edge-waiting={e.waiting || undefined}
                    data-edge-from={e.from}
                    data-edge-to={e.to}
                  />
                )
              })}
            </svg>
            {model.nodes.map((n) => {
              const pos = layout.positions.get(n.key)
              if (!pos) return null
              const active = n.key === selected
              return (
                <div
                  key={n.key}
                  data-testid={`graph-node-${n.key}`}
                  onClick={() => setSelected(active ? null : n.key)}
                  className={`absolute flex flex-col overflow-hidden rounded-xl px-2 py-1.5 text-left text-xs ring-1 ${
                    active ? 'ring-2 ring-accent bg-accentSoft' : 'ring-line bg-surface hover:ring-accent'
                  }`}
                  style={{ left: pos.x, top: pos.y, width: NODE_W, height: NODE_H }}
                >
                  {/* Sibling semantic controls: selection is its own button and
                      the 团队 control is a sibling — no nested interactive
                      inside a role=button, so keyboard focus and Enter/Space
                      land on exactly one control. Mouse clicks anywhere on
                      the card still select. */}
                  <button
                    type="button"
                    data-testid={`node-select-${n.key}`}
                    aria-pressed={active}
                    onClick={(event) => {
                      event.stopPropagation()
                      setSelected(active ? null : n.key)
                    }}
                    className="text-left"
                  >
                    <span className="flex items-center gap-1">
                      <span className="font-medium text-ink">#{n.item.issue.id}</span>
                      <span className="truncate text-inkMuted">{n.item.project}</span>
                      <span className="ml-auto shrink-0 text-inkMuted">{rowStatusLabel(n.item)}</span>
                    </span>
                    <span className="mt-0.5 line-clamp-2 block text-ink" title={n.item.issue.title}>
                      {n.item.issue.title}
                    </span>
                  </button>
                  <span className="mt-auto grid grid-cols-2 gap-x-2 text-[11px] leading-4 text-inkMuted" data-testid={`node-facts-${n.key}`}>
                    <span className="truncate" title={teamCellText(n.item)} data-testid={`node-team-${n.key}`}>团队 {teamCellText(n.item)}</span>
                    <span className="truncate">{runnerCellText()}</span>
                    <span className="truncate" title={firstStartCellText(n.item)}>开始 {firstStartCellText(n.item)}</span>
                    <span className="truncate" title={runCellText(n.item, now)}>时长 {runCellText(n.item, now)}</span>
                    <span className="col-span-2 truncate" title={tokensCellText(n.item)} data-testid={`node-tokens-${n.key}`}>
                      已报 {tokensCellText(n.item)}
                    </span>
                  </span>
                  <span className="mt-1 flex items-center justify-between gap-1">
                    <span className="truncate text-[#b45309]">
                      {n.item.waiting_for && n.item.waiting_for.length > 0
                        ? `等待 ${n.item.waiting_for.length} 项`
                        : statusText(n.item.status)}
                    </span>
                    <button
                      type="button"
                      data-testid={`node-team-button-${n.key}`}
                      className="shrink-0 rounded border border-line bg-surfaceRaised px-1.5 py-0.5 text-[11px] text-accent"
                      onClick={(event) => {
                        event.stopPropagation()
                        openTeam(n.item.project, n.item.issue.id)
                      }}
                    >
                      团队
                    </button>
                  </span>
                </div>
              )
            })}
          </div>
        </div>
      )}
      {node && (
        <div
          data-testid="graph-detail"
          className="rounded-xl bg-surfaceRaised p-3 text-sm ring-1 ring-line"
        >
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-ink" data-testid="detail-id">
              #{node.item.issue.id}
            </span>
            <span className="text-inkMuted">{node.item.project}</span>
            <span className="rounded bg-surface px-1.5 py-0.5 text-xs text-inkMuted">
              {statusText(node.item.status)}
            </span>
            <span className="text-xs text-inkMuted">{rowStatusLabel(node.item)}</span>
            <button
              type="button"
              data-testid="detail-open-issue"
              className="cv-button ml-auto"
              onClick={() => onOpenIssue(node.item.project, node.item.issue.id)}
            >
              进入工单 / 协作
            </button>
          </div>
          <p className="mt-1 text-ink">{node.item.issue.title}</p>
          <dl className="mt-2 grid grid-cols-2 gap-x-4 gap-y-1 text-xs md:grid-cols-4" data-testid="detail-facts">
            <div>
              <dt className="text-inkMuted">团队</dt>
              <dd data-testid="detail-team">{teamCellText(node.item)}</dd>
            </div>
            <div>
              <dt className="text-inkMuted">Runner</dt>
              <dd>{runnerCellText()}</dd>
            </div>
            <div>
              <dt className="text-inkMuted">首次开始</dt>
              <dd>{firstStartCellText(node.item)}</dd>
            </div>
            <div>
              <dt className="text-inkMuted">累计运行</dt>
              <dd>{runCellText(node.item, now)}</dd>
            </div>
            <div>
              <dt className="text-inkMuted">已报 Tokens</dt>
              <dd data-testid="detail-tokens">{tokensCellText(node.item)}</dd>
            </div>
            <div className="col-span-2">
              <dt className="text-inkMuted">进展 / 等待</dt>
              <dd>{progressCellText(node.item) || '未记录'}</dd>
            </div>
          </dl>
          <div className="mt-2 flex flex-wrap items-center gap-1 text-xs">
            {teamEntryMembers(node.item).map((m, i) => (
              <button
                key={`${m.id}-${i}`}
                type="button"
                data-testid="detail-member"
                className="rounded-full bg-surface px-2 py-0.5 text-xs text-ink ring-1 ring-line"
                title={memberTitle(m)}
                onClick={(event) => {
                  event.stopPropagation()
                  openTeam(node.item.project, node.item.issue.id)
                }}
              >
                {memberCapsuleText(m)}
              </button>
            ))}
            {teamEntryOverflow(node.item) > 0 && (
              <button
                type="button"
                data-testid="detail-member-overflow"
                className="rounded-full bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
                onClick={(event) => {
                  event.stopPropagation()
                  openTeam(node.item.project, node.item.issue.id)
                }}
              >
                +{teamEntryOverflow(node.item)}
              </button>
            )}
            <button
              type="button"
              data-testid="detail-open-team"
              className="text-xs text-accent underline"
              onClick={(event) => {
                event.stopPropagation()
                openTeam(node.item.project, node.item.issue.id)
              }}
            >
              查看团队
            </button>
          </div>
          <div className="mt-2 grid gap-2 text-xs md:grid-cols-2">
            <div data-testid="detail-upstream">
              <span className="text-inkMuted">
                上游（{node.upstream.length + node.externalUpstream.length + node.unconfirmedUpstream.length}）
              </span>
              {node.blockedByUnknown && (
                <p data-testid="detail-unknown" className="mt-0.5 text-danger">
                  依赖信息不完整：部分引用无法解析，已按未知标记
                </p>
              )}
              <ul className="mt-1 space-y-0.5">
                {node.upstream.length === 0 &&
                  node.externalUpstream.length === 0 &&
                  node.unconfirmedUpstream.length === 0 && (
                    <li className="text-inkMuted">
                      {node.blockedByUnknown
                        ? '依赖信息不完整，未知引用已标记'
                        : '无已知依赖'}
                    </li>
                  )}
                {node.upstream.map((e) => {
                  const upNode = model.nodes.find((n) => n.key === e.from)
                  return (
                    <li key={`${e.from}-${e.waiting}`}>
                      {upNode ? (
                        <button
                          type="button"
                          className="text-accent underline"
                          onClick={() => setSelected(e.from)}
                        >
                          {e.from}
                        </button>
                      ) : (
                        <span>{e.from}</span>
                      )}
                      <span className={e.waiting ? 'text-[#b45309]' : 'text-inkMuted'}>
                        {' '}
                        · {TURN_LABEL[e.waiting ? 'waiting' : 'known']}
                      </span>
                    </li>
                  )
                })}
                {node.unconfirmedUpstream.map((x) => (
                  <li key={x.key} className="text-inkMuted" data-testid={`detail-unconfirmed-${x.key}`}>
                    {x.key} · 状态未确认（不在当前开放列表）
                    {x.waiting ? <span className="text-[#b45309]"> · 实际等待</span> : null}
                  </li>
                ))}
                {node.externalUpstream.map((x) => (
                  <li key={x.key} className="text-inkMuted" data-testid={`detail-external-${x.key}`}>
                    {x.key} · 外部引用（来源 {x.ref.project}）
                    {x.waiting ? (
                      <span className="text-[#b45309]"> · 实际等待</span>
                    ) : null}
                  </li>
                ))}
              </ul>
            </div>
            <div data-testid="detail-downstream">
              <span className="text-inkMuted">下游（{node.downstream.length}）</span>
              <ul className="mt-1 space-y-0.5">
                {node.downstream.length === 0 && (
                  <li className="text-inkMuted">暂无开放下游</li>
                )}
                {node.downstream.map((e) => {
                  const downNode = model.nodes.find((n) => n.key === e.to)
                  return (
                    <li key={`${e.to}-${e.waiting}`}>
                      {downNode ? (
                        <button
                          type="button"
                          className="text-accent underline"
                          onClick={() => setSelected(e.to)}
                        >
                          {e.to}
                        </button>
                      ) : (
                        <span>{e.to}</span>
                      )}
                      <span className={e.waiting ? 'text-[#b45309]' : 'text-inkMuted'}>
                        {' '}
                        · {TURN_LABEL[e.waiting ? 'waiting' : 'known']}
                      </span>
                    </li>
                  )
                })}
              </ul>
            </div>
          </div>
          {(node.item.waiting_for?.length ?? 0) > 0 && (
            <p className="mt-2 text-xs text-[#b45309]" data-testid="detail-waiting">
              正在等待：{node.item.waiting_for!.join('、')}
            </p>
          )}
        </div>
      )}
    </div>
  )
}
