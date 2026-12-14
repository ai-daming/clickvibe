import type { BoardAgentRef, BoardEdge } from './board-activity-data'

/**
 * Pure deterministic layout and view state for the global board network.
 * No DOM, no randomness: node placement is a stable hash so the same edge
 * set always renders identically, and pan/zoom/focus are a reducer so the
 * keyboard and button equivalents drive exactly the same transitions.
 */

export const NETWORK_WIDTH = 640
export const NETWORK_HEIGHT = 420
const NODE_RADIUS = 9

/** Fixed accessible palette; project index picks the color. */
export const NETWORK_PALETTE = ['#2563eb', '#059669', '#d97706', '#dc2626', '#7c3aed', '#0891b2'] as const

/** FNV-1a over the opaque id: stable order without leaking id structure. */
function stableHash(text: string): number {
  let hash = 0x811c9dc5
  for (let index = 0; index < text.length; index += 1) {
    hash ^= text.charCodeAt(index)
    hash = Math.imul(hash, 0x01000193)
  }
  return hash >>> 0
}

export interface NetworkNode {
  ref: BoardAgentRef
  id: string
  x: number
  y: number
  repo: string
  color: string
}

export interface NetworkEdgePath {
  edge: BoardEdge
  /** Which independent visual this path represents. */
  kind: 'read' | 'quote'
  from: NetworkNode
  to: NetworkNode
  /** Quadratic bezier path from `from` to `to`. */
  path: string
}

export interface NetworkRepoLabel {
  repo: string
  color: string
  angle: number
  x: number
  y: number
}

export interface NetworkLayout {
  width: number
  height: number
  cx: number
  cy: number
  nodes: NetworkNode[]
  edges: NetworkEdgePath[]
  repoLabels: NetworkRepoLabel[]
  radius: number
}

/** Dedupe agent refs across both sides of every edge, stable by id. */
export function collectNodes(edges: BoardEdge[]): BoardAgentRef[] {
  const byId = new Map<string, BoardAgentRef>()
  for (const edge of edges) {
    if (!byId.has(edge.from.id)) byId.set(edge.from.id, edge.from)
    if (!byId.has(edge.to.id)) byId.set(edge.to.id, edge.to)
  }
  return [...byId.values()].sort((a, b) => stableHash(a.id) - stableHash(b.id) || (a.id < b.id ? -1 : 1))
}

/**
 * Deterministic circular layout: projects claim alphabetically ordered arc
 * segments (project differentiation), nodes sit evenly on their project's
 * arc in stable hash order.
 */
export function layoutNetwork(edges: BoardEdge[], width = NETWORK_WIDTH, height = NETWORK_HEIGHT): NetworkLayout {
  const refs = collectNodes(edges)
  const cx = width / 2
  const cy = height / 2
  const radius = Math.min(cx, cy) * 0.72
  const repos = [...new Set(refs.map((ref) => ref.repo))].sort()
  const repoColor = new Map(
    repos.map((repo, index) => [repo, NETWORK_PALETTE[index % NETWORK_PALETTE.length] ?? '#2563eb']),
  )
  const nodes: NetworkNode[] = []
  const repoLabels: NetworkRepoLabel[] = []
  let cursor = 0
  for (const repo of repos) {
    const members = refs.filter((ref) => ref.repo === repo)
    const start = cursor
    for (const ref of members) {
      const angle = (2 * Math.PI * (cursor + 0.5)) / refs.length - Math.PI / 2
      nodes.push({
        ref,
        id: ref.id,
        x: cx + radius * Math.cos(angle),
        y: cy + radius * Math.sin(angle),
        repo,
        color: repoColor.get(repo) ?? '#2563eb',
      })
      cursor += 1
    }
    const midAngle = (2 * Math.PI * (start + members.length / 2)) / refs.length - Math.PI / 2
    const labelRadius = radius + 26
    repoLabels.push({
      repo,
      color: repoColor.get(repo) ?? '#2563eb',
      angle: midAngle,
      x: cx + labelRadius * Math.cos(midAngle),
      y: cy + labelRadius * Math.sin(midAngle),
    })
  }
  const byId = new Map(nodes.map((node) => [node.id, node]))
  const edgePaths: NetworkEdgePath[] = []
  for (const edge of edges) {
    const from = byId.get(edge.from.id)
    const to = byId.get(edge.to.id)
    if (from === undefined || to === undefined) continue
    if (edge.reads > 0) edgePaths.push({ edge, kind: 'read', from, to, path: edgePath(from, to, cx, cy, 'read') })
    if (edge.quotes > 0) edgePaths.push({ edge, kind: 'quote', from, to, path: edgePath(from, to, cx, cy, 'quote') })
  }
  return { width, height, cx, cy, nodes, edges: edgePaths, repoLabels, radius: NODE_RADIUS }
}

function edgePath(from: NetworkNode, to: NetworkNode, cx: number, cy: number, kind: 'read' | 'quote'): string {
  const dx = to.x - from.x
  const dy = to.y - from.y
  const length = Math.hypot(dx, dy) || 1
  const nx = -dy / length
  const ny = dx / length
  // Bow direction: the perpendicular sign flips so A→B and B→A never
  // overlap; quotes bow a little further out than reads.
  const cross = (from.x - cx) * dy - (from.y - cy) * dx
  const dir = cross >= 0 ? 1 : -1
  const bend = (kind === 'quote' ? 0.22 : 0.12) * dir
  const mx = (from.x + to.x) / 2 + nx * length * bend
  const my = (from.y + to.y) / 2 + ny * length * bend
  return `M ${round(from.x)} ${round(from.y)} Q ${round(mx)} ${round(my)} ${round(to.x)} ${round(to.y)}`
}

function round(value: number): number {
  return Math.round(value * 100) / 100
}

/**
 * Single-line directional description. Contract directions: reads run
 * reader → author, quotes run quoting author → source author.
 */
export function describeEdge(edge: BoardEdge): string {
  const arrow = `${edge.from.name !== '' ? edge.from.name : edge.from.id} → ${edge.to.name !== '' ? edge.to.name : edge.to.id}`
  const parts: string[] = []
  if (edge.reads > 0)
    parts.push(
      `${edge.reads} read${edge.reads === 1 ? '' : 's'} of ${edge.distinct_posts} post${edge.distinct_posts === 1 ? '' : 's'}`,
    )
  if (edge.quotes > 0) parts.push(`${edge.quotes} quote${edge.quotes === 1 ? '' : 's'}`)
  if (parts.length === 0) parts.push('no visible counts')
  return `${arrow} · ${parts.join(' · ')}`
}

export interface NetworkViewState {
  scale: number
  tx: number
  ty: number
  focus: string | undefined
  showReads: boolean
  showQuotes: boolean
}

export const INITIAL_NETWORK_VIEW: NetworkViewState = {
  scale: 1,
  tx: 0,
  ty: 0,
  focus: undefined,
  showReads: true,
  showQuotes: true,
}

export const NETWORK_SCALE_MIN = 0.4
export const NETWORK_SCALE_MAX = 4

export type NetworkViewAction =
  | { type: 'zoom'; factor: number }
  | { type: 'pan'; dx: number; dy: number }
  | { type: 'reset' }
  | { type: 'focus'; id: string | undefined }
  | { type: 'setKinds'; showReads: boolean; showQuotes: boolean }

function clampScale(scale: number): number {
  return Math.min(NETWORK_SCALE_MAX, Math.max(NETWORK_SCALE_MIN, scale))
}

export function networkViewReducer(state: NetworkViewState, action: NetworkViewAction): NetworkViewState {
  switch (action.type) {
    case 'zoom':
      return { ...state, scale: clampScale(state.scale * action.factor) }
    case 'pan':
      return { ...state, tx: state.tx + action.dx, ty: state.ty + action.dy }
    case 'reset':
      return INITIAL_NETWORK_VIEW
    case 'focus':
      return { ...state, focus: action.id }
    case 'setKinds':
      return { ...state, showReads: action.showReads, showQuotes: action.showQuotes }
  }
}

/** Pan/zoom/focus steps shared by the wheel, keyboard and buttons. */
export const NETWORK_ZOOM_STEP = 1.25
export const NETWORK_PAN_STEP = 48

/**
 * Keyboard equivalent for the graph: arrows pan, +/- zoom, 0 resets,
 * Escape clears focus. Returns the action for the key or undefined.
 */
export function networkKeyAction(key: string): NetworkViewAction | undefined {
  switch (key) {
    case 'ArrowLeft':
      return { type: 'pan', dx: -NETWORK_PAN_STEP, dy: 0 }
    case 'ArrowRight':
      return { type: 'pan', dx: NETWORK_PAN_STEP, dy: 0 }
    case 'ArrowUp':
      return { type: 'pan', dx: 0, dy: -NETWORK_PAN_STEP }
    case 'ArrowDown':
      return { type: 'pan', dx: 0, dy: NETWORK_PAN_STEP }
    case '+':
    case '=':
      return { type: 'zoom', factor: NETWORK_ZOOM_STEP }
    case '-':
    case '_':
      return { type: 'zoom', factor: 1 / NETWORK_ZOOM_STEP }
    case '0':
      return { type: 'reset' }
    case 'Escape':
      return { type: 'focus', id: undefined }
    default:
      return undefined
  }
}

/** Adjacency map for focus dimming; self edges excluded upstream. */
export function focusNeighborIds(edges: BoardEdge[], focus: string | undefined): Set<string> | undefined {
  if (focus === undefined) return undefined
  const neighbors = new Set<string>([focus])
  for (const edge of edges) {
    if (edge.from.id === focus) neighbors.add(edge.to.id)
    if (edge.to.id === focus) neighbors.add(edge.from.id)
  }
  return neighbors
}
