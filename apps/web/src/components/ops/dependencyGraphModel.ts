import type { Item } from '../../api/types'

// Issue #844: pure model for the shared dependency graph. The graph reads
// the same open Item list the 工单列表 shows and derives its nodes, edges
// and layers from the existing Item contract only — blocked_by carries the
// known dependencies (solid lines) and waiting_for the actual dependency
// wait (orange dashed lines). CI checks, retries and capacity waits never
// set waiting_for, so they cannot become edges. Closed or delivered items
// are excluded here so a node and its connected lines disappear together
// on the next refresh, whatever scope the viewer came from.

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

export const openItems = (items: Item[]): Item[] => items.filter((it) => it.status !== 'closed')

export const itemKeyOf = (it: Item): string => `${it.project}#${it.issue.id}`

/** One edge direction: upstream `from` constrains downstream `to`. */
export interface GraphEdge {
  from: string
  to: string
  /** True for a live dependency wait (waiting_for): orange dashed line. */
  waiting: boolean
}

/** A referenced target outside the current open scope: labelled, never mapped onto a local node. */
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
  /** Edges into this node, upstream → itself. */
  upstream: GraphEdge[]
  /** Edges out of this node, itself → downstream. */
  downstream: GraphEdge[]
}

export interface GraphModel {
  nodes: GraphNode[]
  externals: GraphExternal[]
  /** Edges whose ends are both open local nodes. */
  edges: GraphEdge[]
  /** References that could not be parsed; rendered as explicit unknowns. */
  unparsed: string[]
}

const MAX_LAYERS = 64

export function buildGraphModel(items: Item[]): GraphModel {
  const open = openItems(items)
  const local = new Map(open.map((it) => [itemKeyOf(it), it]))
  const raw = new Map<string, { known: Set<string>; waiting: Set<string> }>()
  const externals = new Map<string, GraphExternal>()
  const unparsed: string[] = []

  const targetsOf = (it: Item, refs: string[] | undefined, waiting: boolean) => {
    if (!refs) return
    let slot = raw.get(itemKeyOf(it))
    if (!slot) {
      slot = { known: new Set(), waiting: new Set() }
      raw.set(itemKeyOf(it), slot)
    }
    for (const ref of refs) {
      const parsed = parseGraphRef(ref)
      if (!parsed) {
        unparsed.push(`${it.project}#${it.issue.id} → ${ref}`)
        continue
      }
      const key = `${parsed.project}#${parsed.id}`
      // A cross-project same-number reference resolves against the full open
      // map by project+id — never by number alone — so an external issue with
      // the same number cannot become a local node. External targets keep
      // their edge (rendered from the labelled chip), just no local node.
      const slot2 = waiting ? slot.waiting : slot.known
      slot2.add(key)
      if (!local.has(key)) {
        const prev = externals.get(key)
        externals.set(key, { key, ref: parsed, waiting: waiting || Boolean(prev?.waiting) })
      }
    }
  }

  for (const it of open) {
    targetsOf(it, it.blocked_by, false)
    targetsOf(it, it.waiting_for, true)
  }

  const edges: GraphEdge[] = []
  for (const [to, slot] of raw) {
    const sources = new Set([...slot.waiting, ...slot.known])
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
    byKey.set(itemKeyOf(it), { item: it, key: itemKeyOf(it), layer: 0, upstream: [], downstream: [] })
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
