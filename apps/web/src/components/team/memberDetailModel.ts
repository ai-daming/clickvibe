// Pure display helpers for the V4 per-member detail drill-down (#841).
//
// The detail receives one already-resolved member summary and (when the
// dialog has them) per-request usage details filtered for that member's
// run. Everything here keeps the same honesty rules as the shared
// contracts: absent fields stay unknown (never zero, stopped or
// unexecuted), a member is identified by (session, id) and not by name,
// and usage rows that positively name another scope/member are rejected
// while records missing optional legacy locator fields remain viewable.

import type { LatestModel, UsageSummary } from '../../api/types'
import type { UsageDetailView } from '../ops/usageContract'
import { gapWindowText, tokenText } from '../ops/usageModel'
import { fmtSeconds, roleName } from '../replay/format'
import type { ReplayMemberAction } from '../replay/contracts'
import { MEMBER_STATE_NAMES, hasOwn } from '../ops/runtimeModel'
import {
  MODEL_SOURCE_REPORTED,
  MODEL_SOURCE_SNAPSHOT,
  type TeamMemberSummary,
} from './contracts'

const ACTION_KIND_LABELS: Record<string, string> = {
  assign: '派工',
  asked: '提问',
  command: '命令',
  done: '成果提交',
  stop: '结束派工',
  artifact: '共享成果',
  decision: '审查结论',
  message: '消息',
}

export function actionKindLabel(kind: string | undefined): string {
  const key = (kind ?? '').trim()
  if (!key) return '动作类型未记录'
  return hasOwn(ACTION_KIND_LABELS, key) ? ACTION_KIND_LABELS[key] : key
}

export function memberDisplayName(member: TeamMemberSummary): string {
  const name = (member.name ?? '').trim()
  const id = (member.id ?? '').trim()
  if (name && id && name !== id) return `${name} · ${id}`
  if (name) return name
  if (id) return id
  return '成员 ID 未记录'
}

export function memberRoleLabel(member: TeamMemberSummary): string {
  return roleName(member.role)
}

/** Stable identity for keys and scope checks; same-named members of another
 * run or issue never reuse this key. */
export function memberScopeKey(
  project: string,
  issue: string,
  member: Pick<TeamMemberSummary, 'session' | 'id'>,
): string {
  return [project, issue, member.session ?? '', member.id ?? ''].join('\u001f')
}

export interface MemberStateView {
  label: string
  tone?: 'ok' | 'warn' | 'off'
  note?: string
}

export function memberStateView(member: TeamMemberSummary): MemberStateView {
  const raw = (member.state ?? '').trim()
  if (!raw) {
    return {
      label: '未记录',
      note: '实时快照未观测到该成员状态，状态保持未知。',
    }
  }
  const label = hasOwn(MEMBER_STATE_NAMES, raw) ? MEMBER_STATE_NAMES[raw] : raw
  const tone =
    raw === 'running' ? 'ok' : raw === 'queued' ? 'warn' : raw === 'idle' || raw === 'stopped' ? 'off' : undefined
  return { label, tone }
}

export function durationText(seconds: number | undefined): string {
  if (typeof seconds !== 'number' || !Number.isFinite(seconds) || seconds < 0) return '未记录'
  return fmtSeconds(seconds)
}

export interface LatestModelView {
  label: string
  model: string
  provider?: string
  source: string
  current: boolean
}

export function latestModelView(latest: LatestModel | undefined): LatestModelView {
  const model = (latest?.model ?? '').trim()
  if (!latest || !model) {
    return {
      label: '模型',
      model: '模型尚未上报',
      source: '尚无实时快照或已报模型记录，未按其他字段推断。',
      current: false,
    }
  }
  const provider = (latest.provider ?? '').trim() || undefined
  if (latest.source === MODEL_SOURCE_SNAPSHOT) {
    const bits = ['实时快照观察']
    if (latest.occurred_at) bits.push(latest.occurred_at)
    if (latest.session) bits.push(`运行 ${latest.session}`)
    if (latest.instance) bits.push(`实例 ${latest.instance}`)
    return {
      label: '当前模型',
      model,
      provider,
      source: `来源：${bits.join(' · ')}`,
      current: true,
    }
  }
  if (latest.source === MODEL_SOURCE_REPORTED) {
    const bits = ['最近已报（非当前快照）']
    if (latest.occurred_at) bits.push(latest.occurred_at)
    return {
      label: '最近已报模型',
      model,
      provider,
      source: `来源：${bits.join(' · ')}`,
      current: false,
    }
  }
  const unknownSource = String((latest.source as string | undefined) ?? '').trim()
  return {
    label: '模型（来源未确认）',
    model,
    provider,
    source: `来源：${unknownSource || '未记录'}（不视作当前模型）`,
    current: false,
  }
}

export interface UsageSummaryView {
  counts: string
  tokens: string
  gaps: string[]
  partialMissing: boolean
  allMissing: boolean
  anyTokenUnknown: boolean
}

function countText(value: number | undefined): string {
  return typeof value === 'number' && Number.isFinite(value) ? String(value) : '未记录'
}

export function usageSummaryView(usage: UsageSummary): UsageSummaryView {
  const requests = countText(usage.requests)
  const reported = countText(usage.reported)
  const trueZero = countText(usage.true_zero)
  const missing = countText(usage.missing)
  const missingNum =
    typeof usage.missing === 'number' && Number.isFinite(usage.missing) ? usage.missing : 0
  const reportedNum =
    typeof usage.reported === 'number' && Number.isFinite(usage.reported) ? usage.reported : 0
  const trueZeroNum =
    typeof usage.true_zero === 'number' && Number.isFinite(usage.true_zero) ? usage.true_zero : 0
  const tokenFields = [
    usage.input_tokens,
    usage.output_tokens,
    usage.cache_read_tokens,
    usage.cache_write_tokens,
  ]
  const anyTokenUnknown = tokenFields.some((v) => typeof v !== 'number')
  const gaps = (usage.gaps ?? []).map((g) => {
    const scope = (g.scope ?? '').trim() || '范围未记录'
    const reason = (g.reason ?? '').trim() || '原因未记录'
    const window = g.from || g.to ? ` · ${gapWindowText(g)}` : ''
    return `${scope} · ${reason}${window}`
  })
  return {
    counts: `请求 ${requests} 次 · 已报 ${reported} · 真实零 ${trueZero} · 缺报 ${missing}`,
    tokens: `输入 ${tokenText(usage.input_tokens)} · 输出 ${tokenText(usage.output_tokens)} · 缓存读 ${tokenText(usage.cache_read_tokens)} · 缓存写 ${tokenText(usage.cache_write_tokens)}`,
    gaps,
    partialMissing: missingNum > 0,
    allMissing: missingNum > 0 && reportedNum === 0 && trueZeroNum === 0,
    anyTokenUnknown,
  }
}

function parseTimeMs(value: string | undefined): number | null {
  const raw = (value ?? '').trim()
  if (!raw) return null
  const ms = Date.parse(raw)
  return Number.isNaN(ms) ? null : ms
}

/** Newest first; unreadable timestamps keep their relative order after the
 * provable ones instead of silently becoming the newest. */
export function orderMemberActions(actions: ReplayMemberAction[] | undefined): ReplayMemberAction[] {
  const list = actions ?? []
  if (list.length < 2) return [...list]
  return list
    .map((action, index) => ({ action, index, ms: parseTimeMs(action.time) }))
    .sort((a, b) => {
      if (a.ms === null || b.ms === null) {
        if (a.ms === null && b.ms === null) return a.index - b.index
        return a.ms === null ? 1 : -1
      }
      if (a.ms !== b.ms) return b.ms - a.ms
      return a.index - b.index
    })
    .map(({ action }) => action)
}

/**
 * Keep only usage details that do not positively prove another member,
 * run or issue. The dialog already filters strictly; this second guard
 * prevents a stale detail row from bleeding across a member switch while
 * still accepting legacy rows whose optional locator fields are absent.
 */
export function scopeMemberUsageDetails(
  project: string,
  issue: string,
  member: Pick<TeamMemberSummary, 'session' | 'id'>,
  details: UsageDetailView[] | undefined,
): UsageDetailView[] {
  if (!details?.length) return []
  const memberId = (member.id ?? '').trim()
  const session = (member.session ?? '').trim()
  return details.filter((d) => {
    const dProject = (d.project ?? '').trim()
    if (dProject && dProject !== project) return false
    const dIssue = (d.issue ?? '').trim()
    if (dIssue && dIssue !== issue) return false
    const agent = (d.agent ?? '').trim()
    if (agent && agent !== memberId) return false
    const channel = (d.record_channel ?? '').trim()
    if (channel && channel !== 'team') return false
    const key = (d.record_key ?? '').trim()
    if (key && key !== session) return false
    return true
  })
}

export interface MemberWorkContext {
  usageDetailsCount: number
  usageLoading?: boolean
  usageError?: string | null
}

/** Whether any provided fact proves this member did work. Absence of a
 * snapshot or a missing usage read is never counted as evidence. */
export function memberHasWork(member: TeamMemberSummary, ctx: MemberWorkContext): boolean {
  if ((member.actions?.length ?? 0) > 0) return true
  if ((member.conversation?.length ?? 0) > 0) return true
  if (member.usage !== undefined) return true
  if (typeof member.cumulativeSeconds === 'number' && Number.isFinite(member.cumulativeSeconds)) return true
  if (typeof member.elapsedSeconds === 'number' && Number.isFinite(member.elapsedSeconds)) return true
  if ((member.latestModel?.model ?? '').trim()) return true
  if (ctx.usageDetailsCount > 0) return true
  if ((member.state ?? '').trim() === 'running') return true
  return false
}

export interface ActionEmptyState {
  text: string
  note?: string
}

export function memberActionsEmptyView(
  member: TeamMemberSummary,
  ctx: MemberWorkContext,
): ActionEmptyState {
  if (memberHasWork(member, ctx)) return { text: '暂无可查看的动作' }
  if (ctx.usageLoading || ctx.usageError) {
    return {
      text: '暂无可查看的动作',
      note: ctx.usageLoading
        ? '用量明细仍在读取，尚不能确认是否已执行。'
        : '用量明细读取失败，尚不能确认是否已执行。',
    }
  }
  return { text: '尚未执行' }
}
