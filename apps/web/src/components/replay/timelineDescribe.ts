// Metadata-only classification of one archived log event into a timeline
// row: whitelisted group/title/details derived from structured fields only.
import { roleName, shortSha } from './format'
import type { ReplayLogEvent } from './logEvents'
import type { ReplayLogLocate } from './locateTargets'

// ---- classification & bounded display copy ------------------------------

export type TimelineGroup =
  | 'message'
  | 'intake'
  | 'execution'
  | 'wait'
  | 'rework'
  | 'review'
  | 'approval'
  | 'channel'
  | 'delivery'
  | 'model'

export const GROUP_LABEL: Record<TimelineGroup, string> = {
  message: '消息',
  intake: '建单/启动',
  execution: '执行',
  wait: '等待',
  rework: '返工',
  review: '正式审查',
  approval: '人工操作',
  channel: '渠道回执',
  delivery: '交付/回执',
  model: '模型调用',
}

const DELIVERY_STAGE: Record<string, string> = {
  publish: '候选发布',
  review: 'PR 审查写入',
  checks: '托管 CI 检查',
  merge: '合入',
  close: '关闭工单',
  deliver: '交付完成',
  notify: '完成通知',
  lane: '合并队列',
  return: '退回返工',
  queue: '合并队列',
  'approval-evidence': '人工批准证据',
}

const DELIVERY_OUTCOME: Record<string, string> = {
  attempt: '写入窗口/请求已记录（未构成回执）',
  confirmed: '已读取平台回执确认',
  unconfirmed: '写入结果未确认（待恢复核对）',
  refused: '未发出（已拒绝）',
  failed: '平台判定失败',
  passed: '平台门禁通过',
  waiting: '等待外部条件（自动重试）',
  paused: '等待已暂停（需人工处理）',
  noted: '状态记录（非平台写入回执）',
}

const AUDIT_OUTCOME: Record<string, string> = {
  accepted: '已接受',
  rejected: '已拒绝',
  ignored: '已忽略',
  dedup: '已去重',
  enqueued: '已入队',
  routed: '已路由',
  discussion: '需求讨论',
  sent: '已发送（回执以审计为准）',
  confirmed: '已确认',
  unconfirmed: '未确认',
  failed: '失败',
  reconciled: '已核对补全',
  returned: '已退回',
  skipped: '已跳过',
  received: '已收到',
  attempt: '写入窗口已记录（结果未定）',
}

const ACTION_NAME: Record<string, string> = {
  approve: '批准交付',
  changes: '要求修改',
  cancel: '取消',
  resume: '恢复执行',
  reply: '回复/补充',
  partial: '部分交付',
  confirm: '确认提案',
  start: '开工建单',
  adopt_body: '接受正文提案',
  reject_body: '拒绝正文提案',
  reply_body: '回复正文提案',
}

function auditOutcomeName(outcome: string | undefined): string {
  if (outcome === undefined) return '结果未记录'
  return AUDIT_OUTCOME[outcome] ?? outcome
}

function stageName(stage: string | undefined): string {
  if (!stage) return '阶段未记录'
  return DELIVERY_STAGE[stage] ?? stage
}

function deliveryOutcomeName(outcome: string | undefined): string {
  if (!outcome) return '结果未记录'
  return DELIVERY_OUTCOME[outcome] ?? outcome
}

function roundText(n: number | undefined): string {
  return n ? ` · 第 ${n} 轮` : ''
}

function auditDetails(ev: ReplayLogEvent): string[] {
  const a = ev.audit
  if (!a) return []
  const parts: string[] = []
  if (a.source || a.entry) parts.push(`来源：${[a.source, a.entry].filter(Boolean).join(' / ')}`)
  if (a.actor) parts.push(`操作者：${a.actor}`)
  parts.push(`审计结果：${auditOutcomeName(a.outcome)}`)
  if (a.message_id) parts.push(`消息回执：${a.message_id}`)
  if (a.request_id) parts.push(`请求标识：${a.request_id}`)
  if (a.version) parts.push(`版本标识：${a.version}`)
  if (a.reason) parts.push(`原因：${a.reason}`)
  if (a.effect) parts.push(`实际结果：${a.effect}`)
  if (a.ci?.head) parts.push(`CI 候选：${shortSha(a.ci.head)}`)
  if (a.ci?.note) parts.push(`CI 说明：${a.ci.note}`)
  for (const f of a.ci?.failed ?? []) {
    const bits = [f.job ? `作业 ${f.job}` : '', f.cause ? `原因 ${f.cause}` : '', f.url ? `链接 ${f.url}` : '']
      .filter(Boolean)
      .join('；')
    if (bits) parts.push(`CI 失败：${bits}`)
  }
  return parts
}

function modelDetails(ev: ReplayLogEvent): string[] {
  const out: string[] = []
  if (ev.call) out.push(`调用：${ev.call}`)
  if (ev.model) out.push(`模型：${ev.model}`)
  if (ev.provider) out.push(`供应商：${ev.provider}`)
  if (ev.result) out.push(`结果：${ev.result}`)
  if (ev.candidate) out.push(`候选：${shortSha(ev.candidate)}`)
  if (ev.pr) out.push(`PR：${ev.pr}`)
  return out
}

export interface TimelineRow {
  ev: ReplayLogEvent
  group: TimelineGroup
  groupLabel: string
  title: string
  details: string[]
  locate: ReplayLogLocate
}

export function describeTimelineEvent(ev: ReplayLogEvent): TimelineRow {
  const locate: ReplayLogLocate = {
    kind: ev.kind || undefined,
    agent: ev.agent || undefined,
    session: ev.session || undefined,
    delegation: ev.delegation,
    candidate: ev.candidate,
    to: ev.to,
    messageId: ev.audit?.message_id,
  }
  if ((ev.kind === 'artifact' || ev.kind === 'original') && ev.to) locate.digest = ev.to

  let group: TimelineGroup = 'execution'
  let title = ev.kind || '记录'
  let details: string[] = []
  const actor = `${ev.agent || '成员未记录'}${ev.role ? `（${roleName(ev.role)}）` : ''}`

  if (ev.role === 'human' || ev.agent === 'operator') {
    group = 'approval'
    title = `人工操作：${ACTION_NAME[ev.kind] ?? ev.kind}`
    details = [
      ...(ev.candidate ? [`候选版本：${ev.candidate}`] : []),
      ...auditDetails(ev),
    ]
    if (!ev.candidate && !ev.audit) details.push('操作版本与回执均未记录')
  } else {
    switch (ev.kind) {
      case 'channel':
        group = 'channel'
        title = `渠道审计：${ev.audit?.entry || ev.to || '步骤未记录'} · ${auditOutcomeName(ev.audit?.outcome)}`
        details = auditDetails(ev)
        break
      case 'delivery': {
        group = 'delivery'
        const [stage, outcome] = (ev.to ?? '').split('/')
        title = `交付链 ${stageName(stage)}：${deliveryOutcomeName(outcome)}`
        details = [
          ...(ev.candidate ? [`候选版本：${shortSha(ev.candidate)}`] : []),
          ...(ev.review_round ? [`审查轮次：第 ${ev.review_round} 轮`] : []),
          ...auditDetails(ev),
        ]
        break
      }
      case 'start':
        group = 'intake'
        title = '团队领取工单并启动'
        details = [actor]
        break
      case 'profile': {
        group = 'intake'
        const name = ev.member?.name || ev.agent || '成员'
        title = `成员身份登记：${name}（${roleName(ev.role)}）`
        details = [
          ev.member?.specialist ? `指导定义：${ev.member.specialist}` : '指导定义：未记录',
          ev.member?.version ? `版本：${ev.member.version}` : '版本：未记录',
        ]
        break
      }
      case 'assign':
        group = ev.delegation && ev.delegation > 1 ? 'rework' : 'execution'
        title = `${ev.delegation && ev.delegation > 1 ? '返工派工' : '派工'}：${ev.agent} → ${ev.to || '成员未记录'}${roundText(ev.delegation)}`
        details = [actor]
        break
      case 'command':
      case 'tool_call':
      case 'worker_started':
        group = 'execution'
        title = `${ev.kind === 'command' ? '工具/命令调用' : ev.kind === 'tool_call' ? '工具调用' : '成员启动'}（${ev.agent || '成员未记录'}${roundText(ev.delegation)}）`
        details = [...modelDetails(ev)]
        break
      case 'done':
        group = ev.delegation && ev.delegation > 1 ? 'rework' : 'execution'
        title = `${ev.delegation && ev.delegation > 1 ? '返工完成并提交结果' : '成员提交结果'}（${ev.agent || '成员未记录'}${roundText(ev.delegation)}）`
        details = [
          ...(ev.commits?.length ? [`提交：${ev.commits.map(shortSha).join('、')}`] : ['提交：未记录']),
          ...modelDetails(ev),
        ]
        break
      case 'failure':
      case 'error':
        group = 'rework'
        title = `${ev.kind === 'failure' ? '成员报告失败（返工信号）' : '执行错误记录'}（${ev.agent || '成员未记录'}${roundText(ev.delegation)}）`
        details = [actor]
        break
      case 'stop':
        group = 'rework'
        title = `结束成员：${ev.to || ev.agent || '未记录'}${roundText(ev.delegation)}`
        details = [actor]
        break
      case 'adopt':
        group = 'delivery'
        title = `采纳结果进入候选：${shortSha(ev.candidate)}${roundText(ev.delegation)}`
        details = [
          ...(ev.commits?.length ? [`采纳提交：${ev.commits.map(shortSha).join('、')}`] : []),
          `来源成员：${ev.to || '未记录'}`,
        ]
        break
      case 'artifact':
      case 'original':
        group = 'execution'
        title = `${ev.kind === 'artifact' ? '发布共享原件' : '保存原始输出'}：${ev.to ? shortSha(ev.to) : '摘要未记录'}`
        details = [
          ...(ev.artifact_status ? [`留存状态：${ev.artifact_status}`] : ['留存状态：未记录']),
          ...(ev.artifact_pinned ? ['已标记长期保留'] : []),
        ]
        break
      case 'message':
        group = 'message'
        // A broadcast goes to the whole team, not to a member named "all".
        title = ev.to === 'all'
          ? `消息（群发）：${ev.agent || '发送者未记录'} → 全体成员`
          : `消息：${ev.agent || '发送者未记录'} → ${ev.to || '接收者未记录'}`
        details = ['消息正文不在此处展开；按来源定位到日志查看']
        break
      case 'asked':
        group = 'wait'
        title = `向用户提问，等待答复（${ev.agent || '成员未记录'}）`
        break
      case 'answered':
        group = 'wait'
        title = `收到用户答复（${ev.agent || '成员未记录'}）`
        break
      case 'wait':
        group = 'wait'
        title = `自动退避/等待记录（${ev.agent || '成员未记录'}）`
        details = ['等待起止以日志与当前等待事实为准，不从累计耗时倒推']
        break
      case 'decision':
        if (ev.role === 'reviewer' && ev.review_round) {
          group = 'review'
          title = `正式审查记录：第 ${ev.review_round} 轮（${ev.agent || '审查者未记录'}）`
          details = ['结论内容与版本见逐轮审查；本行只表示归档事件']
        } else if (ev.role === 'reviewer') {
          group = 'review'
          title = `审查结论事件（未记录轮次关联，旧记录，${ev.agent || '审查者未记录'}）`
          details = ['轮次关联缺失，未按措辞或名称推断']
        } else {
          group = 'execution'
          title = `记录决定（非正式审查结论，${ev.agent || '成员未记录'}）`
        }
        break
      case 'review_invite':
        group = 'review'
        title = `发起独立审查批次（${ev.agent || 'Lead 未记录'}）`
        break
      case 'model_in':
      case 'model_out':
        group = 'model'
        title = `模型调用${ev.kind === 'model_in' ? '请求' : '返回'}（${ev.model || '模型未记录'}${ev.agent ? ` · ${ev.agent}` : ''}${roundText(ev.delegation)}）`
        details = modelDetails(ev)
        break
      case 'journal':
        group = 'execution'
        title = `启动/工具 journal 摘要（${ev.agent || '执行者未记录'}）`
        details = ['文件与命令输出按需从日志原件展开']
        break
      case 'summary':
        group = 'execution'
        title = `归档摘要记录（${ev.agent || '成员未记录'}）`
        break
      default:
        group = 'execution'
        title = `记录：${ev.kind || '类型未记录'}（${actor}）`
        details = [...modelDetails(ev)]
        break
    }
  }
  if (ev.delegation && group !== 'execution' && group !== 'rework' && ev.kind !== 'adopt') {
    title += ` · 第 ${ev.delegation} 轮`
  }
  return { ev, group, groupLabel: GROUP_LABEL[group], title, details, locate }
}
