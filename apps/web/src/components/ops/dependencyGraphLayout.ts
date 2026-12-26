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
