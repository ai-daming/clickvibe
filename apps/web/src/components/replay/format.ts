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

export function deliveryFacts(
  delivery: ReplayDelivery | undefined,
  lane: { stage?: string } | undefined,
): DeliveryFact[] {
  let approval: DeliveryFact
  if (delivery?.approval) {
    approval = { label: '人工审批', value: '已批准（已记录批准凭据）', tone: 'ok' }
  } else if (delivery?.hold === 'approval') {
    approval = { label: '人工审批', value: '等待人工批准（未记录批准凭据）', tone: 'warn' }
  } else {
    approval = { label: '人工审批', value: '未记录（不判作已批准）', tone: 'info' }
  }

  let queue: DeliveryFact
  if (lane) {
    queue = {
      label: '合并队列',
      value: lane.stage ? `等待合并（阶段 ${lane.stage}）` : '等待合并',
      tone: 'warn',
    }
  } else if (delivery?.hold === 'queue') {
    queue = { label: '合并队列', value: '等待合并', tone: 'warn' }
  } else {
    queue = { label: '合并队列', value: '未记录在合并队列', tone: 'info' }
  }

  let merged: DeliveryFact
  if (delivery?.pr?.merged === true) {
    merged = { label: '实际合入', value: '已合入（平台记录）', tone: 'ok' }
  } else if (delivery?.pr?.merged === false) {
    merged = { label: '实际合入', value: '尚未合入', tone: 'info' }
  } else {
    merged = {
      label: '实际合入',
      value: '未记录：队列消失不判作已合入，需平台事实核对',
      tone: 'info',
    }
  }

  let receipt: DeliveryFact
  if (delivery?.pending) {
    receipt = {
      label: '平台回执',
      value: `待核实：步骤「${delivery.pending}」待确认（请求不等于回执）`,
      tone: 'warn',
    }
  } else {
    receipt = { label: '平台回执', value: '未记录待核实步骤（缺省不推断已完成）', tone: 'info' }
  }

  return [approval, queue, merged, receipt]
}

/** A direct approval is only claimed from recorded fields; absence stays explicit. */
export function approvalStateLabel(delivery: ReplayDelivery | undefined): string {
  if (!delivery) return '尚无交付记录'
  if (delivery.approval) return '已记录人工批准凭据'
  return '未记录人工批准凭据（可能无需人工批准，或历史未采集）'
}
