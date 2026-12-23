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

/** A direct approval is only claimed from recorded fields; absence stays explicit. */
export function approvalStateLabel(delivery: ReplayDelivery | undefined): string {
  if (!delivery) return '尚无交付记录'
  if (delivery.approval) return '已记录人工批准凭据'
  return '未记录人工批准凭据（可能无需人工批准，或历史未采集）'
}
