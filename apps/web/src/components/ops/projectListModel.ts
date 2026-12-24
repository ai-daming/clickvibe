import type { Item } from '../../api/types'
import { statusText } from '../../lib/derive'
import {
  ACTIVE_MEMBER_LIMIT,
  allActiveMembers,
  blockedKind,
  formatRunSeconds,
  hasRunClock,
  itemStatusLabel,
  runSecondsAt,
  stallLine,
  stageText,
  upstreamCount,
} from './overviewModel'
import {
  firstStartLabel,
  formatInstant,
  usageTokenText,
} from '../team/format'

// Pure derivations for the project 工单列表 (issue #842). Every cell reads
// only the existing Item contract (/api/items) and the shared team/format
// helpers; absent fields stay visibly 未记录 instead of being inferred.
// The status filter's default scope is exactly what the Server returns for
// the current project: the ignore rules stay server-side and are not
// re-implemented here.

/** True when the row passes the selected status filter. '' keeps the
 *  default open scope (everything the Server returned). Matching uses the
 *  raw status; a 等待你答复 row still belongs to its base status. */
export function matchesStatus(it: Item, status: string): boolean {
  return status === '' || it.status === status
}

/** Filter options derived once from the listed rows: 全部（开放） plus every
 *  status actually present, in first-appearance order. */
export function statusOptions(items: Item[]): { value: string; label: string }[] {
  const seen: { value: string; label: string }[] = []
  for (const it of items) {
    if (seen.some((s) => s.value === it.status)) continue
    seen.push({ value: it.status, label: statusText(it.status) })
  }
  return [{ value: '', label: '全部（开放）' }, ...seen]
}

/** Unknown instant cells read 未记录 (issue #842 wording). */
function instantCell(raw: string | undefined): string {
  const text = formatInstant(raw)
  return text === '时间未记录' ? '未记录' : text
}

/** Team/Runner cell: active member count from ProgressSummary; the Runner
 *  is not part of /api/items so it always reads 未记录 here. */
export function teamCellText(it: Item): string {
  const members = allActiveMembers(it)
  if (members.length === 0) {
    if (it.status === 'available' || it.status === 'starting') return '未领取'
    return '暂无活跃成员'
  }
  return `${members.length} 名成员在岗`
}

export function runnerCellText(): string {
  return 'Runner 未记录'
}

/** 首次开始 cell: provable first start or its missing reason, else 未记录. */
export function firstStartCellText(it: Item): string {
  return firstStartLabel(it.first_start, it.start_missing)
}

/** 累计运行 cell: the live run clock while executing, otherwise the
 *  accumulated seconds; without any run facts it reads 未记录. */
export function runCellText(it: Item, now: number): string {
  if (it.status === 'running' && hasRunClock(it)) {
    return formatRunSeconds(runSecondsAt(it, now))
  }
  const seconds = it.run_seconds
  if (typeof seconds === 'number' && Number.isFinite(seconds) && seconds > 0) {
    return formatRunSeconds(seconds)
  }
  return '未记录'
}

/** 已报 Tokens cell: the item's usage summary; absent usage reads 未记录. */
export function tokensCellText(it: Item): string {
  return usageTokenText(it.usage)
}

/** 更新时间 cell: the progress summary's active_at; without it 未记录. */
export function updatedCellText(it: Item): string {
  const activeAt =
    typeof it.progress?.active_at === 'string' ? it.progress.active_at.trim() : ''
  return activeAt ? instantCell(activeAt) : '未记录'
}

/** 进展/等待 cell: the running stage, the stall line for blocked rows
 *  (which already distinguishes CI、退避、依赖 and 人工阻塞 and carries a
 *  known next time), or empty. */
export function progressCellText(it: Item): string {
  if (it.status === 'running' && !it.question_id) return `阶段：${stageText(it)}`
  return stallLine(it)
}

/** Team entry: up to the visible capsule limit of active members plus the
 *  overflow count; empty when the row has no active members to show. */
export function teamEntryMembers(it: Item) {
  return allActiveMembers(it).slice(0, ACTIVE_MEMBER_LIMIT)
}

export function teamEntryOverflow(it: Item): number {
  return Math.max(0, allActiveMembers(it).length - ACTIVE_MEMBER_LIMIT)
}

/** Status badge label for one row (blocked subclass, waiting-on-user, …). */
export function rowStatusLabel(it: Item): string {
  return itemStatusLabel(it)
}

/** Upstream dependency count for the row's ↑ badge. */
export function upstreamCountOf(it: Item): number {
  return upstreamCount(it)
}

export { blockedKind }
