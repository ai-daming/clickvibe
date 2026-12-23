import type { Item } from '../../api/types'
import { statusText } from '../../lib/derive'
import { MEMBER_STATE_NAMES, ROLE_NAMES, knownName } from './runtimeModel'

// Pure derivations for the 工单总览 cards (issues #628, #677). The Server
// owns the redacted, length-bounded `detail`; the console only collapses
// whitespace, caps one card line, and adds the structured next retry/query
// time when an automatic wait carries one. Placeholders cover older
// responses that omit a derived detail without guessing any cause locally.

const STALLED = new Set(['blocked', 'paused', 'approval', 'needs_input', 'waiting'])

const STALL_PLACEHOLDER: Record<string, string> = {
  blocked: '等待依赖或项目条件满足，暂不领取',
  paused: '已暂停，等待人工恢复',
  approval: '等待批准合并 PR',
  needs_input: '等待你答复，请点开工单处理',
  waiting: 'Lead 正在等待你的答复，请点开工单处理',
}

const STALL_MAX = 160

/** Automatic backoff waits (status blocked + structured wait_kind) are not a
 *  manual blocker, matching the Server's autoWait distinction. */
export function isAutoWait(it: Item): boolean {
  return it.status === 'blocked' && typeof it.wait_kind === 'string' && it.wait_kind !== ''
}

/** The next retry/query moment in the browser's local zone, or '' when the
 *  record has no parseable structured wait_next (legacy rows stay fallback). */
export function waitNextText(it: Item): string {
  if (!isAutoWait(it) || typeof it.wait_next !== 'string' || it.wait_next === '') return ''
  const t = new Date(it.wait_next)
  if (Number.isNaN(t.getTime())) return ''
  return t.toLocaleString('zh-CN', { hour12: false })
}

export function waitNextLabel(it: Item): string {
  return it.wait_kind === 'checks' ? '下次查询' : '下次重试'
}

// ---- #677 blocked display subclasses ----

/** Blocked display subclasses (issue #677). The backend keeps the single
 *  "blocked" status; only authoritative structured fields decide the
 *  subclass — never free-text detail. */
export type BlockedKind = 'dependency' | 'checks' | 'retry' | 'block'

export const BLOCKED_BADGE: Record<BlockedKind, string> = {
  dependency: '等待依赖',
  checks: '等待 CI',
  retry: '等待重试',
  block: '受阻',
}

function cleanRefs(raw: unknown): string[] {
  if (!Array.isArray(raw)) return []
  const out: string[] = []
  for (const r of raw) {
    if (typeof r === 'string' && r !== '' && !out.includes(r)) out.push(r)
  }
  return out
}

/** Dependency references this item is actually waiting on. Per the #677
 *  contract only waiting_for names a dependency wait; an admission or label
 *  block does not set it even when blocked_by lists declared dependencies. */
export function waitingRefs(it: Item): string[] {
  return cleanRefs(it.waiting_for)
}

/** All known upstream dependencies for dependency-count display: blocked_by
 *  is the complete set; legacy rows that only carry waiting_for fall back to
 *  that subset. */
export function dependencyRefs(it: Item): string[] {
  if (Array.isArray(it.blocked_by)) return cleanRefs(it.blocked_by)
  return waitingRefs(it)
}

/** Which blocked subclass this card shows. wait_kind stays an automatic-wait
 *  signal (checks / backoff retry); a dependency wait is signaled only by a
 *  non-empty waiting_for. Everything else that reaches status blocked —
 *  admission/label interception, non-transient claim failures — stays the
 *  warning-colored 受阻. */
export function blockedKind(it: Item): BlockedKind | '' {
  if (it.status !== 'blocked' || it.question_id) return ''
  if (waitingRefs(it).length > 0) return 'dependency'
  const wk = typeof it.wait_kind === 'string' ? it.wait_kind : ''
  if (wk === 'checks') return 'checks'
  if (wk !== '') return 'retry'
  return 'block'
}

/** Dependency-wait reason: same-project refs render as `等待 #N`, cross-
 *  project refs keep the project prefix. Empty without known waiting refs. */
export function dependencyReason(it: Item): string {
  const refs = waitingRefs(it)
  if (refs.length === 0) return ''
  const prefix = it.project + '#'
  const short = refs.map((r) => (r.startsWith(prefix) ? r.slice(it.project.length) : r))
  return `等待 ${short.join('、')}`
}

/** One-line stall summary shown on a card; empty for non-stalled items. */
export function stallLine(it: Item): string {
  const s = it.question_id ? 'waiting' : it.status
  if (!STALLED.has(s)) return ''
  if (blockedKind(it) === 'dependency') {
    const dep = dependencyReason(it)
    if (dep) return dep
  }
  let d = String(it.detail ?? '').replace(/\s+/g, ' ').trim()
  const t = waitNextText(it)
  if (t) {
    const suffix = (d ? '；' : '') + waitNextLabel(it) + '：' + t
    if (d.length + suffix.length > STALL_MAX) {
      d = d.slice(0, STALL_MAX - suffix.length - 1) + '…'
    }
    return d + suffix
  }
  if (d) return d.length > STALL_MAX ? d.slice(0, STALL_MAX) + '…' : d
  return STALL_PLACEHOLDER[s] ?? ''
}

/** Badge wording for one card: blocked subclass, waiting-on-user or status. */
export function itemStatusLabel(it: Item): string {
  const kind = blockedKind(it)
  if (kind) return BLOCKED_BADGE[kind]
  if (it.question_id) return '等待你答复'
  return statusText(it.status)
}

// ---- #677 running clock ----

function nonNegativeSeconds(v: unknown): number {
  return typeof v === 'number' && Number.isFinite(v) && v > 0 ? Math.floor(v) : 0
}

function parseInstant(v: unknown): number | null {
  if (typeof v !== 'string' || v === '') return null
  const t = Date.parse(v)
  return Number.isFinite(t) ? t : null
}

/** Accumulated executing seconds for this item at instant `now` (ms). The
 *  server's run_seconds is authoritative history; run_started_at is the
 *  only allowed live extrapolation. Missing or malformed fields fall back
 *  to plain run_seconds — never negative, never NaN. */
export function runSecondsAt(it: Item, now: number): number {
  const base = nonNegativeSeconds(it.run_seconds)
  const start = parseInstant(it.run_started_at)
  if (start === null) return base
  const delta = Number.isFinite(now) ? Math.floor((now - start) / 1000) : 0
  return base + Math.max(0, delta)
}

/** True when a running card has enough authoritative data for a run clock:
 *  either persisted seconds or a parseable current-round start. Legacy rows
 *  with neither hide the clock instead of showing a fabricated value. */
export function hasRunClock(it: Item): boolean {
  return nonNegativeSeconds(it.run_seconds) > 0 || parseInstant(it.run_started_at) !== null
}

/** Human run time: `<1m`, `24m`, `1h 05m`. Invalid/negative values degrade
 *  to `<1m` rather than NaN. */
export function formatRunSeconds(sec: number): string {
  if (!Number.isFinite(sec) || sec < 60) return '<1m'
  const total = Math.floor(sec)
  if (total < 3600) return `${Math.floor(total / 60)}m`
  const h = Math.floor(total / 3600)
  const m = Math.floor((total % 3600) / 60)
  return `${h}h ${String(m).padStart(2, '0')}m`
}

// ---- #677 running team status ----

/** Current stage label with a safe fallback when no TeamSnapshot has landed
 *  yet or the stage is missing/malformed. */
export function stageText(it: Item): string {
  const stage = typeof it.progress?.stage === 'string' ? it.progress.stage.trim() : ''
  if (stage) return stage
  return statusText(it.status) || '状态待确认'
}

export interface MemberCapsule {
  roleLabel: string
  id: string
  state: 'running' | 'queued'
  activity: string
  elapsed: number
}

export const ACTIVE_MEMBER_LIMIT = 3

/** All active members (running / queued only), uncapped. Card rendering
 *  builds this array once and slices it for capsules and overflow. */
export function allActiveMembers(it: Item): MemberCapsule[] {
  const raw = it.progress?.members
  if (!Array.isArray(raw)) return []
  const out: MemberCapsule[] = []
  for (const item of raw) {
    if (!item || typeof item !== 'object') continue
    const m = item as unknown as Record<string, unknown>
    if (m.state !== 'running' && m.state !== 'queued') continue
    const role = typeof m.role === 'string' ? m.role.trim() : ''
    const id = typeof m.id === 'string' ? m.id.trim() : ''
    const activity = typeof m.activity === 'string' ? m.activity.trim() : ''
    out.push({
      roleLabel: role ? knownName(ROLE_NAMES, role) : '成员',
      id: id || '成员',
      state: m.state,
      activity,
      elapsed: nonNegativeSeconds(m.elapsed_seconds),
    })
  }
  return out
}

/** Active members (running / queued only), capped at the 3 visible capsules.
 *  Only ProgressSummary whitelisted member fields are read. */
export function activeMembers(it: Item): MemberCapsule[] {
  return allActiveMembers(it).slice(0, ACTIVE_MEMBER_LIMIT)
}

/** Active members beyond the 3 visible capsules (`+N` overflow). */
export function memberOverflow(it: Item): number {
  return Math.max(0, allActiveMembers(it).length - ACTIVE_MEMBER_LIMIT)
}

/** The hidden members represented by the `+N` overflow capsule. */
export function hiddenActiveMembers(it: Item): MemberCapsule[] {
  return allActiveMembers(it).slice(ACTIVE_MEMBER_LIMIT)
}

/** Visible capsule label: whitelisted role plus whitelisted activity; a
 *  queued member without an activity still states that it is queued. */
export function memberCapsuleText(m: MemberCapsule): string {
  if (m.activity) return `${m.roleLabel} · ${m.activity}`
  if (m.state === 'queued') return `${m.roleLabel} · 排队`
  return m.roleLabel
}

/** Hover detail for one member capsule: identifier, role, state, activity
 *  and this round's elapsed time in the same readable format as the card. */
export function memberTitle(m: MemberCapsule): string {
  const parts = [m.id, m.roleLabel, knownName(MEMBER_STATE_NAMES, m.state)]
  if (m.activity) parts.push(m.activity)
  parts.push(`本轮已运行 ${formatRunSeconds(m.elapsed)}`)
  return parts.join(' · ')
}

// ---- #677 dependency counts ----

/** Stable project#issue identity for dependency reference counting. */
export function itemKey(it: Item): string {
  return `${it.project}#${it.issue.id}`
}

/** Upstream dependency count for the card header. */
export function upstreamCount(it: Item): number {
  return dependencyRefs(it).length
}

/** One pass over the visible items summarising downstream (`↓`) counts by
 *  project#issue reference. The overview recomputes this only when the
 *  visible list changes, never on the per-second run-clock tick. */
export function downstreamCounts(items: Item[]): Map<string, number> {
  const counts = new Map<string, number>()
  for (const other of items) {
    const self = itemKey(other)
    for (const ref of dependencyRefs(other)) {
      if (ref === self) continue
      counts.set(ref, (counts.get(ref) ?? 0) + 1)
    }
  }
  return counts
}

/** Single-item downstream lookup over the listed items (convenience wrapper
 *  around the one-pass summary). */
export function downstreamCount(items: Item[], it: Item): number {
  return downstreamCounts(items).get(itemKey(it)) ?? 0
}
