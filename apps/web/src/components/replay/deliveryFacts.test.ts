import { describe, expect, it } from 'vitest'
import type { ReplayDelivery, ReplayLane, ReplayReport } from './contracts'
import { deliveryFacts } from './format'

// Issue #846, issue-detail side: the four delivery facts (human approval,
// merge-queue waiting, actual merge, receipt pending verification) are each
// stated from recorded fields only. Absence stays explicit; a queue slot
// without a recorded platform merge is never presented as merged.

const lane: ReplayLane = { stage: 'checks', head: 'h'.repeat(40) }
const laneNoStage: ReplayLane = { head: 'h'.repeat(40) }

function report(partial: Partial<ReplayReport>): ReplayReport {
  return {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    notes: [],
    ...partial,
  }
}

function factsOf(partial: Partial<ReplayReport>) {
  const r = report(partial)
  const facts = deliveryFacts(r.delivery, r.lane)
  return Object.fromEntries(facts.map((f) => [f.label, f]))
}

describe('deliveryFacts (#846 issue-detail delivery status)', () => {
  it('states an approved delivery from the recorded approval credential only', () => {
    const f = factsOf({ delivery: { approval: { head: 'h'.repeat(40) } } })
    expect(f['人工审批'].value).toContain('已批准')
    expect(f['人工审批'].tone).toBe('ok')
  })

  it('marks an approval hold as waiting, never as approved', () => {
    const f = factsOf({ delivery: { hold: 'approval' } })
    expect(f['人工审批'].value).toContain('等待人工批准')
    expect(f['人工审批'].tone).toBe('warn')
  })

  it('keeps a missing approval explicit instead of a zero or an approval', () => {
    const f = factsOf({})
    expect(f['人工审批'].value).toMatch(/^未记录/)
  })

  it('marks a queue lane as waiting for merge with its recorded stage', () => {
    const f = factsOf({ lane })
    expect(f['合并队列'].value).toContain('等待合并')
    expect(f['合并队列'].value).toContain('checks')
    expect(f['合并队列'].tone).toBe('warn')
  })

  it('marks a queue hold as waiting for merge even without a lane record', () => {
    const f = factsOf({ delivery: { hold: 'queue' } })
    expect(f['合并队列'].value).toContain('等待合并')
  })

  it('states the actual merge only from the recorded platform fact', () => {
    const merged = factsOf({ delivery: { pr: { id: '#1', branch: 'b', head: 'h', base: 'd', merged: true } } })
    expect(merged['实际合入'].value).toContain('已合入')
    expect(merged['实际合入'].tone).toBe('ok')
    const notMerged = factsOf({ delivery: { pr: { id: '#1', branch: 'b', head: 'h', base: 'd', merged: false } } })
    expect(notMerged['实际合入'].value).toContain('尚未合入')
  })

  it('never reads a vanished queue as merged when the platform fact is unrecorded', () => {
    // lane present but no delivery record
    const inQueue = factsOf({ lane: laneNoStage })
    expect(inQueue['实际合入'].value).toMatch(/^未记录/)
    // lane disappeared (no lane, no delivery)
    const vanished = factsOf({})
    expect(vanished['实际合入'].value).toContain('队列消失不判作已合入')
    // unrecorded merged flag with a PR present
    const unknown = factsOf({ delivery: { pr: { id: '#1', branch: 'b', head: 'h', base: 'd' } } })
    expect(unknown['实际合入'].value).toMatch(/^未记录/)
  })

  it('marks a recorded pending step as a receipt pending verification', () => {
    const d: ReplayDelivery = { pending: 'publish' }
    const f = factsOf({ delivery: d })
    expect(f['平台回执'].value).toContain('待核实')
    expect(f['平台回执'].value).toContain('publish')
    expect(f['平台回执'].tone).toBe('warn')
  })

  it('keeps an absent pending step explicit instead of a confirmed receipt', () => {
    const f = factsOf({})
    expect(f['平台回执'].value).toMatch(/^未记录/)
  })

  it('renders the status strip for every delivery state including no records', () => {
    const r = report({})
    expect(deliveryFacts(r.delivery, r.lane)).toHaveLength(4)
  })
})
