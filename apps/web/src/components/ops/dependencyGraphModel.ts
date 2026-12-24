import type { Item } from '../../api/types'

// Issue #844: pure model for the shared dependency graph. The graph reads
// the same open Item list the 工单列表 shows and derives its nodes, edges
// and layers from the existing Item contract only — blocked_by carries the
// known dependencies (solid lines) and waiting_for the actual dependency
// wait (orange dashed lines). CI checks, retries and capacity waits never
// set waiting_for, so they cannot become edges.
//
// Closed/delivered handling (review round): only positively confirmed open
// items in the current scope become nodes, and edges are drawn only between
// two such nodes. The Server deliberately retains historical declarations
// (see apps/internal/server waitingfor_677_test.go): blocked_by may keep
// naming items that have since closed. The open list is complete for its
// scope, so a reference into the scope's own projects that no open item
// answers is a known-closed target and is suppressed — never resurrected
// as an external chip or an edge. A reference whose project lies outside
// the current scope stays an off-scope external reference: it is surfaced
// with its source project inside the selected node's detail only, and is
// never treated as an open node or an edge end. The same rule covers
// historical `issue.closed` flags on data that is still delivered.

/** A normalized dependency reference "<project>#<id>". */
export interface GraphRef {
  project: string
  id: string
}

/** Split one dependency reference; unparseable refs stay out of the graph. */
export function parseGraphRef(ref: string): GraphRef | null {
  const at = ref.indexOf('#')
  if (at <= 0) return null
  const project = ref.slice(0, at).trim()
  const id = ref.slice(at + 1).trim()
  if (!project || !id) return null
  return { project, id }
}

/** Open in the current data: not a closed status and not historically closed. */
export const openItems = (items: Item[]): Item[] =>
  items.filter((it) => it.status !== 'closed' && !it.issue.closed)

export const itemKeyOf = (it: Item): string => `${it.project}#${it.issue.id}`

/** One edge direction: upstream `from` constrains downstream `to`. */
export interface GraphEdge {
  from: string
  to: string
  /** True for a live dependency wait (waiting_for): orange dashed line. */
  waiting: boolean
}

/** A referenced target outside the current scope: labelled with its source
 *  project, never mapped onto a local node and never an edge end. */
export interface GraphExternal {
  key: string
  ref: GraphRef
  waiting: boolean
}

export interface GraphNode {
  item: Item
  key: string
  /** Longest-path layer; roots (no upstream nodes) sit at 0. */
  layer: number
  /** Edges into this node, upstream → itself (both ends confirmed open). */
  upstream: GraphEdge[]
  /** Edges out of this node, itself → downstream. */
  downstream: GraphEdge[]
  /** Off-scope cross-project references this node waits on, with source. */
  externalUpstream: GraphExternal[]
}

export interface GraphModel {
  nodes: GraphNode[]
  /** Distinct off-scope references, for summary rendering if needed. */
  externals: GraphExternal[]
  /** Edges whose ends are both confirmed open local nodes. */
  edges: GraphEdge[]
  /** References that could not be parsed; rendered as explicit unknowns. */
  unparsed: string[]
}

const MAX_LAYERS = 64

/**
 * Build the graph over `items` — the current scope's open-item list. The
 * scope's project set is derived from the list itself: the Server returns
 * the complete open list for whatever scope was requested, so membership
 * in that project set decides known-closed (suppressed) versus off-scope
 * (external, surfaced in detail) for every reference.
 */
export function buildGraphModel(items: Item[]): GraphModel {
  const open = openItems(items)
  const local = new Map(open.map((it) => [itemKeyOf(it), it]))
  const scopeProjects = new Set(open.map((it) => it.project))
  const raw = new Map<string, { known: Set<string>; waiting: Set<string>; external: Map<string, GraphExternal> }>()
  const externals = new Map<string, GraphExternal>()
  const unparsed: string[] = []

  const targetsOf = (it: Item, refs: string[] | undefined, waiting: boolean) => {
    if (!refs) return
    let slot = raw.get(itemKeyOf(it))
    if (!slot) {
      slot = { known: new Set(), waiting: new Set(), external: new Map() }
      raw.set(itemKeyOf(it), slot)
    }
    for (const ref of refs) {
      const parsed = parseGraphRef(ref)
      if (!parsed) {
        unparsed.push(`${it.project}#${it.issue.id} → ${ref}`)
        continue
      }
      const key = `${parsed.project}#${parsed.id}`
      // Cross-project same-number references resolve by project+id — never
      // by number alone — so an external issue cannot become a local node.
      if (local.has(key)) {
        const slot2 = waiting ? slot.waiting : slot.known
        slot2.add(key)
        continue
      }
      if (scopeProjects.has(parsed.project)) {
        // Inside the requested scope but absent from the open list: the
        // Server retains historical declarations for closed items, so this
        // target is known closed — suppressed, not shown as open or external.
        continue
      }
      const ext: GraphExternal = { key, ref: parsed, waiting }
      const prev = slot.external.get(key)
      if (prev && !prev.waiting && waiting) slot.external.set(key, { ...ext, waiting: true })
      else if (!prev) slot.external.set(key, ext)
      if (!externals.has(key)) externals.set(key, ext)
      else if (!externals.get(key)!.waiting && waiting) externals.set(key, { ...ext, waiting: true })
    }
  }

  for (const it of open) {
    targetsOf(it, it.blocked_by, false)
    targetsOf(it, it.waiting_for, true)
  }

  // Edges exist only between two confirmed open local nodes.
  const edges: GraphEdge[] = []
  for (const [to, slot] of raw) {
    if (!local.has(to)) continue
    const sources = new Set([...slot.waiting, ...slot.known].filter((from) => local.has(from)))
    for (const from of sources) {
      // A live wait wins over the plain known-dependency line: the same pair
      // renders once, as the orange dashed edge.
      edges.push({ from, to, waiting: slot.waiting.has(from) })
    }
  }
  edges.sort((a, b) => (a.from === b.from ? (a.to < b.to ? -1 : 1) : a.from < b.from ? -1 : 1))

  // Longest-path layering over the local edges only. Cyclic or dangling
  // data cannot hang the layout: relaxation caps at MAX_LAYERS.
  const byKey = new Map<string, GraphNode>()
  for (const it of open) {
    byKey.set(itemKeyOf(it), {
      item: it,
      key: itemKeyOf(it),
      layer: 0,
      upstream: [],
      downstream: [],
      externalUpstream: [...(raw.get(itemKeyOf(it))?.external.values() ?? [])],
    })
  }
  for (const e of edges) {
    const up = byKey.get(e.from)
    const down = byKey.get(e.to)
    if (up && down) {
      up.downstream.push(e)
      down.upstream.push(e)
    }
  }
  for (let round = 0; round < MAX_LAYERS; round++) {
    let moved = false
    for (const e of edges) {
      const up = byKey.get(e.from)
      const down = byKey.get(e.to)
      if (up && down && down.layer < up.layer + 1) {
        down.layer = up.layer + 1
        moved = true
      }
    }
    if (!moved) break
  }

  return {
    nodes: [...byKey.values()],
    externals: [...externals.values()],
    edges,
    unparsed,
  }
}

/** Selection lookup: the selected node stays selected only while it is still open. */
export function findNode(model: GraphModel, key: string | null): GraphNode | null {
  if (!key) return null
  return model.nodes.find((n) => n.key === key) ?? null
}
