// Display labels and duration formatting for the replay view.
import { formatDuration } from '../ops/runtimeModel'
import type { ReplayDelivery } from './contracts'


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
 * collaboration.go projectDelivery. A platform write (publish, review,
 * merge, close) may have an unconfirmed outcome; internal waits (gate,
 * checks, lane) are the Server's own to-do and never a platform-receipt
 * unknown.
 */
const PLATFORM_WRITE_PENDING = new Set(['publish', 'review', 'merge', 'close'])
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

/** The receipt fact for a recorded pending step; internal steps are to-dos. */
export function pendingStepFact(delivery: ReplayDelivery | undefined): { text: string; tone: DeliveryFact['tone'] } {
  const step = delivery?.pending
  if (!step) {
    return { text: '未记录待核实回执（缺省不推断已完成）', tone: 'info' }
  }
  if (PLATFORM_WRITE_PENDING.has(step)) {
    // A pre-merge write marker on an already merged platform record is stale,
    // not a platform-receipt unknown. A pending close after merge is real.
    if (delivery?.pr?.merged === true && step !== 'close') {
      return {
        text: `待办标记「${step}」早于已合入平台记录，不判作平台回执未知（按合入事实核对）`,
        tone: 'info',
      }
    }
    return {
      text: `待核实：平台写入「${step}」结果待读取确认（请求不等于回执，不重复写入）`,
      tone: 'warn',
    }
  }
  const internal = INTERNAL_PENDING[step]
  if (internal) {
    return { text: `待办步骤「${step}」（${internal}，不表示平台回执未知）`, tone: 'info' }
  }
  return { text: `待办步骤「${step}」（类型未识别，不判作平台回执未知）`, tone: 'info' }
}

function approvalFact(delivery: ReplayDelivery | undefined): DeliveryFact {
  const a = delivery?.approval
  const bound = a?.head?.trim()
  const current = delivery?.pr?.head?.trim()
  // A re-verification may retain an earlier candidate's approval trace, and
  // an approval hold always wins over a recorded trace: never equate an
  // approval object with the current candidate being approved.
  if (delivery?.hold === 'approval') {
    if (a) {
      return {
        label: '人工审批',
        value: bound
          ? `等待人工批准（已记录凭据绑定候选 ${shortSha(bound)}，可能为旧候选保留，不判作当前已批准）`
          : '等待人工批准（已记录凭据绑定版本未记录，可能为旧候选保留，不判作当前已批准）',
        tone: 'warn',
      }
    }
    const history = delivery.approvals?.length ?? 0
    return {
      label: '人工审批',
      value: history
        ? `等待人工批准（未记录人工批准凭据；历史批准 ${history} 条，不判作当前已批准）`
        : '等待人工批准（未记录人工批准凭据）',
      tone: 'warn',
    }
  }
  if (a) {
    if (!bound) {
      return {
        label: '人工审批',
        value: '已记录人工批准凭据（绑定版本未记录，不判作当前候选已批准）',
        tone: 'info',
      }
    }
    if (!current) {
      return {
        label: '人工审批',
        value: `已记录人工批准凭据：已批准（绑定候选 ${shortSha(bound)}；当前候选未记录，不判作当前候选已批准）`,
        tone: 'info',
      }
    }
    if (bound === current) {
      return {
        label: '人工审批',
        value: `已记录人工批准凭据：已批准（绑定当前候选 ${shortSha(bound)}）`,
        tone: 'ok',
      }
    }
    return {
      label: '人工审批',
      value: `已记录人工批准凭据：已批准（绑定候选 ${shortSha(bound)}；当前候选 ${shortSha(current)} 不同，按继承/旧候选核对）`,
      tone: 'warn',
    }
  }
  const history = delivery?.approvals?.length ?? 0
  if (history > 0) {
    return {
      label: '人工审批',
      value: `当前交付未记录人工批准凭据（历史批准 ${history} 条，不判作当前已批准）`,
      tone: 'info',
    }
  }
  return { label: '人工审批', value: '未记录人工批准凭据（不判作已批准）', tone: 'info' }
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
        ? `已合入（平台记录）；队列记录仍在${stage ? `（${stage}）` : ''}，以合入事实为准`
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
  } else if (delivery?.pr?.merged === false) {
    merged = { label: '实际合入', value: '尚未合入（平台记录）', tone: 'info' }
  } else {
    merged = {
      label: '实际合入',
      value: '未记录（队列消失不判作已合入，需平台事实核对）',
      tone: 'info',
    }
  }

  const pending = pendingStepFact(delivery)
  const receipt: DeliveryFact = { label: '平台回执', value: pending.text, tone: pending.tone }

  return [approval, queue, merged, receipt]
}
