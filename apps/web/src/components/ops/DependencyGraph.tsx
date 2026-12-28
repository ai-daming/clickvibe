import { useEffect, useMemo, useRef, useState } from 'react'
import type { Item } from '../../api/types'
import {
  buildGraphModel,
  findNode,
  type GraphNode,
} from './dependencyGraphModel'
import {
  buildGraphLayout,
  layoutGroup,
  type GraphLayoutGroup,
} from './dependencyGraphLayout'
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
//
// Issue #960: the v1.31.2 grouped layout returns. buildGraphLayout splits
// the model into weakly-connected groups (independent 工单 stay out of the
// tree columns) and layoutGroup places each group and its edge paths on a
// per-group canvas. Hovering or keyboard-focusing a card traces the full
// ancestor/descendant lineage across nodes and edges — every upstream and
// downstream stays highlighted while unrelated nodes and lines dim; the
// temporary highlight clears on leave/blur and never disturbs the clicked
// selection or its detail panel. When no in-graph edge exists at all the
// whole list renders as one flat 独立工单 grid (v1.31.2 平铺).

const NODE_W = 236
// Fixed card box height: the card holds header + 2-line title + 3 fact rows
// + the waiting/team row. A fixed box keeps the edge anchors honest; values
// that would overflow stay truncated on the card and full in the detail
// panel (or the team dialog).
const NODE_H = 140
const GRID_MIN = 236

const TURN_LABEL: Record<string, string> = {
  known: '已知依赖',
  waiting: '实际等待',
}

// v1.31.2 status colour strip (console.css .dep-node.status-*).
const STATUS_BAR: Record<string, string> = {
  running: 'var(--cv-accent, #1f6fe5)',
  blocked: '#d97706',
  waiting: '#ea580c',
  needs_input: '#8b5cf6',
  approval: '#b45309',
  paused: '#9a6700',
  available: '#94a3b8',
  closed: '#94a3b8',
}


/** Temporary hover/focus trace state for one card. */
type Trace = 'self' | 'up' | 'down' | 'dim'

export default function DependencyGraph({
  items,
  error,
  stale,
  loading,
  now,
  scopeProjects,
  excludedItemKeys,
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
  /** Issue #1042: project-workbench boundary — the caller passes the
   *  eligible items plus the keys of hidden pre_enrollment rows. Hidden
   *  rows and references to them stay out of the graph; live waits on
   *  hidden targets keep their 正在等待 entry. */
  excludedItemKeys?: string[]
  onOpenIssue: (project: string, issue: string) => void
  /** Optional team dialog entry (#841 contract); without it the team action opens the issue. */
  onOpenTeam?: (project: string, issue: string) => void
}) {
  const model = useMemo(
    () => buildGraphModel(items, scopeProjects, { excludedItemKeys }),
    [items, scopeProjects, excludedItemKeys],
  )
  const [selected, setSelected] = useState<string | null>(null)
  /** Hover/keyboard focus driving the temporary lineage highlight. */
  const [trace, setTrace] = useState<string | null>(null)
  // Hover and keyboard focus drive the same trace; each side remembers its
  // own node so the other side's cleanup never drops an active trace
  // (mouse leaving a card keeps the focused node's lineage, blur keeps the
  // hovered node's).
  const hoverRef = useRef<string | null>(null)
  const focusRef = useRef<string | null>(null)

  // A refresh that removes the selected open item drops the selection.
  useEffect(() => {
    if (selected && !findNode(model, selected)) setSelected(null)
  }, [model, selected])

  // A refresh that removes the traced open item (or the last in-graph edge)
  // drops the temporary trace — a stale trace key would otherwise dim every
  // unrelated node with no self node left to anchor the highlight.
  useEffect(() => {
    if (trace && (!findNode(model, trace) || model.edges.length === 0)) {
      hoverRef.current = null
      focusRef.current = null
      setTrace(null)
    }
  }, [model, trace])

  const node = findNode(model, selected)

  const layout = useMemo(() => buildGraphLayout(model), [model])

  // Full ancestor/descendant lineage of the traced node over the model's
  // valid edges: every upstream node/edge and every downstream node/edge,
  // computed once per trace change and reused for dimming decisions.
  const lineage = useMemo(() => {
    if (!trace) return null
    const parents = new Map<string, string[]>()
    const children = new Map<string, string[]>()
    for (const e of model.edges) {
      ;(children.get(e.from) ?? children.set(e.from, []).get(e.from)!).push(e.to)
      ;(parents.get(e.to) ?? parents.set(e.to, []).get(e.to)!).push(e.from)
    }
    const upNodes = new Set<string>()
    const downNodes = new Set<string>()
    const upEdges = new Set<string>()
    const downEdges = new Set<string>()
    const walk = (start: string, edgesOf: (k: string) => string[], backwards: boolean, seenNodes: Set<string>, seenEdges: Set<string>) => {
      const queue = [start]
      while (queue.length) {
        const cur = queue.shift() as string
        for (const next of edgesOf(cur)) {
          // Upstream traversal walks against the edge direction, so the
          // recorded key keeps the model's from→to orientation.
          seenEdges.add(backwards ? `${next}->${cur}` : `${cur}->${next}`)
          if (!seenNodes.has(next)) {
            seenNodes.add(next)
            queue.push(next)
          }
        }
      }
    }
    walk(trace, (k) => parents.get(k) ?? [], true, upNodes, upEdges)
    walk(trace, (k) => children.get(k) ?? [], false, downNodes, downEdges)
    // A traced node that lost its last in-graph edge has no lineage to
    // show — return null instead of dimming every other node.
    if (upEdges.size === 0 && downEdges.size === 0) return null
    return { upNodes, downNodes, upEdges, downEdges }
  }, [model, trace])

  const traceOf = (key: string): Trace | null => {
    if (!lineage) return null
    if (key === trace) return 'self'
    if (lineage.upNodes.has(key)) return 'up'
    if (lineage.downNodes.has(key)) return 'down'
    return 'dim'
  }

  const openTeam = onOpenTeam ?? onOpenIssue

  const line = (waiting: boolean) =>
    waiting
      ? { stroke: '#ea8a1e', dash: '6 4' }
      : { stroke: 'var(--line, #d4d4d8)', dash: undefined }

  const cardBox = { width: NODE_W, height: NODE_H }

  /** One card, absolute inside a group stage or flowing in the grid. */
  const renderCard = (n: GraphNode, pos: { x: number; y: number } | null) => {
    const active = n.key === selected
    const t = traceOf(n.key)
    const traceRing =
      t === 'self'
        ? 'ring-2 ring-accent'
        : t === 'up'
          ? 'ring-2 ring-[#0d9488]'
          : t === 'down'
            ? 'ring-2 ring-accent'
            : ''
    const running = n.item.status === 'running'
    const bar = STATUS_BAR[n.item.status] ?? 'var(--line, #d4d4d8)'
    return (
      <div
        key={n.key}
        data-testid={`graph-node-${n.key}`}
        data-hl={t ?? undefined}
        tabIndex={0}
        role="button"
        aria-pressed={active}
        aria-label={`#${n.item.issue.id} ${n.item.project}`}
        onMouseEnter={() => {
          hoverRef.current = n.key
          setTrace(n.key)
        }}
        onMouseLeave={() => {
          if (hoverRef.current !== n.key) return
          hoverRef.current = null
          // Keyboard focus on another card keeps its lineage active.
          setTrace((cur) => (cur === n.key ? focusRef.current : cur))
        }}
        onFocus={() => {
          focusRef.current = n.key
          setTrace(n.key)
        }}
        onBlur={(event) => {
          if (event.currentTarget.contains(event.relatedTarget as Node | null)) return
          if (focusRef.current !== n.key) return
          focusRef.current = null
          // The pointer may still rest on some card: keep its lineage.
          setTrace((cur) => (cur === n.key ? hoverRef.current : cur))
        }}
        onKeyDown={(event) => {
          if (event.key === 'Escape') {
            // A focused 团队 trigger may have its TeamDialog open; that
            // dialog listens on window and must receive this Escape, so
            // let it bubble instead of intercepting it here.
            if ((event.target as HTMLElement | null)?.hasAttribute('data-team-trigger')) return
            event.stopPropagation()
            hoverRef.current = null
            focusRef.current = null
            setTrace(null)
            setSelected(null)
          }
        }}
        onClick={() => setSelected(active ? null : n.key)}
        className={`${pos ? 'absolute' : 'relative w-full'} flex flex-col overflow-hidden rounded-xl px-2 py-1.5 pl-3 text-left text-xs ring-1 ${
          active ? 'ring-2 ring-accent bg-accentSoft' : 'ring-line bg-surface hover:ring-accent'
        } ${traceRing}`}
        style={{
          left: pos?.x,
          top: pos?.y,
          width: NODE_W,
          height: NODE_H,
          opacity: t === 'dim' ? 0.25 : undefined,
          transition: 'opacity .15s ease',
        }}
      >
        {/* v1.31.2 status colour strip. */}
        <span aria-hidden="true" data-testid={`node-statusbar-${n.key}`} className="absolute left-0 top-0 h-full w-[3px]" style={{ background: bar }} />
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
            <span className="ml-auto flex shrink-0 items-center gap-1 text-inkMuted">
              {running && (
                <span data-testid={`node-running-${n.key}`} className="inline-block h-1.5 w-1.5 animate-pulse rounded-full bg-[#ea8a1e]" aria-hidden="true" />
              )}
              {rowStatusLabel(n.item)}
            </span>
          </span>
          <span className="mt-0.5 line-clamp-2 block text-ink" title={n.item.issue.title}>
            {n.item.issue.title}
          </span>
        </button>
        {/* Direct up/downstream counts (#960): in-graph edges only. */}
        {(n.upstream.length > 0 || n.downstream.length > 0) && (
          <span className="mt-0.5 shrink-0 text-[11px] font-medium text-inkMuted" data-testid={`node-degrees-${n.key}`} title={`前置依赖 ${n.upstream.length} 项${n.upstream.length && n.downstream.length ? ' · ' : ''}${n.downstream.length ? `阻塞后续 ${n.downstream.length} 项` : ''}`}>
            {n.upstream.length > 0 ? `↑${n.upstream.length}` : ''}{n.upstream.length > 0 && n.downstream.length > 0 ? ' ' : ''}{n.downstream.length > 0 ? `↓${n.downstream.length}` : ''}
          </span>
        )}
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
            {n.waitingTargets.length > 0
              ? `等待 ${n.waitingTargets.length} 项`
              : statusText(n.item.status)}
          </span>
          <button
            type="button"
            data-testid={`node-team-button-${n.key}`}
            data-team-trigger="true"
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
  }

  /** One connected group: a per-group canvas from layoutGroup with the
   *  group's own edge paths and absolutely placed cards. */
  const renderGroup = (group: GraphLayoutGroup, index: number) => {
    const stage = layoutGroup(group, cardBox)
    return (
      <div
        key={`group-${index}`}
        data-testid={`graph-group-${index}`}
        className={`relative ${index > 0 ? 'border-t border-dashed border-line' : ''}`}
        style={{
          width: stage.width,
          height: stage.height,
          minWidth: '100%',
          marginTop: index > 0 ? 22 : undefined,
        }}
      >
        <svg
          className="pointer-events-none absolute left-0 top-0"
          width={stage.width}
          height={stage.height}
          aria-hidden="true"
        >
          <defs>
            <marker id={`graph-arrow-${index}`} viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
              <path d="M 0 0 L 8 4 L 0 8 z" fill="context-stroke" />
            </marker>
            <marker id={`graph-arrow-wait-${index}`} viewBox="0 0 8 8" refX="7" refY="4" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
              <path d="M 0 0 L 8 4 L 0 8 z" fill="#ea8a1e" />
            </marker>
          </defs>
          {stage.paths.map(({ edge, d }) => {
            if (!d) return null
            const style = line(edge.waiting)
            const edgeKey = `${edge.from}->${edge.to}`
            const t: Trace | null = lineage
              ? lineage.upEdges.has(edgeKey)
                ? 'up'
                : lineage.downEdges.has(edgeKey)
                  ? 'down'
                  : 'dim'
              : null
            // Tracing thickens and colour-tints lines but never erases the
            // known-solid vs waiting-orange-dashed distinction (#960).
            const traced = t === 'up' || t === 'down'
            const stroke = style.stroke
            const marker = edge.waiting
              ? `url(#graph-arrow-wait-${index})`
              : `url(#graph-arrow-${index})`
            return (
              <path
                key={edgeKey}
                d={d}
                fill="none"
                stroke={stroke}
                strokeWidth={traced ? 3 : edge.waiting ? 2 : 1.5}
                strokeDasharray={style.dash}
                opacity={t === 'dim' ? 0.15 : undefined}
                markerEnd={marker}
                data-edge-waiting={edge.waiting || undefined}
                data-edge-state={t ?? undefined}
                data-edge-from={edge.from}
                data-edge-to={edge.to}
              />
            )
          })}
        </svg>
        {group.nodes.map((n) => renderCard(n, stage.positions.get(n.key) ?? null))}
      </div>
    )
  }

  const hasTrees = layout.groups.length > 0

  const grid = (nodes: GraphNode[], flat: boolean) => (
    <div
      data-testid={flat ? 'graph-grid' : 'graph-isolated-grid'}
      className={flat ? 'grid gap-3' : 'grid gap-3'}
      style={{ gridTemplateColumns: `repeat(auto-fill, minmax(${GRID_MIN}px, 1fr))` }}
    >
      {/* Grid cards reuse the same renderer but flow instead of absolute
          positioning. */}
      {nodes.map((n) => renderCard(n, null))}
    </div>
  )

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
      ) : hasTrees ? (
        <>
          {/* v1.31.2 关系概览：与当前可见数据一致的计数条。 */}
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs" data-testid="graph-summary">
            <span className="font-medium text-ink">
              依赖树 · {layout.groups.reduce((s, g) => s + g.nodes.length, 0)} 个关联工单 · {model.edges.length} 条依赖边
              {layout.isolated.length > 0 ? ` · ${layout.isolated.length} 个独立工单` : ''}
            </span>
            <span className="text-inkMuted">从左到右：前置 → 后续 · 悬停高亮完整链路</span>
          </div>
          <div className="overflow-x-auto rounded-xl bg-surfaceRaised p-5 ring-1 ring-line">
            {layout.groups.map(renderGroup)}
          </div>
          {layout.isolated.length > 0 && (
            <div data-testid="graph-isolated" className="space-y-2">
              <div className="text-xs font-medium text-inkMuted">
                独立工单（{layout.isolated.length}）
              </div>
              {grid(layout.isolated, false)}
            </div>
          )}
        </>
      ) : (
        // No in-graph edge at all: v1.31.2 flat grid over every open item.
        <div data-testid="graph-flat">
          {grid(layout.isolated, true)}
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
          {node.waitingTargets.length > 0 && (
            <p className="mt-2 text-xs text-[#b45309]" data-testid="detail-waiting">
              正在等待：{node.waitingTargets.join('、')}
            </p>
          )}
        </div>
      )}
    </div>
  )
}
