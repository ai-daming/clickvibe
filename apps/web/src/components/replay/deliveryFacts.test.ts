import { describe, expect, it } from 'vitest'
import type { PR } from '../../api/types'
import type { ReplayLane, ReplayReport } from './contracts'
import { deliveryFacts } from './format'

// Issue #846, issue-detail side: the four delivery facts (human approval,
// merge-queue waiting, actual merge, receipt pending verification) are each
// stated from recorded fields only. Absence stays explicit; a queue slot
// without a recorded platform merge is never presented as merged, an
// approval trace names the version it binds, and internal pending steps are
// never misread as an unknown platform receipt.

const HEAD = 'a'.repeat(40)
const OTHER = 'b'.repeat(40)
const BASE = 'd'.repeat(40)
const lane: ReplayLane = { stage: 'checks', head: HEAD }

function pr(patch: Partial<PR> = {}): PR {
  return { id: '#1', branch: 'b', head: HEAD, base: BASE, merged: false, ...patch }
}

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
  it('states an approval bound to the current candidate from the recorded trace', () => {
    const f = factsOf({ delivery: { approval: { head: HEAD }, pr: pr() } })
    expect(f['人工审批'].value).toContain('已记录人工批准凭据')
    expect(f['人工审批'].value).toContain('已批准')
    expect(f['人工审批'].value).toContain('绑定当前候选')
    expect(f['人工审批'].value).toContain(HEAD.slice(0, 12))
    expect(f['人工审批'].tone).toBe('ok')
  })

  it('names an inherited old-candidate approval instead of equating it with the current candidate', () => {
    const f = factsOf({ delivery: { approval: { head: OTHER }, pr: pr() } })
    expect(f['人工审批'].value).toContain(OTHER.slice(0, 12))
    expect(f['人工审批'].value).toContain(HEAD.slice(0, 12))
    expect(f['人工审批'].value).toContain('不同')
    expect(f['人工审批'].value).toContain('旧候选')
    expect(f['人工审批'].tone).toBe('warn')
  })

  it('stays conservative when the approval binding or current candidate field is missing', () => {
    const noHead = factsOf({ delivery: { approval: { actor: 'u' }, pr: pr() } })
    expect(noHead['人工审批'].value).toContain('已记录人工批准凭据')
    expect(noHead['人工审批'].value).toContain('绑定版本未记录')
    expect(noHead['人工审批'].value).not.toContain('已批准（')
    expect(noHead['人工审批'].tone).toBe('info')

    const noCurrent = factsOf({ delivery: { approval: { head: HEAD } } })
    expect(noCurrent['人工审批'].value).toContain('当前候选未记录')
    expect(noCurrent['人工审批'].value).toContain('不判作当前候选已批准')
    expect(noCurrent['人工审批'].tone).toBe('info')
  })

  it('marks an approval hold as waiting even when an old candidate approval trace survives', () => {
    const f = factsOf({
      delivery: { hold: 'approval', approval: { head: OTHER }, pr: pr() },
    })
    expect(f['人工审批'].value).toContain('等待人工批准')
    expect(f['人工审批'].value).toContain(OTHER.slice(0, 12))
    expect(f['人工审批'].value).toContain('可能为旧候选保留')
    expect(f['人工审批'].value).toContain('不判作当前已批准')
    expect(f['人工审批'].tone).toBe('warn')

    const sameHead = factsOf({
      delivery: { hold: 'approval', approval: { head: HEAD }, pr: pr() },
    })
    expect(sameHead['人工审批'].value).toContain('等待人工批准')
    expect(sameHead['人工审批'].tone).toBe('warn')
  })

  it('states the approval hold when no current approval trace is recorded', () => {
    const f = factsOf({ delivery: { hold: 'approval' } })
    expect(f['人工审批'].value).toContain('等待人工批准')
    expect(f['人工审批'].value).toContain('未记录人工批准凭据')
    expect(f['人工审批'].tone).toBe('warn')

    const withHistory = factsOf({
      delivery: { hold: 'approval', approvals: [{ head: OTHER }] },
    })
    expect(withHistory['人工审批'].value).toContain('历史批准 1 条')
    expect(withHistory['人工审批'].value).toContain('不判作当前已批准')
  })

  it('keeps retained historical approvals distinct from the current delivery approval', () => {
    const f = factsOf({ delivery: { approvals: [{ head: OTHER }] } })
    expect(f['人工审批'].value).toContain('当前交付未记录人工批准凭据')
    expect(f['人工审批'].value).toContain('历史批准 1 条')
    expect(f['人工审批'].value).toContain('不判作当前已批准')
    expect(f['人工审批'].tone).toBe('info')
  })

  it('keeps a missing approval explicit instead of a zero or an approval', () => {
    const f = factsOf({})
    expect(f['人工审批'].value).toContain('未记录人工批准凭据')
    expect(f['人工审批'].value).toContain('不判作已批准')
  })

  it('describes queue stages including re-verification without raw stage confusion', () => {
    expect(factsOf({ lane })['合并队列'].value).toBe('等待合并（等待托管检查）')
    expect(factsOf({ lane: { head: HEAD, stage: 'verify' } })['合并队列'].value).toBe(
      '等待合并（队列重验中）',
    )
    expect(factsOf({ lane: { head: HEAD, stage: 'wait' } })['合并队列'].value).toBe(
      '等待合并（等待按序重验）',
    )
    expect(factsOf({ lane: { head: HEAD, stage: 'publish' } })['合并队列'].value).toBe(
      '等待合并（正在按序合入）',
    )
    expect(factsOf({ lane: { head: HEAD, stage: 'custom' } })['合并队列'].value).toBe(
      '等待合并（阶段 custom）',
    )
    expect(factsOf({ lane: { head: HEAD } })['合并队列'].value).toBe('等待合并（阶段未记录）')

    const hasDelivery = factsOf({
      delivery: { pr: pr() },
      lane: { head: HEAD, stage: 'wait' },
    })
    expect(hasDelivery['合并队列'].value).toBe('等待合并（等待前序候选）')
    expect(hasDelivery['合并队列'].tone).toBe('warn')
  })

  it('marks a queue hold as waiting for merge even without a lane record', () => {
    const f = factsOf({ delivery: { hold: 'queue' } })
    expect(f['合并队列'].value).toBe('等待合并（队列位置未记录）')
    expect(f['合并队列'].tone).toBe('warn')
  })

  it('keeps a surviving re-verification lane slot from contradicting a recorded merge', () => {
    const f = factsOf({
      lane: { stage: 'verify', head: HEAD },
      delivery: { pr: pr({ merged: true }) },
    })
    expect(f['合并队列'].value).toContain('已合入')
    expect(f['合并队列'].value).toContain('队列重验中')
    expect(f['合并队列'].value).not.toContain('等待合并')
    expect(f['合并队列'].value).toContain('以合入事实为准')
    expect(f['合并队列'].tone).toBe('info')
    expect(f['实际合入'].value).toContain('已合入')
    expect(f['实际合入'].tone).toBe('ok')
  })

  it('states the actual merge only from the recorded platform fact', () => {
    const merged = factsOf({ delivery: { pr: pr({ merged: true }) } })
    expect(merged['实际合入'].value).toContain('已合入')
    expect(merged['实际合入'].tone).toBe('ok')
    const notMerged = factsOf({ delivery: { pr: pr({ merged: false }) } })
    expect(notMerged['实际合入'].value).toContain('尚未合入')
  })

  it('never reads a vanished queue as merged when the platform fact is unrecorded', () => {
    const inQueue = factsOf({ lane: { head: HEAD } })
    expect(inQueue['实际合入'].value).toMatch(/^未记录/)
    const vanished = factsOf({})
    expect(vanished['实际合入'].value).toContain('队列消失不判作已合入')
    const unknown = factsOf({ delivery: { pr: { id: '#1', branch: 'b', head: HEAD, base: BASE } } })
    expect(unknown['实际合入'].value).toMatch(/^未记录/)
    expect(unknown['实际合入'].tone).toBe('info')
  })

  it('reads platform-write pending steps as a receipt pending verification', () => {
    for (const step of ['publish', 'review', 'merge', 'close']) {
      const f = factsOf({ delivery: { pending: step } })
      expect(f['平台回执'].value).toContain('待核实')
      expect(f['平台回执'].value).toContain(step)
      expect(f['平台回执'].value).toContain('不重复写入')
      expect(f['平台回执'].tone).toBe('warn')
    }
  })

  it('does not call a pre-merge pending marker unknown when the platform recorded the merge', () => {
    for (const step of ['publish', 'review', 'merge']) {
      const f = factsOf({ delivery: { pending: step, pr: pr({ merged: true }) } })
      expect(f['平台回执'].value).toContain('待办标记')
      expect(f['平台回执'].value).toContain(step)
      expect(f['平台回执'].value).toContain('早于已合入')
      expect(f['平台回执'].value).toContain('不判作平台回执未知')
      expect(f['平台回执'].value).not.toContain('待核实')
      expect(f['平台回执'].tone).toBe('info')
    }
    // Closing the issue is still genuinely pending after the merge.
    const close = factsOf({ delivery: { pending: 'close', pr: pr({ merged: true }) } })
    expect(close['平台回执'].value).toContain('待核实')
    expect(close['平台回执'].value).toContain('close')
    expect(close['平台回执'].tone).toBe('warn')
  })

  it('reads internal pending steps as the Server to-do, never a platform-receipt unknown', () => {
    for (const step of ['gate', 'checks', 'lane']) {
      const f = factsOf({ delivery: { pending: step } })
      expect(f['平台回执'].value).toContain('待办步骤')
      expect(f['平台回执'].value).toContain(step)
      expect(f['平台回执'].value).toContain('不表示平台回执未知')
      expect(f['平台回执'].value).not.toContain('待核实')
      expect(f['平台回执'].tone).toBe('info')
    }
  })

  it('stays conservative for an unrecognized pending step', () => {
    const f = factsOf({ delivery: { pending: 'future-step' } })
    expect(f['平台回执'].value).toContain('待办步骤')
    expect(f['平台回执'].value).toContain('future-step')
    expect(f['平台回执'].value).toContain('类型未识别')
    expect(f['平台回执'].value).toContain('不判作平台回执未知')
    expect(f['平台回执'].tone).toBe('info')
  })

  it('keeps an absent pending step explicit instead of a confirmed receipt', () => {
    const f = factsOf({})
    expect(f['平台回执'].value).toMatch(/^未记录/)
    expect(f['平台回执'].tone).toBe('info')
  })

  it('returns all four facts for every delivery state', () => {
    expect(deliveryFacts(undefined, undefined)).toHaveLength(4)
    expect(deliveryFacts({ pending: 'gate' }, lane)).toHaveLength(4)
  })
})
