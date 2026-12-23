// Display labels and duration formatting for the replay view.
import { formatDuration } from '../ops/runtimeModel'
import type { ReplayApproval, ReplayDelivery } from './contracts'


export function shortSha(v: string | undefined): string {
  const s = (v ?? '').trim()
  if (!s) return '未记录'
  return s.length > 12 ? s.slice(0, 12) : s
}

export function fmtMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) return '未记录'
  if (!Number.isFinite(ms) || ms < 0) return '未记录'
  if (ms < 1000) return `${Math.round(ms)} 毫秒`
  return formatDuration(Math.round(ms / 1000))
}

export function fmtSeconds(sec: number | null | undefined): string {
  if (sec === null || sec === undefined) return '未记录'
  if (!Number.isFinite(sec) || sec < 0) return '未记录'
  return formatDuration(sec)
}

export const ROLE_NAME: Record<string, string> = {
  lead: 'Lead',
  worker: 'Worker',
  reviewer: 'Reviewer',
  system: '团队',
  runner: 'Runner',
  human: '用户',
  server: 'Server',
  connector: '渠道',
}

export function roleName(role: string | undefined): string {
  if (!role) return '角色未记录'
  return ROLE_NAME[role] ?? role
}

export function decisionName(d: string | undefined): string {
  switch (d) {
    case 'approve':
      return '批准'
    case 'changes':
      return '要求修改'
    case 'wait':
      return '等待外部条件'
    case 'invite':
      return '评审邀请（不构成结论）'
    case 'reset':
      return '设计重置（不构成结论）'
    default:
      return d || '结论未记录'
  }
}

export function reviewKindName(k: string | undefined): string {
  switch (k) {
    case undefined:
    case '':
    case 'delivery':
      return '交付审查'
    case 'specialist':
      return '专项审查'
    case 'consult':
      return '咨询（不阻塞交付）'
    default:
      return k
  }
}

export function severityName(s: string | undefined): string {
  switch (s) {
    case 'blocker':
      return '阻塞'
    case 'suggestion':
      return '建议'
    case 'gap':
      return '缺口'
    case 'reset':
      return '重置'
    default:
      return s || '级别未记录'
  }
}

export function findingStatusName(s: string | undefined): string {
  switch (s) {
    case 'open':
      return '未解决'
    case 'resolved':
      return '已解决'
    case 'overturned':
      return '已推翻'
    case undefined:
    case '':
      return '状态未记录'
    default:
      return s
  }
}

export function holdName(h: string | undefined): string {
  switch (h) {
    case 'approval':
      return '等待人工批准'
    case 'queue':
      return '等待合并队列'
    case 'paused':
      return '已暂停，等待人工处理'
    case 'needs_input':
      return '等待答复'
    case 'cancelled':
      return '已取消'
    case 'closed':
      return '已交付关闭'
    case undefined:
    case '':
      return '未记录'
    default:
      return h
  }
}

export function waitKindName(k: string | undefined): string {
  switch (k) {
    case 'checks':
      return '托管 CI 检查'
    case 'merge':
      return '合入重试'
    case 'publish':
      return '发布重试'
    case 'review':
      return '审查写入重试'
    case 'close':
      return '关闭工单重试'
    case 'model':
      return '模型服务退避'
    case 'claim':
      return '领取退避'
    case 'remote':
      return '远端读取退避'
    case 'queue':
      return '合并队列等待'
    case undefined:
    case '':
      return '等待类型未记录'
    default:
      return k
  }
}

/**
 * Pending values record only the step the Server still owes, per
 * collaboration.go projectDelivery. A platform-bound step (publish, review,
 * merge, close) may or may not have issued a request yet: the Server writes
 * the same pending marker before a write as well as after an unconfirmed one
 * (for example delivery.go landRead sets Pending="merge", PreMerge=true when
 * a pre-merge read fails). Internal waits (gate, checks, lane) are the
 * Server's own to-do and never a platform-receipt unknown.
 */
const PLATFORM_STEP_PENDING = new Set(['publish', 'review', 'merge', 'close'])
const INTERNAL_PENDING: Record<string, string> = {
  gate: '等待托管门禁/审批前检查',
  checks: '等待托管检查结果',
  lane: '等待合并队列',
}

function laneStageText(stage: string | undefined, hasDelivery: boolean): string | undefined {
  switch (stage) {
    case 'wait':
      return hasDelivery ? '等待前序候选' : '等待按序重验'
    case 'verify':
      return '队列重验中'
    case 'checks':
      return '等待托管检查'
    case 'publish':
      return '正在按序合入'
    case undefined:
    case '':
      return undefined
    default:
      return `阶段 ${stage}`
  }
}

/**
 * Four separate delivery facts for issue #846 (issue-detail side): human
 * approval, merge-queue waiting, actual merge and a receipt still pending
 * verification. Each fact is stated from recorded fields only; absence is
 * explicit and never rendered as a positive result. A disappeared queue
 * slot is never read as merged — that requires the platform fact.
 */
export interface DeliveryFact {
  label: string
  value: string
  tone: 'ok' | 'warn' | 'info'
}

function approvalBinding(a: ReplayApproval): string {
  const head = a.head?.trim()
  const base = a.base?.trim()
  return `候选 ${head ? shortSha(head) : '未记录'}，基线 ${base ? shortSha(base) : '未记录'}`
}

/** The receipt fact for a recorded pending step; internal steps are to-dos. */
export function pendingStepFact(delivery: ReplayDelivery | undefined): { text: string; tone: DeliveryFact['tone'] } {
  const step = delivery?.pending
  if (!step) {
    return { text: '未记录待核实回执', tone: 'info' }
  }
  if (PLATFORM_STEP_PENDING.has(step)) {
    // A pre-merge pending marker on an already merged platform record is stale.
    if (delivery?.pr?.merged === true && step !== 'close') {
      return { text: `平台已合入；残留待办标记「${step}」`, tone: 'info' }
    }
    // The marker alone does not prove a request was issued: merge is also
    // persisted by landRead before any merge write on a deterministic read
    // failure, and the other steps share the pre-write save window. State
    // only that the step is pending verification.
    if (step === 'merge') {
      return { text: '合入步骤待核实（merge；无法确认合入请求是否已发出）', tone: 'warn' }
    }
    return { text: `待核实：步骤「${step}」（无法确认请求是否已发出）`, tone: 'warn' }
  }
  const internal = INTERNAL_PENDING[step]
  if (internal) {
    return { text: `待办步骤「${step}」（${internal}）`, tone: 'info' }
  }
  return { text: `待办步骤「${step}」（类型未识别）`, tone: 'info' }
}

function approvalFact(delivery: ReplayDelivery | undefined): DeliveryFact {
  const a = delivery?.approval
  // A recorded approval names only the candidate it bound; it does not
  // establish that a later head/base is approved. An approval hold wins.
  if (delivery?.hold === 'approval') {
    if (a) {
      return {
        label: '人工审批',
        value: `等待人工批准（已记录凭据绑定${approvalBinding(a)}）`,
        tone: 'warn',
      }
    }
    const history = delivery.approvals?.length ?? 0
    return {
      label: '人工审批',
      value: history
        ? `等待人工批准（未记录批准凭据；历史批准 ${history} 条）`
        : '等待人工批准（未记录批准凭据）',
      tone: 'warn',
    }
  }
  if (a) {
    const head = a.head?.trim()
    const base = a.base?.trim()
    if (!head) {
      return {
        label: '人工审批',
        value: `已记录人工批准凭据（绑定${approvalBinding(a)}）`,
        tone: 'info',
      }
    }
    return {
      label: '人工审批',
      value: `已批准（绑定${approvalBinding(a)}）`,
      tone: base ? 'ok' : 'info',
    }
  }
  const history = delivery?.approvals?.length ?? 0
  if (history > 0) {
    return {
      label: '人工审批',
      value: `未记录当前交付批准凭据（历史批准 ${history} 条）`,
      tone: 'info',
    }
  }
  return { label: '人工审批', value: '未记录人工批准凭据', tone: 'info' }
}

export function deliveryFacts(
  delivery: ReplayDelivery | undefined,
  lane: { stage?: string } | undefined,
): DeliveryFact[] {
  const approval = approvalFact(delivery)

  const mergedRecorded = delivery?.pr?.merged
  let queue: DeliveryFact
  // A surviving lane slot (for example a re-verification record) must not
  // contradict a recorded platform merge.
  if (mergedRecorded === true) {
    const stage = lane ? laneStageText(lane.stage, true) : undefined
    queue = {
      label: '合并队列',
      value: lane
        ? `已合入（平台记录）；残留队列记录${stage ? `（${stage}）` : ''}`
        : '未记录在合并队列',
      tone: 'info',
    }
  } else if (lane) {
    const stage = laneStageText(lane.stage, !!delivery)
    queue = {
      label: '合并队列',
      value: stage ? `等待合并（${stage}）` : '等待合并（阶段未记录）',
      tone: 'warn',
    }
  } else if (delivery?.hold === 'queue') {
    queue = { label: '合并队列', value: '等待合并（队列位置未记录）', tone: 'warn' }
  } else {
    queue = { label: '合并队列', value: '未记录在合并队列', tone: 'info' }
  }

  let merged: DeliveryFact
  if (delivery?.pr?.merged === true) {
    merged = { label: '实际合入', value: '已合入（平台记录）', tone: 'ok' }
  } else if (delivery?.pending === 'merge') {
    // The recorded PR state may predate the pending merge step.
    merged = { label: '实际合入', value: '合入结果待核实（待补步骤 merge）', tone: 'warn' }
  } else if (delivery?.pr?.merged === false) {
    merged = { label: '实际合入', value: '尚未合入（平台记录）', tone: 'info' }
  } else {
    merged = {
      label: '实际合入',
      value: '未记录（队列消失不判作已合入）',
      tone: 'info',
    }
  }

  const pending = pendingStepFact(delivery)
  const receipt: DeliveryFact = { label: '平台回执', value: pending.text, tone: pending.tone }

  return [approval, queue, merged, receipt]
}
