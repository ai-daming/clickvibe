import type { GraphEdge, GraphModel, GraphNode } from './dependencyGraphModel'

// Issue #960 (skeleton wave): minimal shared layout contract for the
// dependency graph. Pure grouping of an existing GraphModel through its
// valid edges — no coordinates, routing, layer algorithm or rendering here.
// The v1.31.2 reference (apps/internal/connector/depgraph.js) split the
// connected nodes into weakly-connected components and sorted the
// components so trees containing a pending question, a running or a
// pending-approval item came first, larger trees before smaller ones, ties
// broken by the component's first node key (project asc, then numeric
// issue id asc). Isolated nodes (no valid in-scope edge on either side)
// were rendered as the separate 独立工单 grid; that grouping — not the old
// DOM layout — is what this module restores.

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

/** One visible path. Forward edges run as a smooth horizontal Bézier; a
 *  same-row edge that skips a layer dips slightly so it reads as two hops,
 *  and a cycle edge arcs above both cards to keep its true direction. */
function edgePathD(
  x1: number,
  y1: number,
  x2: number,
  y2: number,
  span: number,
  cycle: boolean,
): string {
  if (cycle) {
    const lift = Math.max(36, Math.abs(x1 - x2) * 0.25)
    const topY = Math.min(y1, y2) - lift
    return `M ${x1} ${y1} C ${x1 + 36} ${topY}, ${x2 - 36} ${topY}, ${x2} ${y2}`
  }
  const dx = Math.max(32, Math.abs(x2 - x1) * 0.48)
  if (span > 1 && Math.abs(y2 - y1) < 24) {
    const dip = 22
    return `M ${x1} ${y1} C ${x1 + dx} ${y1 + dip}, ${x2 - dx} ${y2 + dip}, ${x2} ${y2}`
  }
  return `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`
}

/** Lay out one connected group on its own canvas. Layers run left to right
 *  (prerequisite → dependent), same-layer rows stack top to bottom, and
 *  every edge of the group keeps its true direction: forward edges, edges
 *  that skip a layer, multi-parent convergences and cycle back-edges each
 *  get exactly one path, none duplicated, no node repeated. */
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
  columns.forEach((col, c) => col.forEach((key) => layerOf.set(key, c)))
  const paths = group.edges
    .filter((edge) => positions.has(edge.from) && positions.has(edge.to))
    .map((edge) => {
      const from = positions.get(edge.from)!
      const to = positions.get(edge.to)!
      const x1 = from.x + card.width
      const y1 = from.y + card.height / 2
      const x2 = to.x - ARROW_CLEARANCE
      const y2 = to.y + card.height / 2
      const span = Math.abs((layerOf.get(edge.to) ?? 0) - (layerOf.get(edge.from) ?? 0))
      return { edge, d: edgePathD(x1, y1, x2, y2, span, cycleEdges.has(`${edge.from}->${edge.to}`)) }
    })

  const maxRows = columns.reduce((m, col) => Math.max(m, col.length), 1)
  return {
    width: columns.length * card.width + (columns.length - 1) * COLUMN_GAP,
    height: maxRows * card.height + (maxRows - 1) * ROW_GAP,
    positions,
    paths,
  }
}
