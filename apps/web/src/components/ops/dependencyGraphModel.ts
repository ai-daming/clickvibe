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
// naming items that have since closed, and /api/items filters
// clickvibe:ignore rows — so absence from the list never proves closed.
// The scope is explicit: callers pass the configured projects and the
// active project filter (buildGraphModel's second argument); it is never
// derived from the open list alone, or a configured project whose open
// list happens to be empty would misclassify its inbound references as
// out-of-scope. Reference targets fall into four buckets:
//   open in scope      → node and edge ends;
//   closed row in list → verified closed (suppressed silently);
//   absent in scope    → unconfirmed: shown in the detail with 状态未确认,
//                        never labelled closed and never drawn;
//   outside the scope  → external, surfaced with its source project in the
//                        detail only, never an open node or edge end.
// A reference that cannot be parsed (non-string or malformed) marks that
// item's dependency details unknown while keeping its verifiable edges.

/** Describe one unparseable reference for diagnostics without trusting its
 *  own toString (a malformed object may throw) or its raw shape. */
export function describeGraphRef(ref: unknown): string {
  if (typeof ref === 'string') return ref
  try {
    const json = JSON.stringify(ref)
    return json === undefined ? String(typeof ref) : json
  } catch {
    return `[不可序列化的依赖引用:${typeof ref}]`
  }
}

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
  /** In-scope references whose target is not in the list: the target is
   *  either ignored (filtered out of /api/items) or in an unknown state —
 *  absence never proves closed. Surfaced in the detail only. */
  unconfirmedUpstream: GraphExternal[]
  /** True when at least one of this item's refs could not be parsed: its
   *  upstream picture is incomplete even if some edges are verified. */
  blockedByUnknown: boolean
  /** Validated actual-wait targets (waiting_for): parsed reference keys for
   *  open, unconfirmed and external targets alike. Card wait counts and the
   *  detail's 正在等待 label derive from this list — never from the raw
   *  field, so a malformed payload cannot be re-coerced at render time. */
  waitingTargets: string[]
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
 * scope's project set is passed explicitly (`scope`): the configured
 * projects plus the active project filter, never derived from the open
 * list alone. Membership in that set decides known-closed (suppressed)
 * versus off-scope (external, surfaced in detail) for every reference, so
 * a configured project whose open list happens to be empty keeps its
 * inbound references in scope.
 */
export function buildGraphModel(
  items: Item[],
  scope?: Iterable<string>,
  /** Issue #1042: project-workbench boundary option. Flagged rows stay out
   *  of the graph: never nodes, and references to them are excluded from
   *  dependency counts and entries. A live wait on a flagged target keeps
   *  surfacing through the existing unconfirmed entry, so the detail's
   *  正在等待 still shows the real dependency wait. */
  options?: { hidePreEnrollmentRefs?: boolean },
): GraphModel {
  const hidePre = options?.hidePreEnrollmentRefs ?? false
  const flagged = new Set(
    hidePre ? items.filter((it) => it.pre_enrollment).map(itemKeyOf) : [],
  )
  const open = hidePre
    ? openItems(items).filter((it) => !it.pre_enrollment)
    : openItems(items)
  const local = new Map(open.map((it) => [itemKeyOf(it), it]))
  // Explicit scope: configured projects plus the active filter. Never
  // derived from the open list alone (a configured project with zero open
  // nodes would otherwise become out-of-scope). Open items' own projects
  // are always inside the scope.
  const scopeProjects = new Set(scope ?? [])
  for (const it of open) scopeProjects.add(it.project)
  // Every row the current list carried — open or explicitly closed — is
  // known data. Only rows absent from the list are unconfirmed.
  const knownRows = new Set(items.map((it) => itemKeyOf(it)))
  const raw = new Map<string, { known: Set<string>; waiting: Set<string>; external: Map<string, GraphExternal>; unconfirmed: Map<string, GraphExternal>; unknown: boolean }>()
  const externals = new Map<string, GraphExternal>()
  const unparsed: string[] = []

  // One dependency field of one item. The wire contract declares string
  // arrays, but the field is untrusted input: a missing or null field is a
  // normal omitted empty Go field (无已知依赖), while anything that is not
  // an array — or an array carrying non-string entries — marks the item's
  // dependency details unknown instead of throwing or iterating a payload
  // shaped as an object/number (strings would be iterated per character).
  // Each unparseable entry is counted and described safely: the raw value
  // is never coerced with String(), whose own toString can throw.
  const targetsOf = (it: Item, refs: unknown, waiting: boolean) => {
    if (refs === undefined || refs === null) return
    let slot = raw.get(itemKeyOf(it))
    if (!slot) {
      slot = { known: new Set(), waiting: new Set(), external: new Map(), unconfirmed: new Map(), unknown: false }
      raw.set(itemKeyOf(it), slot)
    }
    if (!Array.isArray(refs)) {
      slot.unknown = true
      unparsed.push(`${it.project}#${it.issue.id} → ${describeGraphRef(refs)}`)
      return
    }
    for (const ref of refs) {
      const parsed = typeof ref === 'string' ? parseGraphRef(ref) : null
      if (!parsed) {
        // Malformed ref: mark this item's dependency details unknown but
        // keep its already-verified edges — the item is not "无已知依赖".
        slot.unknown = true
        unparsed.push(`${it.project}#${it.issue.id} → ${describeGraphRef(ref)}`)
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
        if (knownRows.has(key)) {
          if (flagged.has(key)) {
            // Issue #1042: the row is real but sits at or before the
            // enrollment boundary, so the project workbench hides it. A
            // known dependency on it is excluded from counts and entries;
            // a live wait keeps its 正在等待 entry via the unconfirmed
            // bucket (the target's current state is intentionally not
            // rendered as an open node).
            if (waiting) {
              const un: GraphExternal = { key, ref: parsed, waiting: true }
              const prev = slot.unconfirmed.get(key)
              if (!prev || !prev.waiting) slot.unconfirmed.set(key, { ...un, waiting: true })
            }
            continue
          }
          // The list itself carries the row with a closed/delivered status:
          // verified closed, suppressed — never an open node or an edge.
          continue
        }
        // Inside the scope but absent from the list: /api/items filters
        // clickvibe:ignore rows and the Server retains historical
        // declarations, so absence proves nothing — the target's state is
        // unconfirmed, shown in the detail but never labelled closed.
        const un: GraphExternal = { key, ref: parsed, waiting }
        const prev = slot.unconfirmed.get(key)
        if (prev && !prev.waiting && waiting) slot.unconfirmed.set(key, { ...un, waiting: true })
        else if (!prev) slot.unconfirmed.set(key, un)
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
    const slot = raw.get(itemKeyOf(it))
    byKey.set(itemKeyOf(it), {
      item: it,
      key: itemKeyOf(it),
      layer: 0,
      upstream: [],
      downstream: [],
      externalUpstream: [...(slot?.external.values() ?? [])],
      unconfirmedUpstream: [...(slot?.unconfirmed.values() ?? [])],
      blockedByUnknown: slot?.unknown ?? false,
      waitingTargets: [
        ...[...(slot?.waiting ?? [])],
        ...[...(slot?.unconfirmed.values() ?? [])].filter((x) => x.waiting).map((x) => x.key),
        ...[...(slot?.external.values() ?? [])].filter((x) => x.waiting).map((x) => x.key),
      ],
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
