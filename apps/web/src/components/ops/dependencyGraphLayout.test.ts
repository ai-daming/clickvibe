import { describe, expect, it } from 'vitest'
import type { Item } from '../../api/types'
import {
  buildGraphLayout,
  COLUMN_GAP,
  layoutGroup,
  type GraphLayoutGroup,
} from './dependencyGraphLayout'
import { buildGraphModel } from './dependencyGraphModel'

// Issue #960 wave 2: pure layout regression for the per-tree layout
// (layoutGroup) and the grouping it consumes (buildGraphLayout), mirroring
// the v1.31.2 depgraph behaviour the Issue restores.

const CARD = { width: 252, height: 108 }

let seq = 0
function item(project: string, id: string, patch: Partial<Item> = {}): Item {
  seq += 1
  return {
    project,
    issue: { id, title: `工单 ${id}`, body: '', url: `u${seq}` },
    status: 'available',
    pr: { id: `p${seq}`, branch: `b${seq}`, head: 'h', base: 'dev' },
    ...patch,
  }
}

function modelOf(items: Item[]) {
  return buildGraphModel(items, items.map((it) => it.project))
}

// --- Path geometry helpers -------------------------------------------------
// Parse an SVG path made of absolute M / L / C commands into sampled points
// (each cubic sampled at t = 0, 0.25, 0.5, 0.75, 1) so tests can check the
// actual route geometry against card rectangles and canvas bounds, not just
// endpoints.
function samplePath(d: string): { x: number; y: number }[] {
  const tokens = d.split(/[,\s]+/).filter(Boolean)
  const points: { x: number; y: number }[] = []
  let i = 0
  let cmd = ''
  let cur = { x: 0, y: 0 }
  let start = { x: 0, y: 0 }
  const num = () => Number(tokens[i++])
  while (i < tokens.length) {
    if (Number.isNaN(Number(tokens[i]))) cmd = tokens[i++]
    if (cmd === 'M') {
      cur = { x: num(), y: num() }
      start = cur
      points.push({ ...cur })
      cmd = 'L'
    } else if (cmd === 'L') {
      cur = { x: num(), y: num() }
      points.push({ ...cur })
    } else if (cmd === 'C') {
      const c1 = { x: num(), y: num() }
      const c2 = { x: num(), y: num() }
      const p = { x: num(), y: num() }
      for (const t of [0.25, 0.5, 0.75]) {
        const u = 1 - t
        points.push({
          x: u * u * u * cur.x + 3 * u * u * t * c1.x + 3 * u * t * t * c2.x + t * t * t * p.x,
          y: u * u * u * cur.y + 3 * u * u * t * c1.y + 3 * u * t * t * c2.y + t * t * t * p.y,
        })
      }
      cur = p
      points.push({ ...cur })
    } else if (cmd === 'Z') {
      cur = start
    } else {
      throw new Error(`unsupported path command ${cmd}`)
    }
  }
  return points
}

function inRect(p: { x: number; y: number }, pos: { x: number; y: number }, pad = 1): boolean {
  return (
    p.x > pos.x + pad &&
    p.x < pos.x + CARD.width - pad &&
    p.y > pos.y + pad &&
    p.y < pos.y + CARD.height - pad
  )
}

function groupOf(items: Item[]): GraphLayoutGroup {
  const layout = buildGraphLayout(modelOf(items))
  expect(layout.groups.length).toBe(1)
  return layout.groups[0]
}

const keyOf = (project: string, id: string) => `${project}#${id}`

describe('buildGraphLayout grouping (25-item fixture)', () => {
  // The Issue's construction data: 20 independent items up front, then the
  // chains 21 → 22 → 23 and 24 → 25.
  const items: Item[] = []
  for (let i = 1; i <= 20; i++) items.push(item('proj', String(i)))
  items.push(item('proj', '21'))
  items.push(item('proj', '22', { blocked_by: ['proj#21'] }))
  items.push(item('proj', '23', { blocked_by: ['proj#22'] }))
  items.push(item('proj', '24'))
  items.push(item('proj', '25', { blocked_by: ['proj#24'] }))

  it('splits the fixture into two trees and 20 independent items', () => {
    const layout = buildGraphLayout(modelOf(items))
    expect(layout.groups.length).toBe(2)
    expect(layout.groups.map((g) => g.nodes.length)).toEqual([3, 2])
    expect(layout.groups.map((g) => g.edges.length)).toEqual([2, 1])
    expect(layout.isolated.length).toBe(20)
  })

  it('priority: a tree with a pending question / running / approval item first, then larger', () => {
    const items2 = items.map((it) =>
      it.issue.id === '25' ? { ...it, status: 'approval' } : it,
    )
    const layout = buildGraphLayout(modelOf(items2))
    expect(layout.groups[0].nodes.some((n) => n.item.status === 'approval')).toBe(true)
    expect(layout.groups.map((g) => g.nodes.length)).toEqual([2, 3])
  })

  it('lays the 3-node chain left to right and the 2-node chain compactly', () => {
    const [big, small] = buildGraphLayout(modelOf(items)).groups
    const bigLaid = layoutGroup(big, CARD)
    expect(bigLaid.positions.get(keyOf('proj', '21'))).toEqual({ x: 0, y: 0 })
    expect(bigLaid.positions.get(keyOf('proj', '22'))).toEqual({
      x: CARD.width + COLUMN_GAP,
      y: 0,
    })
    expect(bigLaid.positions.get(keyOf('proj', '23'))).toEqual({
      x: 2 * (CARD.width + COLUMN_GAP),
      y: 0,
    })
    expect(bigLaid.paths.length).toBe(2)
    expect(small.nodes.length).toBe(2)
  })
})

describe('layoutGroup same-layer ordering', () => {
  it('opposite-order branches: children reorder by parent barycenter to cut crossings', () => {
    // Root row P1,P2,P3; children A and B listed in the opposite order of
    // their parents (P1→B, P2→A+B, P3→A). Plain key order (A above B) forces
    // P3→A across P1→B; the barycenter pass must swap them to zero crossings.
    const p1 = item('p', '1')
    const p2 = item('p', '2')
    const p3 = item('p', '3')
    const a = item('p', '4', { blocked_by: ['p#2', 'p#3'] })
    const b = item('p', '5', { blocked_by: ['p#1', 'p#2'] })
    const g = groupOf([p1, p2, p3, a, b])
    const laid = layoutGroup(g, CARD)
    const bPos = laid.positions.get(keyOf('p', '5'))!
    const aPos = laid.positions.get(keyOf('p', '4'))!
    expect(bPos.y).toBeLessThan(aPos.y)
    expect(laid.paths.length).toBe(4)
    expect(laid.positions.size).toBe(5)
  })

  it('multi-parent convergence: the converging node appears once, all three edges visible', () => {
    const a = item('p', '1')
    const b = item('p', '2')
    const c = item('p', '3')
    const d = item('p', '4', { blocked_by: ['p#1', 'p#2', 'p#3'] })
    const g = groupOf([a, b, c, d])
    const laid = layoutGroup(g, CARD)
    expect(laid.positions.size).toBe(4)
    expect(laid.paths.length).toBe(3)
    const dPos = laid.positions.get(keyOf('p', '4'))!
    expect(dPos.x).toBe(CARD.width + COLUMN_GAP)
    expect(laid.width).toBe(CARD.width * 2 + COLUMN_GAP)
    // All three sources in the root column; d alone in the next.
    const parents = ['p#1', 'p#2', 'p#3'].map((k) => laid.positions.get(k)!)
    expect(parents.every((p) => p.x === 0)).toBe(true)
  })

  it('cross-layer edges: A → B → C and A → C keeps the direct edge with all layers', () => {
    const a = item('p', '1')
    const b = item('p', '2', { blocked_by: ['p#1'] })
    const c = item('p', '3', { blocked_by: ['p#1', 'p#2'] })
    const g = groupOf([a, b, c])
    const laid = layoutGroup(g, CARD)
    expect(laid.positions.get(keyOf('p', '3'))!.x).toBe(2 * (CARD.width + COLUMN_GAP))
    expect(laid.paths.length).toBe(3)
    // The skipping edge (A → C, span 2) is present and starts at A's right
    // edge and ends in front of C with arrow clearance.
    const skip = laid.paths.find((p) => p.edge.to === keyOf('p', '3') && p.edge.from === keyOf('p', '1'))!
    expect(skip).toBeTruthy()
    expect(skip.d.startsWith(`M ${CARD.width} ${CARD.height / 2}`)).toBe(true)
    expect(skip.d.endsWith(`${2 * (CARD.width + COLUMN_GAP) - 2} ${CARD.height / 2}`)).toBe(true)
  })
})

describe('layoutGroup cycles', () => {
  it('A → B → A completes layout, keeps both nodes and routes the back edge above into the top', () => {
    const a = item('p', '1', { blocked_by: ['p#2'] })
    const b = item('p', '2', { blocked_by: ['p#1'] })
    const g = groupOf([a, b])
    const laid = layoutGroup(g, CARD)
    expect(laid.positions.size).toBe(2)
    expect(laid.paths.length).toBe(2)
    // Every edge keeps its true direction: one path per directed edge.
    const dirs = laid.paths.map((p) => `${p.edge.from}->${p.edge.to}`).sort()
    expect(dirs).toEqual([`${keyOf('p', '1')}->${keyOf('p', '2')}`, `${keyOf('p', '2')}->${keyOf('p', '1')}`])
    // The back edge (B → A) leaves B's right edge and ends on A's top edge
    // centre, entering from above — never in front of column 0 at x < 0.
    const back = laid.paths.find((p) => p.edge.from === keyOf('p', '2'))!
    const from = laid.positions.get(keyOf('p', '2'))!
    const to = laid.positions.get(keyOf('p', '1'))!
    expect(back.d.startsWith(`M ${from.x + CARD.width} ${from.y + CARD.height / 2}`)).toBe(true)
    expect(back.d.endsWith(`${to.x + CARD.width / 2} ${to.y - 2}`)).toBe(true)
    // The whole route stays on the canvas; the top and right margins that
    // make that possible are part of the reported bounds.
    const pts = samplePath(back.d)
    expect(pts.every((p) => p.x >= 0 && p.y >= 0 && p.x <= laid.width && p.y <= laid.height)).toBe(true)
    expect(laid.height).toBe(CARD.height + 24)
    expect(laid.width).toBe(2 * CARD.width + COLUMN_GAP + 20)
    expect(pts.some((p) => p.y < to.y)).toBe(true)
  })

  it('a 3-cycle with a tail still lays every node and terminates', () => {
    const a = item('p', '1', { blocked_by: ['p#3'] })
    const b = item('p', '2', { blocked_by: ['p#1'] })
    const c = item('p', '3', { blocked_by: ['p#2'] })
    const d = item('p', '4', { blocked_by: ['p#3'] })
    const g = groupOf([a, b, c, d])
    const laid = layoutGroup(g, CARD)
    expect(laid.positions.size).toBe(4)
    expect(laid.paths.length).toBe(4)
  })
})

describe('layoutGroup routing geometry', () => {
  // The Lead's blocking fixture: 252×108 cards, A → B → C plus the direct
  // A → C. B occupies x ∈ [308, 560], y ∈ [0, 108]; the old straight dip
  // for A → C passed through it at t=.5 with (433, 70.5).
  const a = item('p', '1')
  const b = item('p', '2', { blocked_by: ['p#1'] })
  const c = item('p', '3', { blocked_by: ['p#1', 'p#2'] })

  it('the skipping A → C edge never crosses B and stays on the canvas', () => {
    const laid = layoutGroup(groupOf([a, b, c]), CARD)
    const skip = laid.paths.find((p) => p.edge.from === keyOf('p', '1') && p.edge.to === keyOf('p', '3'))!
    const bPos = laid.positions.get(keyOf('p', '2'))!
    const pts = samplePath(skip.d)
    expect(pts.every((p) => !inRect(p, bPos))).toBe(true)
    // All route points inside the canvas; the dip below the single row is
    // part of the reported height.
    expect(pts.every((p) => p.x >= 0 && p.y >= 0 && p.x <= laid.width && p.y <= laid.height)).toBe(true)
    expect(laid.height).toBe(CARD.height + 16)
    expect(laid.width).toBe(3 * CARD.width + 2 * COLUMN_GAP)
    // Endpoints unchanged: A's right edge → C's left edge with clearance.
    expect(skip.d.startsWith(`M ${CARD.width} ${CARD.height / 2}`)).toBe(true)
    expect(skip.d.endsWith(`${2 * (CARD.width + COLUMN_GAP) - 2} ${CARD.height / 2}`)).toBe(true)
  })

  it('same-row skips in a multi-row group travel along row-gap lanes clear of every card', () => {
    const c1 = item('p', '1')
    const c2 = item('p', '2')
    const mid = item('p', '3', { blocked_by: ['p#1'] })
    const d1 = item('p', '4', { blocked_by: ['p#1', 'p#3'] })
    const d2 = item('p', '5', { blocked_by: ['p#2', 'p#3'] })
    const laid = layoutGroup(groupOf([c1, c2, mid, d1, d2]), CARD)
    const cards = [...laid.positions.entries()]
    expect(laid.paths.length).toBe(5)
    for (const p of laid.paths) {
      const pts = samplePath(p.d)
      expect(pts.every((pt) => pt.x >= 0 && pt.y >= 0 && pt.x <= laid.width && pt.y <= laid.height)).toBe(true)
      // No route segment may cross any card that is not an endpoint of the
      // edge (endpoints touch the card border by design).
      for (const [key, pos] of cards) {
        if (key === p.edge.from || key === p.edge.to) continue
        expect(pts.some((pt) => inRect(pt, pos))).toBe(false)
      }
    }
  })

  it('two skip edges sharing one row gap get distinct, non-overlapping lanes', () => {
    const c1 = item('p', '1')
    const c2 = item('p', '2')
    const mid = item('p', '3', { blocked_by: ['p#1'] })
    const d1 = item('p', '4', { blocked_by: ['p#1', 'p#3'] })
    const d2 = item('p', '5', { blocked_by: ['p#2', 'p#3'] })
    const laid = layoutGroup(groupOf([c1, c2, mid, d1, d2]), CARD)
    // 1 → 4 and 2 → 5 both skip a layer on the same rows and share the one
    // row gap between rows 0 and 1.
    const skips = laid.paths.filter((p) => p.d.includes(' L '))
    expect(skips.length).toBe(2)
    // Lane heights of the flat middle segments all differ pairwise (the
    // lane y is the modal y along each route).
    const modeY = (d: string): number => {
      const counts = new Map<number, number>()
      for (const pt of samplePath(d)) counts.set(pt.y, (counts.get(pt.y) ?? 0) + 1)
      let best = 0
      let bestY = 0
      for (const [y, c] of counts) {
        if (c > best) {
          best = c
          bestY = y
        }
      }
      return bestY
    }
    const laneY = skips.map((p) => modeY(p.d))
    expect(new Set(laneY).size).toBe(2)
    expect(Math.abs(laneY[0] - laneY[1])).toBeGreaterThan(0)
  })

  it('a cross-layer loop (C → A with A → B → C) keeps every route inside the canvas', () => {
    const a2 = item('p', '1', { blocked_by: ['p#3'] })
    const b2 = item('p', '2', { blocked_by: ['p#1'] })
    const c2 = item('p', '3', { blocked_by: ['p#1', 'p#2'] })
    const laid = layoutGroup(groupOf([a2, b2, c2]), CARD)
    expect(laid.paths.length).toBe(4)
    for (const p of laid.paths) {
      const pts = samplePath(p.d)
      expect(pts.every((pt) => pt.x >= 0 && pt.y >= 0 && pt.x <= laid.width && pt.y <= laid.height)).toBe(true)
    }
    // The return edge C → A ends on A's top edge centre, not left of column 0.
    const back = laid.paths.find((p) => p.edge.from === keyOf('p', '3') && p.edge.to === keyOf('p', '1'))!
    expect(back).toBeTruthy()
    const aPos = laid.positions.get(keyOf('p', '1'))!
    expect(back.d.endsWith(`${aPos.x + CARD.width / 2} ${aPos.y - 2}`)).toBe(true)
  })

  it('adjacent diagonal edges stay inside their column gutter', () => {
    const p1 = item('p', '1')
    const p2 = item('p', '2')
    const child = item('p', '3', { blocked_by: ['p#1', 'p#2'] })
    const laid = layoutGroup(groupOf([p1, p2, child]), CARD)
    for (const p of laid.paths) {
      const from = laid.positions.get(p.edge.from)!
      const to = laid.positions.get(p.edge.to)!
      const pts = samplePath(p.d)
      const minX = from.x + CARD.width
      const maxX = to.x - 2
      expect(pts.every((pt) => pt.x >= minX - 0.5 && pt.x <= maxX + 0.5)).toBe(true)
      // Vertical extent stays between the two cards' mid heights — clear of
      // card interiors outside the gutter.
      const yLo = Math.min(from.y, to.y) + CARD.height / 2
      const yHi = Math.max(from.y, to.y) + CARD.height / 2
      expect(pts.every((pt) => pt.y >= yLo - 0.5 && pt.y <= yHi + 0.5)).toBe(true)
    }
    // Normal adjacent rows/columns stay compact: no routing margins here.
    expect(laid.height).toBe(2 * CARD.height + 16)
    expect(laid.width).toBe(2 * CARD.width + COLUMN_GAP)
  })

  it('a same-row skipping edge in a two-row group uses the gap below without extending bounds', () => {
    const p1 = item('p', '1')
    const p2 = item('p', '2', { blocked_by: ['p#1'] })
    const p3 = item('p', '3', { blocked_by: ['p#1', 'p#2'] })
    const below = item('p', '4', { blocked_by: ['p#3'] })
    const below2 = item('p', '5', { blocked_by: ['p#3'] })
    const laid = layoutGroup(groupOf([p1, p2, p3, below, below2]), CARD)
    // p4 and p5 hang below p3 in column 3, giving a row gap under rows 0/1.
    const skip = laid.paths.find((p) => p.edge.from === keyOf('p', '1') && p.edge.to === keyOf('p', '3'))!
    expect(laid.height).toBe(2 * CARD.height + 16)
    const pts = samplePath(skip.d)
    const midPos = laid.positions.get(keyOf('p', '2'))!
    expect(pts.every((p) => !inRect(p, midPos))).toBe(true)
    expect(pts.every((p) => p.x >= 0 && p.y >= 0 && p.x <= laid.width && p.y <= laid.height)).toBe(true)
  })
})

describe('layoutGroup edge preservation and waiting lines', () => {
  it('keeps waiting (dashed) edges distinguishable on the same pair only once', () => {
    const a = item('p', '1')
    const b = item('p', '2', { blocked_by: ['p#1'], waiting_for: ['p#1'] })
    const g = groupOf([a, b])
    const laid = layoutGroup(g, CARD)
    expect(laid.paths.length).toBe(1)
    expect(laid.paths[0].edge.waiting).toBe(true)
  })

  it('every group node gets a position; none duplicated or dropped', () => {
    const items: Item[] = []
    for (let i = 1; i <= 6; i++) {
      items.push(item('p', String(i), i > 1 ? { blocked_by: [`p#${i - 1}`] } : {}))
    }
    const laid = layoutGroup(groupOf(items), CARD)
    expect(laid.positions.size).toBe(6)
    const seen = new Set(laid.paths.map((p) => `${p.edge.from}->${p.edge.to}`))
    expect(seen.size).toBe(5)
    expect(laid.height).toBe(CARD.height)
    expect(laid.width).toBe(6 * CARD.width + 5 * COLUMN_GAP)
  })
})
