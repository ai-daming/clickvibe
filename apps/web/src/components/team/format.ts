// Shared display facts and strict filtering for the V4 team surfaces
// (issue #841). Every helper renders only what the contract proved:
// absent timing/state/usage stays unknown (never stopped, zero, or
// unexecuted), current vs last-reported model stays separate, and usage
// details are attributed only to the exact (project, issue, session, id).

import type {
  FirstStart,
  LogGapView,
  RunFacts,
  StartMissingReason,
  UsageSummary,
} from '../../api/types'
import type { UsageDetailView } from '../ops/usageContract'
import { formatDuration, knownName, MEMBER_STATE_NAMES, ROLE_NAMES } from '../ops/runtimeModel'
import type {
  TeamDetailData,
  TeamMemberKey,
  TeamMemberSummary,
  TeamNotice,
  TeamSection,
  TeamSurfaceScope,
} from './contracts'
import {
  MODEL_SOURCE_REPORTED,
  MODEL_SOURCE_SNAPSHOT,
  START_MISSING_ARCHIVE,
  START_MISSING_UNPROVEN,
  START_MISSING_UNSTARTED,
  START_QUEUE,
  START_TEAM,
} from './contracts'
import type { ReplayMemberAction } from '../replay/contracts'

const NO_TIME = '时间未记录'

function pad2(n: number): string {
  return String(n).padStart(2, '0')
}

function parseDate(raw: string | undefined | null): Date | null {
  if (!raw || typeof raw !== 'string') return null
  const d = new Date(raw)
  return Number.isNaN(d.getTime()) ? null : d
}

/** Local calendar stamp with date and minute; unprovable instants say so. */
export function formatInstant(iso: string | undefined | null): string {
  const d = parseDate(iso)
  if (!d) return NO_TIME
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

/** Compact stamp for one action row (still contains the recorded clock). */
export function formatActionTime(iso: string | undefined | null): string {
  const d = parseDate(iso)
  if (!d) return NO_TIME
  return `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`
}

export function formatCount(v: number): string {
  return v.toLocaleString('en-US')
}

function safeCount(v: unknown): number {
  return typeof v === 'number' && Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0
}

function safeSeconds(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) && v >= 0 ? Math.floor(v) : undefined
}

/** Exact scope check: a payload proven for another project/issue never shows. */
export function dataForScope(
  data: TeamDetailData | null | undefined,
  project: string,
  issue: string,
): { data: TeamDetailData | null; mismatch: boolean } {
  if (!data) return { data: null, mismatch: false }
  if (data.project !== project || data.issue !== issue) return { data: null, mismatch: true }
  return { data, mismatch: false }
}

export function firstStartLabel(
  firstStart?: FirstStart,
  startMissing?: StartMissingReason,
): string {
  if (firstStart?.started_at) {
    const text = formatInstant(firstStart.started_at)
    if (text !== NO_TIME) return text
  }
  switch (startMissing) {
    case START_MISSING_UNSTARTED:
      return '尚未开始'
    case START_MISSING_UNPROVEN:
      return '未记录'
    case START_MISSING_ARCHIVE:
      return '归档不可读'
    default:
      return '未记录'
  }
}

export function firstStartKindLabel(firstStart?: FirstStart): string | undefined {
  if (!firstStart) return undefined
  if (firstStart.kind === START_TEAM) return '团队启动'
  if (firstStart.kind === START_QUEUE) return '队列验证'
  return firstStart.kind || undefined
}

export function runFactsStart(run?: RunFacts): string {
  return firstStartLabel(run?.start, run?.start_missing)
}

export function runFactsSeconds(run?: RunFacts): string {
  const seconds = safeSeconds(run?.seconds)
  return seconds === undefined ? '未记录' : formatDuration(seconds)
}

export function runSecondsLabel(runSeconds: number | undefined): string {
  const seconds = safeSeconds(runSeconds)
  return seconds === undefined ? '未记录' : formatDuration(seconds)
}

export function runnerLabel(runner?: { id?: string; name?: string }): string {
  const name = runner?.name?.trim() ?? ''
  const id = runner?.id?.trim() ?? ''
  if (name && id && name !== id) return `${name}（${id}）`
  if (name) return name
  if (id) return id
  return 'Runner 未记录'
}

export function roleLabel(role?: string): string {
  const r = role?.trim() ?? ''
  return r ? knownName(ROLE_NAMES, r) : '角色未记录'
}

export function memberHeading(member: TeamMemberSummary): string {
  return member.name?.trim() || member.id?.trim() || '成员名未记录'
}

export function memberIdentityLine(member: TeamMemberSummary): string {
  const parts = [roleLabel(member.role)]
  const id = member.id?.trim()
  if (id && id !== memberHeading(member)) parts.push(`成员 ID ${id}`)
  const specialist = member.specialist?.trim()
  if (specialist) parts.push(`专业 ${specialist}`)
  const version = member.version?.trim()
  if (version) parts.push(`版本 ${version}`)
  return parts.join(' · ')
}

export function memberStateLabel(member: TeamMemberSummary): string {
  const state = member.state?.trim() ?? ''
  if (state) return knownName(MEMBER_STATE_NAMES, state)
  if (member.active) return '在岗 · 实时状态未观测'
  return '状态未记录'
}

export function memberActivityLine(member: TeamMemberSummary): string {
  const state = memberStateLabel(member)
  const activity = member.activity?.replace(/\s+/g, ' ').trim() ?? ''
  if (activity) return `${state} · ${activity}`
  if (member.toolActive === true) return `${state} · 工具执行中`
  return state
}

export interface ModelDisplay {
  label: string
  value: string
  title?: string
}

/** Only a snapshot observation reads as the current model; reported facts
 *  remain explicitly last-reported. */
export function memberModelDisplay(member: TeamMemberSummary): ModelDisplay {
  const lm = member.latestModel
  const model = lm?.model?.trim() ?? ''
  if (!lm || !model) return { label: '模型', value: '模型未上报' }
  const provider = lm.provider?.trim() ?? ''
  const base = provider ? `${model} · ${provider}` : model
  if (lm.source === MODEL_SOURCE_SNAPSHOT) {
    return { label: '当前模型', value: base }
  }
  if (lm.source === MODEL_SOURCE_REPORTED) {
    const occurred = lm.occurred_at ? formatInstant(lm.occurred_at) : ''
    return {
      label: '最近已报模型',
      value: occurred && occurred !== NO_TIME ? `${base}（${occurred}）` : base,
      title: lm.occurred_at ? `最近上报于 ${lm.occurred_at}` : undefined,
    }
  }
  return {
    label: '模型',
    value: base,
    title: `模型来源 ${lm.source || '未记录'}`,
  }
}

function knownTokenTotal(usage: UsageSummary): number | null {
  const values = [
    usage.input_tokens,
    usage.output_tokens,
    usage.cache_read_tokens,
    usage.cache_write_tokens,
  ].filter((v): v is number => typeof v === 'number' && Number.isFinite(v) && v >= 0)
  if (values.length === 0) return null
  return values.reduce((sum, v) => sum + v, 0)
}

export function usageTokenText(usage: UsageSummary | undefined): string {
  if (!usage) return '未记录'
  const total = knownTokenTotal(usage)
  const reported = safeCount(usage.reported)
  const trueZero = safeCount(usage.true_zero)
  const missing = safeCount(usage.missing)
  const gapCount = Array.isArray(usage.gaps) ? usage.gaps.length : 0
  if (total !== null) {
    let text =
      total === 0 && trueZero > 0
        ? '0 Tokens（真实零）'
        : `${formatCount(total)} Tokens`
    if (missing > 0) text += ' · 部分缺报'
    if (gapCount > 0) text += ` · 用量归档缺口 ${gapCount} 处`
    return text
  }
  if (missing > 0) return `缺报 ${missing} 次`
  if (reported > 0 || trueZero > 0) return '已报但 Token 未记录'
  if (gapCount > 0) return `用量不可确认（归档缺口 ${gapCount} 处）`
  return '未记录'
}

export function usageCountsText(usage: UsageSummary | undefined): string | null {
  if (!usage) return null
  const requests = safeCount(usage.requests)
  const reported = safeCount(usage.reported)
  const trueZero = safeCount(usage.true_zero)
  const missing = safeCount(usage.missing)
  const gapCount = Array.isArray(usage.gaps) ? usage.gaps.length : 0
  if (missing === 0 && trueZero === 0 && gapCount === 0) return null
  const parts = [
    `请求 ${requests} 次`,
    `已报 ${reported} 次`,
    `真实零 ${trueZero} 次`,
    `缺报 ${missing} 次`,
  ]
  if (gapCount > 0) parts.push(`归档缺口 ${gapCount} 处`)
  return parts.join(' · ')
}

export function memberHasWork(member: TeamMemberSummary): boolean {
  if (member.usage !== undefined) return true
  if (member.latestModel !== undefined) return true
  const elapsed = safeSeconds(member.elapsedSeconds)
  if (elapsed !== undefined && elapsed > 0) return true
  const cumulative = safeSeconds(member.cumulativeSeconds)
  if (cumulative !== undefined && cumulative > 0) return true
  if ((member.actions?.length ?? 0) > 0) return true
  if ((member.conversation?.length ?? 0) > 0) return true
  if (member.state === 'running') return true
  return false
}

export function memberDurationText(member: TeamMemberSummary, incomplete: boolean): string {
  const elapsed = safeSeconds(member.elapsedSeconds)
  const cumulative = safeSeconds(member.cumulativeSeconds)
  if (!memberHasWork(member)) return incomplete ? '时长未确认' : '尚未执行'
  const parts: string[] = []
  if (elapsed !== undefined) parts.push(`本轮 ${formatDuration(elapsed)}`)
  if (cumulative !== undefined) parts.push(`累计 ${formatDuration(cumulative)}`)
  if (parts.length > 0) return parts.join(' · ')
  return incomplete ? '时长未确认' : '时长未记录'
}

export function memberUsageText(member: TeamMemberSummary, incomplete: boolean): string {
  if (member.usage) return usageTokenText(member.usage)
  if (!memberHasWork(member) && !incomplete) return '尚未执行'
  if (incomplete) return '用量未确认'
  return '用量未记录'
}

export function incompleteForMembers(
  data: TeamDetailData | null | undefined,
  hasError = false,
): boolean {
  if (hasError) return true
  if (!data) return false
  if (data.archiveIncomplete) return true
  if ((data.gaps?.length ?? 0) > 0) return true
  if ((data.usage?.gaps?.length ?? 0) > 0) return true
  if ((data.notices?.length ?? 0) > 0) return true
  return false
}

export function actionKindLabel(kind: string | undefined): string {
  switch ((kind ?? '').trim()) {
    case 'assign':
      return '派工'
    case 'asked':
      return '提问'
    case 'command':
      return '命令'
    case 'done':
      return '完成'
    case 'stop':
      return '中止'
    case 'artifact':
      return '共享原件'
    case 'decision':
      return '审查结论'
    case 'message':
      return '消息'
    case '':
      return '动作未记录'
    default:
      return kind as string
  }
}

export function actionContent(a: ReplayMemberAction): string {
  const text = (a.text ?? '').replace(/\s+/g, ' ').trim()
  if (text) return text
  if (a.kind === 'message') {
    const to = a.to?.trim()
    return to ? `发给 ${to} · 正文未随动作摘要提供` : '消息正文未随动作摘要提供'
  }
  return '内容未记录'
}

export function actionRoundLabel(a: ReplayMemberAction): string | null {
  return typeof a.round === 'number' && Number.isFinite(a.round) && a.round > 0
    ? `第 ${a.round} 轮`
    : null
}

function validActions(member: TeamMemberSummary): ReplayMemberAction[] {
  return (member.actions ?? []).filter(
    (a) =>
      Boolean(a) &&
      typeof a.kind === 'string' &&
      a.kind.trim() !== '' &&
      typeof a.time === 'string' &&
      a.time.trim() !== '',
  )
}

export function memberActions(member: TeamMemberSummary, limit: number): ReplayMemberAction[] {
  const rows = validActions(member)
  rows.sort((a, b) => {
    const ta = Date.parse(a.time)
    const tb = Date.parse(b.time)
    if (Number.isFinite(ta) && Number.isFinite(tb) && ta !== tb) return tb - ta
    return 0
  })
  return rows.slice(0, limit)
}

export function memberActionsEmptyText(
  member: TeamMemberSummary,
  incomplete: boolean,
): string | null {
  if (validActions(member).length > 0) return null
  if (memberHasWork(member)) return '暂无可查看的动作'
  if (incomplete) return '动作记录未确认'
  return '尚未执行'
}

export function gapLine(g: LogGapView): string {
  const scope = g.scope?.trim() || '范围未记录'
  const reason = g.reason?.trim() || '原因未记录'
  let line = `${scope}：${reason}`
  if (g.from || g.to) {
    line += `（${g.from || '起点未记录'} ~ ${g.to || '终点未记录'}）`
  }
  return line
}

export const SECTION_LABELS: Record<TeamSection, string> = {
  collaboration: '协作记录',
  runtime: '运行事实',
  snapshot: '运行快照',
  runner: 'Runner',
  usage: '模型用量',
  messages: '消息',
  original: '原文',
}

export function noticeLine(notice: TeamNotice): string {
  const parts: string[] = [`${SECTION_LABELS[notice.section] ?? notice.section}：${notice.message}`]
  if (notice.request) parts.push(`请求 ${notice.request}`)
  if (notice.member) {
    const session = notice.member.session?.trim()
    parts.push(`成员 ${notice.member.id}${session ? ` · session ${session}` : ''}`)
  }
  return parts.join(' · ')
}

/**
 * Strict member attribution of per-request usage details, mirroring Go
 * collaborationruntime.go keep (RecordChannel "team", RecordKey session,
 * Agent id), plus scope conflict exclusion. An empty session/id never
 * attributes a record, and present project/issue must match the surface.
 */
export function memberUsageDetails(
  details: UsageDetailView[] | undefined,
  scope: TeamSurfaceScope,
  member: TeamMemberKey,
): UsageDetailView[] {
  if (!Array.isArray(details)) return []
  const session = member.session ?? ''
  const id = member.id ?? ''
  if (session.trim() === '' || id.trim() === '') return []
  return details.filter((d) => {
    if (!d || d.record_channel !== 'team') return false
    if (d.record_key !== session) return false
    if (d.agent !== id) return false
    if (d.project !== undefined && d.project !== scope.project) return false
    if (d.issue !== undefined && d.issue !== scope.issue) return false
    return true
  })
}

/** Local usage failure/hint for one member, never bleeding another member's notice. */
export function usageErrorForMember(
  data: TeamDetailData | null | undefined,
  member: TeamMemberKey,
): string | null {
  if (!data) return null
  const parts: string[] = []
  for (const notice of data.notices ?? []) {
    if (notice.section !== 'usage') continue
    if (
      notice.member &&
      (notice.member.session !== member.session || notice.member.id !== member.id)
    ) {
      continue
    }
    parts.push(notice.request ? `${notice.message}（请求 ${notice.request}）` : notice.message)
  }
  for (const g of data.usage?.gaps ?? []) {
    parts.push(`用量归档缺口：${gapLine(g)}`)
  }
  return parts.length > 0 ? parts.join('；') : null
}
