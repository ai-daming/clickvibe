import type { GraphEdge, GraphModel, GraphNode } from './dependencyGraphModel'

// Issue #960: per-tree layout and edge routing for the dependency graph.
// Grouping follows the v1.31.2 reference (apps/internal/connector/
// depgraph.js): weakly-connected components, trees containing a pending
// question, a running or a pending-approval item first, larger trees
// before smaller ones, ties by the component's first node key. Isolated
// nodes render as the separate 独立工单 grid.

/** One connected group: nodes joined through valid edges, plus the edges
 *  among them (every model edge belongs to exactly one group). */
export interface GraphLayoutGroup {
  nodes: GraphNode[]
  edges: GraphEdge[]
}

/** Horizontal gutter between dependency layers. */
export const COLUMN_GAP = 56
/** Vertical gutter between cards in the same layer. */
export const ROW_GAP = 16

/** Pure per-tree layout result: card top-left positions on the group's own
 *  canvas plus one SVG path per edge in the same coordinates. The view owns
 *  card dimensions; no rendering, DOM or measurements live here. */
export interface GroupLayout {
  width: number
  height: number
  positions: Map<string, { x: number; y: number }>
  paths: { edge: GraphEdge; d: string }[]
}

export interface GraphLayout {
  /** Weakly-connected groups in display priority order (see below). */
  groups: GraphLayoutGroup[]
  /** Open nodes with no valid edge at all — the 独立工单 grid. */
  isolated: GraphNode[]
}

/** Old-version component priority: pending question / running / approval
 *  first, then larger component, then first node key order. */
const nodePriority = (node: GraphNode): number => {
  const id = Number(node.item.issue.id)
  return Number.isFinite(id) ? id : Number.MAX_SAFE_INTEGER
}

const cmpNodes = (a: GraphNode, b: GraphNode): number => {
  if (a.item.project !== b.item.project) return a.item.project < b.item.project ? -1 : 1
  const na = nodePriority(a)
  const nb = nodePriority(b)
  if (na !== nb) return na - nb
  return a.key < b.key ? -1 : a.key > b.key ? 1 : 0
}

const isUrgent = (node: GraphNode): boolean =>
  Boolean(node.item.question_id) || node.item.status === 'running' || node.item.status === 'approval'

/**
 * Group the model's nodes into weakly-connected components via BFS over
 * the valid edges, and order the groups with the v1.31.2 priority: a group
 * containing a pending question, a running or a pending-approval item
 * first; then the larger group first; ties broken by each group's first
 * node key. Node order inside a group follows the model's own order —
 * per-tree coordinates and layering are not part of this contract.
 */
export function buildGraphLayout(model: GraphModel): GraphLayout {
  const byKey = new Map(model.nodes.map((n) => [n.key, n]))
  const groupOf = new Map<string, number>()
  const groups: GraphLayoutGroup[] = []

  for (const node of model.nodes) {
    if (groupOf.has(node.key)) continue
    const index = groups.length
    const group: GraphLayoutGroup = { nodes: [node], edges: [] }
    groupOf.set(node.key, index)
    groups.push(group)
    const queue = [node.key]
    while (queue.length) {
      const key = queue.shift() as string
      for (const edge of model.edges) {
        let other: string | null = null
        if (edge.from === key) other = edge.to
        else if (edge.to === key) other = edge.from
        if (!other || groupOf.has(other)) continue
        const peer = byKey.get(other)
        if (!peer) continue
        groupOf.set(other, index)
        group.nodes.push(peer)
        queue.push(other)
      }
    }
  }

  for (const edge of model.edges) {
    const a = groupOf.get(edge.from)
    const b = groupOf.get(edge.to)
    if (a !== undefined && a === b) groups[a].edges.push(edge)
  }

  const connected: GraphLayoutGroup[] = []
  const isolated: GraphNode[] = []
  for (const group of groups) {
    if (group.edges.length > 0) connected.push(group)
    else for (const node of group.nodes) isolated.push(node)
  }

  connected.sort((a, b) => {
    const ua = a.nodes.some(isUrgent)
    const ub = b.nodes.some(isUrgent)
    if (ua !== ub) return ua ? -1 : 1
    if (a.nodes.length !== b.nodes.length) return b.nodes.length - a.nodes.length
    return cmpNodes(a.nodes[0], b.nodes[0])
  })

  return { groups: connected, isolated }
}


/** Every visible path must leave room for the arrowhead in front of the
 *  dependent card's left edge (v1.31.2 ended the line 2px short). */
const ARROW_CLEARANCE = 2
/** Edges that must cross an intervening column travel along a horizontal
 *  lane inside a row gap; this is how far they dive into the adjacent
 *  column gutters to leave and re-enter the lane. */
const LANE_IN = Math.round(COLUMN_GAP * 0.55)
/** Cycle (return) edges jog this far right of their source before turning
 *  back along a lane above the dependent's row. */
const CYCLE_JOG = 20
/** When the dependent of a cycle edge sits in row 0 no row gap exists above
 *  it, so the return lane lives in this top margin (reflected in height). */
const CYCLE_TOP_MARGIN = 24
/** When a single-row group needs a same-row skipping edge, its lane dips
 *  below the cards into this bottom margin (reflected in height). */
const LANE_BOTTOM_MARGIN = ROW_GAP
/** Lanes sharing one row gap keep this much vertical distance and never
 *  leave the gap themselves. */
const MAX_LANE_OFFSET = Math.max(2, ROW_GAP / 2 - 2)

/** Layer a component with Kahn topological order (longest path), breaking
 *  cycles the v1.31.2 way: when no node is ready, place the unplaced node
 *  with the smallest remaining in-degree (ties by key order) and mark the
 *  edges reaching back into already-placed ancestors as cycle edges. The
 *  result is a column per layer with every node placed exactly once. */
function layerGroup(group: GraphLayoutGroup, byKey: Map<string, GraphNode>) {
  const indeg = new Map<string, number>()
  const childrenOf = new Map<string, string[]>()
  const parentsOf = new Map<string, string[]>()
  for (const node of group.nodes) {
    indeg.set(node.key, 0)
    childrenOf.set(node.key, [])
    parentsOf.set(node.key, [])
  }
  for (const edge of group.edges) {
    if (!indeg.has(edge.to) || !indeg.has(edge.from)) continue
    indeg.set(edge.to, (indeg.get(edge.to) ?? 0) + 1)
    childrenOf.get(edge.from)!.push(edge.to)
    parentsOf.get(edge.to)!.push(edge.from)
  }

  const layer = new Map<string, number>()
  const placed = new Set<string>()
  const cycleEdges = new Set<string>()
  const order: string[] = []
  let ready = group.nodes
    .filter((n) => indeg.get(n.key) === 0)
    .map((n) => n.key)
    .sort(cmpKeys(byKey))

  while (order.length < group.nodes.length) {
    if (!ready.length) {
      // Cycle: pick the unplaced node with the smallest in-degree (key order
      // on ties) so layout always terminates and every node stays visible.
      let pick: string | null = null
      for (const key of indeg.keys()) {
        if (placed.has(key)) continue
        if (pick === null) {
          pick = key
          continue
        }
        const a = indeg.get(key)!
        const b = indeg.get(pick)!
        if (a < b || (a === b && keyCompare(byKey, key, pick) < 0)) pick = key
      }
      if (pick === null) break
      ready.push(pick)
      ready.sort(cmpKeys(byKey))
    }
    const cur = ready.shift() as string
    if (placed.has(cur)) continue
    placed.add(cur)
    order.push(cur)
    let lv = 0
    for (const pk of parentsOf.get(cur) ?? []) {
      if (placed.has(pk)) {
        if ((layer.get(pk) ?? 0) + 1 > lv) lv = (layer.get(pk) ?? 0) + 1
      } else {
        cycleEdges.add(`${pk}->${cur}`)
      }
    }
    layer.set(cur, lv)
    for (const ck of childrenOf.get(cur) ?? []) {
      if (placed.has(ck)) {
        cycleEdges.add(`${cur}->${ck}`)
        continue
      }
      indeg.set(ck, (indeg.get(ck) ?? 1) - 1)
      if ((indeg.get(ck) ?? 0) <= 0) ready.push(ck)
    }
    ready.sort(cmpKeys(byKey))
  }

  const maxLayer = order.reduce((m, k) => Math.max(m, layer.get(k) ?? 0), 0)
  const columns: string[][] = Array.from({ length: maxLayer + 1 }, () => [])
  for (const key of order) columns[layer.get(key) ?? 0].push(key)
  columns.forEach((col) => col.sort(cmpKeys(byKey)))
  return { columns, cycleEdges }
}

const keyCompare = (byKey: Map<string, GraphNode>, a: string, b: string): number => {
  const na = byKey.get(a)
  const nb = byKey.get(b)
  if (!na || !nb) return a < b ? -1 : a > b ? 1 : 0
  return cmpNodes(na, nb)
}

const cmpKeys =
  (byKey: Map<string, GraphNode>) =>
  (a: string, b: string): number =>
    keyCompare(byKey, a, b)

const barycenter = (keys: string[], pos: Map<string, number>): number => {
  let sum = 0
  let count = 0
  for (const k of keys) {
    const p = pos.get(k)
    if (p !== undefined) {
      sum += p
      count++
    }
  }
  return count ? sum / count : Number.MAX_SAFE_INTEGER
}

/** Reorder same-layer nodes so edges meet their opposite endpoints with as
 *  few avoidable same-layer crossings as possible: two barycenter passes
 *  (downstream first, then upstream), key order breaking every tie. */
function reduceCrossings(
  columns: string[][],
  parentsOf: Map<string, string[]>,
  childrenOf: Map<string, string[]>,
  byKey: Map<string, GraphNode>,
) {
  const pos = new Map<string, number>()
  const indexPos = () => {
    columns.forEach((col) => col.forEach((key, idx) => pos.set(key, idx)))
  }
  indexPos()
  for (let pass = 0; pass < 2; pass++) {
    for (let c = 1; c < columns.length; c++) {
      columns[c].sort(
        (a, b) =>
          barycenter(parentsOf.get(a) ?? [], pos) - barycenter(parentsOf.get(b) ?? [], pos) ||
          keyCompare(byKey, a, b),
      )
      indexPos()
    }
    for (let c = columns.length - 2; c >= 0; c--) {
      columns[c].sort(
        (a, b) =>
          barycenter(childrenOf.get(a) ?? [], pos) - barycenter(childrenOf.get(b) ?? [], pos) ||
          keyCompare(byKey, a, b),
      )
      indexPos()
    }
  }
}

const laneOffset = (index: number, count: number): number => {
  if (count <= 1) return 0
  const spacing = Math.min(4, (2 * MAX_LANE_OFFSET) / (count - 1))
  return Math.max(-MAX_LANE_OFFSET, Math.min(MAX_LANE_OFFSET, (index - (count - 1) / 2) * spacing))
}

const cubic = (c1x: number, c1y: number, c2x: number, c2y: number, bx: number, by: number): string =>
  `C ${c1x} ${c1y}, ${c2x} ${c2y}, ${bx} ${by}`

/** Lay out one connected group on its own canvas. Layers run left to right
 *  (prerequisite → dependent), same-layer rows stack top to bottom, and
 *  every edge of the group keeps its true direction: forward edges, edges
 *  that skip a layer, multi-parent convergences and cycle back-edges each
 *  get exactly one path, none duplicated, no node repeated.
 *
 *  Routing keeps every path clear of card interiors and inside the canvas:
 *  adjacent edges stay inside their column gutter, layer-skipping edges
 *  and cycle return edges travel along per-edge lanes inside row gaps (or
 *  a top/bottom margin when no gap exists, which width/height include),
 *  with per-edge offsets so lanes sharing one gap do not overlap. */
export function layoutGroup(group: GraphLayoutGroup, card: { width: number; height: number }): GroupLayout {
  const byKey = new Map(group.nodes.map((n) => [n.key, n]))
  const positions = new Map<string, { x: number; y: number }>()
  if (!group.nodes.length || card.width <= 0 || card.height <= 0) {
    return { width: 0, height: 0, positions, paths: [] }
  }

  const { columns, cycleEdges } = layerGroup(group, byKey)
  const childrenOf = new Map<string, string[]>(group.nodes.map((n) => [n.key, []]))
  const parentsOf = new Map<string, string[]>(group.nodes.map((n) => [n.key, []]))
  for (const edge of group.edges) {
    if (!childrenOf.has(edge.from) || !childrenOf.has(edge.to)) continue
    childrenOf.get(edge.from)!.push(edge.to)
    parentsOf.get(edge.to)!.push(edge.from)
  }
  reduceCrossings(columns, parentsOf, childrenOf, byKey)

  columns.forEach((col, c) => {
    col.forEach((key, r) => {
      positions.set(key, {
        x: c * (card.width + COLUMN_GAP),
        y: r * (card.height + ROW_GAP),
      })
    })
  })

  const layerOf = new Map<string, number>()
  const rowOf = new Map<string, number>()
  columns.forEach((col, c) =>
    col.forEach((key, r) => {
      layerOf.set(key, c)
      rowOf.set(key, r)
    }),
  )

  const maxRows = columns.reduce((m, col) => Math.max(m, col.length), 1)
  const rowsHeight = maxRows * card.height + (maxRows - 1) * ROW_GAP
  const bandCenter = (k: number): number => k * (card.height + ROW_GAP) + card.height + ROW_GAP / 2

  // Classify edges and assign each lane-routing edge a horizontal lane:
  // a row-gap band index, the top margin (cycle into row 0) or the bottom
  // margin (same-row skip in a single-row group).
  type Lane = { edge: GraphEdge; band: number | 'top' | 'bottom' }
  const lanes: Lane[] = []
  let anyCycle = false
  const laneBandOf = new Map<string, number | 'top' | 'bottom'>()
  for (const edge of group.edges) {
    if (!positions.has(edge.from) || !positions.has(edge.to)) continue
    const from = positions.get(edge.from)!
    const to = positions.get(edge.to)!
    const cycle = cycleEdges.has(`${edge.from}->${edge.to}`)
    if (cycle) anyCycle = true
    const span = Math.abs((layerOf.get(edge.to) ?? 0) - (layerOf.get(edge.from) ?? 0))
    if (!cycle && span <= 1) continue
    let band: number | 'top' | 'bottom'
    if (cycle) {
      // Enter the dependent from above: use the row gap directly above its
      // row, or the top margin when it sits in row 0.
      band = (rowOf.get(edge.to) ?? 0) >= 1 ? (rowOf.get(edge.to) ?? 1) - 1 : 'top'
    } else {
      const rf = rowOf.get(edge.from) ?? 0
      const rt = rowOf.get(edge.to) ?? 0
      if (rf !== rt) {
        const midY = (from.y + to.y) / 2 + card.height / 2
        let best = Math.min(rf, rt)
        for (let k = Math.min(rf, rt); k <= Math.max(rf, rt) - 1; k++) {
          if (Math.abs(bandCenter(k) - midY) < Math.abs(bandCenter(best) - midY)) best = k
        }
        band = best
      } else if (rf <= maxRows - 2) band = rf
      else if (rf >= 1) band = rf - 1
      else band = 'bottom'
    }
    lanes.push({ edge, band })
    laneBandOf.set(`${edge.from}->${edge.to}`, band)
  }

  // Per-edge lane offsets so edges sharing a band stay distinguishable.
  const laneYOf = new Map<string, number>()
  const byBand = new Map<string, Lane[]>()
  for (const lane of lanes) {
    const k = String(lane.band)
    if (!byBand.has(k)) byBand.set(k, [])
    byBand.get(k)!.push(lane)
  }
  // Routing margins join the bounds: a top margin only when a return edge
  // needs a lane above row 0, a bottom margin only when a same-row skip
  // needs a lane below the cards, and a right margin only when a cycle
  // edge jogs past the last column. Groups without such edges keep the
  // compact card bounds.
  const needsTop = byBand.has('top')
  const needsBottom = byBand.has('bottom')
  const padTop = needsTop ? CYCLE_TOP_MARGIN : 0
  const padBottom = needsBottom ? LANE_BOTTOM_MARGIN : 0
  const padRight = anyCycle ? CYCLE_JOG : 0

  for (const [k, members] of byBand) {
    members.sort((a, b) => keyCompare(byKey, a.edge.from, b.edge.from) || keyCompare(byKey, a.edge.to, b.edge.to))
    const center =
      k === 'top'
        ? -CYCLE_TOP_MARGIN / 2
        : k === 'bottom'
          ? rowsHeight + ROW_GAP / 2
          : bandCenter(Number(k))
    members.forEach((lane, i) =>
      laneYOf.set(
        `${lane.edge.from}->${lane.edge.to}`,
        center + laneOffset(i, members.length) + padTop,
      ),
    )
  }

  columns.forEach((col) =>
    col.forEach((key) => {
      const p = positions.get(key)!
      positions.set(key, { x: p.x, y: p.y + padTop })
    }),
  )

  const paths = group.edges
    .filter((edge) => positions.has(edge.from) && positions.has(edge.to))
    .map((edge) => {
      const from = positions.get(edge.from)!
      const to = positions.get(edge.to)!
      const x1 = from.x + card.width
      const y1 = from.y + card.height / 2
      const x2 = to.x - ARROW_CLEARANCE
      const y2 = to.y + card.height / 2
      const cycle = cycleEdges.has(`${edge.from}->${edge.to}`)
      const span = Math.abs((layerOf.get(edge.to) ?? 0) - (layerOf.get(edge.from) ?? 0))
      const pair = `${edge.from}->${edge.to}`
      if (cycle) {
        // Return edge: jog right of the source, run leftward along the lane
        // above the dependent's row, then enter the dependent's top edge
        // from above — never to a negative x in front of column 0.
        const laneY = laneYOf.get(pair)!
        const bx = x1 + CYCLE_JOG
        const dx = (bx - x1) / 2
        const cx = to.x + card.width / 2
        const desc = Math.min(16, (laneY - (to.y - ARROW_CLEARANCE)) / 2)
        return {
          edge,
          d:
            `M ${x1} ${y1} ` +
            cubic(x1 + dx, y1, bx - dx, laneY, bx, laneY) +
            ` ${cubic(bx - 12, laneY, cx + 12, laneY, cx, laneY)} ` +
            cubic(cx, laneY, cx, to.y - ARROW_CLEARANCE + desc, cx, to.y - ARROW_CLEARANCE),
        }
      }
      if (span > 1) {
        // Layer-skipping edge: dive into the adjacent gutters, cross the
        // intervening columns along the lane, then enter the dependent's
        // left edge horizontally. Never crosses a card interior.
        const laneY = laneYOf.get(pair)!
        const ax = x1 + LANE_IN
        const bx = x2 - LANE_IN
        const dvIn = (ax - x1) / 2
        const dvOut = (x2 - bx) / 2
        return {
          edge,
          d:
            `M ${x1} ${y1} ` +
            cubic(x1 + dvIn, y1, ax - dvIn, laneY, ax, laneY) +
            ` L ${bx} ${laneY} ` +
            cubic(bx + dvOut, laneY, x2 - dvOut, y2, x2, y2),
        }
      }
      // Adjacent edge: a straight Bézier fully inside its column gutter
      // (control points clamped so the curve cannot bulge into a column).
      const dx = Math.min(32, (x2 - x1) / 2)
      return { edge, d: `M ${x1} ${y1} ${cubic(x1 + dx, y1, x2 - dx, y2, x2, y2)}` }
    })

  return {
    width: columns.length * card.width + (columns.length - 1) * COLUMN_GAP + padRight,
    height: rowsHeight + padTop + padBottom,
    positions,
    paths,
  }
}
