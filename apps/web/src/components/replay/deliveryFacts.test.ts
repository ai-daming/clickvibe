import { describe, expect, it } from 'vitest'
import type { PR } from '../../api/types'
import type { ReplayLane, ReplayReport } from './contracts'
import { deliveryFacts } from './format'

// Issue #846, issue-detail side: the four delivery facts (human approval,
// merge-queue waiting, actual merge, receipt pending verification) are each
// stated from recorded fields only. An approval summary names only the
// approval record's bound head and base, never inferring current validity.

const HEAD = 'a'.repeat(40)
const OTHER = 'b'.repeat(40)
const BASE = 'd'.repeat(40)
const OTHER_BASE = 'e'.repeat(40)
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
  it('states the approved binding head and base without inferring current validity', () => {
    const f = factsOf({ delivery: { approval: { head: HEAD, base: BASE }, pr: pr() } })
    expect(f['人工审批'].value).toContain('已批准')
    expect(f['人工审批'].value).toContain(HEAD.slice(0, 12))
    expect(f['人工审批'].value).toContain(BASE.slice(0, 12))
    expect(f['人工审批'].value).not.toContain('当前候选')
    expect(f['人工审批'].tone).toBe('ok')
  })

  it('shows the approved base even when the approved head matches the current head', () => {
    const f = factsOf({
      delivery: { approval: { head: HEAD, base: OTHER_BASE }, pr: pr({ head: HEAD, base: BASE }) },
    })
    expect(f['人工审批'].value).toContain(OTHER_BASE.slice(0, 12))
    expect(f['人工审批'].value).not.toContain('当前候选')
    expect(f['人工审批'].value).not.toContain(BASE.slice(0, 12))
  })

  it('names an inherited old-candidate approval binding without comparing it to the current head', () => {
    const f = factsOf({ delivery: { approval: { head: OTHER, base: BASE }, pr: pr() } })
    expect(f['人工审批'].value).toContain(OTHER.slice(0, 12))
    expect(f['人工审批'].value).toContain(BASE.slice(0, 12))
    expect(f['人工审批'].value).not.toContain(HEAD.slice(0, 12))
    expect(f['人工审批'].value).not.toContain('当前候选')
  })

  it('stays conservative when the approval binding head or base is missing', () => {
    const noHead = factsOf({ delivery: { approval: { actor: 'u', base: BASE }, pr: pr() } })
    expect(noHead['人工审批'].value).toContain('已记录人工批准凭据')
    expect(noHead['人工审批'].value).toContain('候选 未记录')
    expect(noHead['人工审批'].value).toContain(BASE.slice(0, 12))
    expect(noHead['人工审批'].value).not.toContain('已批准（')
    expect(noHead['人工审批'].tone).toBe('info')

    const noBase = factsOf({
      delivery: { approval: { head: HEAD }, pr: pr({ head: HEAD, base: BASE }) },
    })
    expect(noBase['人工审批'].value).toContain('已批准')
    expect(noBase['人工审批'].value).toContain(HEAD.slice(0, 12))
    expect(noBase['人工审批'].value).toContain('基线 未记录')
    expect(noBase['人工审批'].value).not.toContain('当前候选')
    expect(noBase['人工审批'].tone).toBe('info')

    const noPR = factsOf({ delivery: { approval: { head: HEAD, base: BASE } } })
    expect(noPR['人工审批'].value).toBe(
      `已批准（绑定候选 ${HEAD.slice(0, 12)}，基线 ${BASE.slice(0, 12)}）`,
    )
    expect(noPR['人工审批'].value).not.toContain('当前候选')
  })

  it('marks an approval hold as waiting even when an old candidate approval trace survives', () => {
    const f = factsOf({
      delivery: { hold: 'approval', approval: { head: OTHER, base: BASE }, pr: pr() },
    })
    expect(f['人工审批'].value).toContain('等待人工批准')
    expect(f['人工审批'].value).toContain(OTHER.slice(0, 12))
    expect(f['人工审批'].value).toContain(BASE.slice(0, 12))
    expect(f['人工审批'].value).not.toContain('已批准（')
    expect(f['人工审批'].tone).toBe('warn')

    const sameHead = factsOf({
      delivery: { hold: 'approval', approval: { head: HEAD, base: BASE }, pr: pr() },
    })
    expect(sameHead['人工审批'].value).toContain('等待人工批准')
    expect(sameHead['人工审批'].tone).toBe('warn')
  })

  it('states the approval hold when no current approval trace is recorded', () => {
    const f = factsOf({ delivery: { hold: 'approval' } })
    expect(f['人工审批'].value).toContain('等待人工批准')
    expect(f['人工审批'].value).toContain('未记录批准凭据')
    expect(f['人工审批'].tone).toBe('warn')

    const withHistory = factsOf({
      delivery: { hold: 'approval', approvals: [{ head: OTHER, base: BASE }] },
    })
    expect(withHistory['人工审批'].value).toContain('历史批准 1 条')
    expect(withHistory['人工审批'].tone).toBe('warn')
  })

  it('keeps retained historical approvals distinct from the current delivery approval', () => {
    const f = factsOf({ delivery: { approvals: [{ head: OTHER, base: BASE }] } })
    expect(f['人工审批'].value).toContain('未记录当前交付批准凭据')
    expect(f['人工审批'].value).toContain('历史批准 1 条')
    expect(f['人工审批'].tone).toBe('info')
  })

  it('keeps a missing approval explicit instead of a zero or an approval', () => {
    const f = factsOf({})
    expect(f['人工审批'].value).toBe('未记录人工批准凭据')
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
    expect(f['合并队列'].value).toContain('残留队列记录（队列重验中）')
    expect(f['合并队列'].value).not.toContain('等待合并')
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
    expect(notMerged['实际合入'].tone).toBe('info')
  })

  it('marks the merge result pending verification for a pre-merge failure projection (needs_input, merge, merged=false)', () => {
    const f = factsOf({
      delivery: { hold: 'needs_input', pending: 'merge', pr: pr({ merged: false }) },
    })
    expect(f['实际合入'].value).toContain('合入结果待核实')
    expect(f['实际合入'].value).not.toContain('尚未合入')
    expect(f['实际合入'].tone).toBe('warn')
    expect(f['平台回执'].value).toBe('合入步骤待核实（merge；无法确认合入请求是否已发出）')
    expect(f['平台回执'].value).not.toContain('平台写入')
    expect(f['平台回执'].value).not.toContain('回执')
    expect(f['平台回执'].tone).toBe('warn')
  })

  it('keeps a merge pending marker neutral when no request issue evidence is recorded', () => {
    for (const delivery of [
      { pending: 'merge' },
      { pending: 'merge', pr: { id: '#1', branch: 'b', head: HEAD, base: BASE } },
    ]) {
      const f = factsOf({ delivery })
      expect(f['实际合入'].value).toContain('合入结果待核实')
      expect(f['实际合入'].value).not.toContain('尚未合入')
      expect(f['平台回执'].value).toBe('合入步骤待核实（merge；无法确认合入请求是否已发出）')
      expect(f['平台回执'].value).not.toContain('平台写入')
      expect(f['平台回执'].value).not.toContain('回执')
      expect(f['平台回执'].tone).toBe('warn')
    }
  })

  it('reads a recorded merge before a leftover merge pending marker', () => {
    const f = factsOf({
      delivery: { hold: 'needs_input', pending: 'merge', pr: pr({ merged: true }) },
    })
    expect(f['实际合入'].value).toBe('已合入（平台记录）')
    expect(f['实际合入'].tone).toBe('ok')
    expect(f['平台回执'].value).toBe('平台已合入；残留待办标记「merge」')
    expect(f['平台回执'].value).not.toContain('待核实')
    expect(f['平台回执'].value).not.toContain('无法确认')
    expect(f['平台回执'].tone).toBe('info')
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

  it('keeps platform-step pending markers as pending verification without claiming a write was issued', () => {
    for (const step of ['publish', 'review', 'close']) {
      const f = factsOf({ delivery: { pending: step } })
      expect(f['平台回执'].value).toBe(`待核实：步骤「${step}」（无法确认请求是否已发出）`)
      expect(f['平台回执'].value).not.toContain('平台写入')
      expect(f['平台回执'].value).not.toContain('回执')
      expect(f['平台回执'].tone).toBe('warn')
    }
  })

  it('does not call a pre-merge pending marker unknown when the platform recorded the merge', () => {
    for (const step of ['publish', 'review', 'merge']) {
      const f = factsOf({ delivery: { pending: step, pr: pr({ merged: true }) } })
      expect(f['平台回执'].value).toBe(`平台已合入；残留待办标记「${step}」`)
      expect(f['平台回执'].value).not.toContain('待核实')
      expect(f['平台回执'].tone).toBe('info')
    }
    // Closing the issue is still genuinely pending after the merge.
    const close = factsOf({ delivery: { pending: 'close', pr: pr({ merged: true }) } })
    expect(close['平台回执'].value).toBe('待核实：步骤「close」（无法确认请求是否已发出）')
    expect(close['平台回执'].value).not.toContain('平台写入')
    expect(close['平台回执'].value).not.toContain('回执')
    expect(close['平台回执'].tone).toBe('warn')
  })

  it('reads internal pending steps as the Server to-do, never a platform-receipt unknown', () => {
    for (const step of ['gate', 'checks', 'lane']) {
      const f = factsOf({ delivery: { pending: step } })
      expect(f['平台回执'].value).toContain('待办步骤')
      expect(f['平台回执'].value).toContain(step)
      expect(f['平台回执'].value).not.toContain('待核实')
      expect(f['平台回执'].tone).toBe('info')
    }
  })

  it('stays conservative for an unrecognized pending step', () => {
    const f = factsOf({ delivery: { pending: 'future-step' } })
    expect(f['平台回执'].value).toContain('待办步骤')
    expect(f['平台回执'].value).toContain('future-step')
    expect(f['平台回执'].value).toContain('类型未识别')
    expect(f['平台回执'].value).not.toContain('待核实')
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
