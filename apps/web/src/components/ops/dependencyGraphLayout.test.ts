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
  it('A → B → A completes layout, keeps both nodes and arcs the back edge', () => {
    const a = item('p', '1', { blocked_by: ['p#2'] })
    const b = item('p', '2', { blocked_by: ['p#1'] })
    const g = groupOf([a, b])
    const laid = layoutGroup(g, CARD)
    expect(laid.positions.size).toBe(2)
    expect(laid.paths.length).toBe(2)
    // Every edge keeps its true direction: one path per directed edge.
    const dirs = laid.paths.map((p) => `${p.edge.from}->${p.edge.to}`).sort()
    expect(dirs).toEqual([`${keyOf('p', '1')}->${keyOf('p', '2')}`, `${keyOf('p', '2')}->${keyOf('p', '1')}`])
    // The back edge (B → A) arcs above the cards, not straight between them:
    // control points lift above min(y1, y2) by at least 36.
    const back = laid.paths.find((p) => p.edge.from === keyOf('p', '2'))!
    const from = laid.positions.get(keyOf('p', '2'))!
    const to = laid.positions.get(keyOf('p', '1'))!
    const x1 = from.x + CARD.width
    expect(back.d.startsWith(`M ${x1} ${CARD.height / 2}`)).toBe(true)
    const lift = Math.max(36, Math.abs(x1 - (to.x - 2)) * 0.25)
    expect(back.d).toContain(`${CARD.height / 2 - lift}`)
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
