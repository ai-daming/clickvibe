import type {
  ApprovalView,
  AuditPreservationView,
  MemberSnapshotView,
  RunnerStatusView,
  StatusResponse,
  TeamSnapshotView,
} from '../../api/types'

// Runtime status contracts and validation for GET /api/status (issue #628).
// The overview is a read-only point-in-time observation: every field is
// validated at the fetch boundary so malformed data clears the old snapshot
// instead of rendering guessed values. Known maps are only read through own
// properties, so prototype keys such as "toString" never count as a stage,
// channel state or wait kind.

export const STAGE_NAMES: Record<string, string> = {
  wait: '排队等待',
  verify: '验证中',
  checks: '检查中',
  publish: '发布中',
}

export const WAIT_KIND_NAMES: Record<string, string> = {
  checks: '托管 CI 检查',
  merge: '合入',
  publish: '发布',
  review: '审查',
  close: '关闭工单',
  remote: '远端读取',
  claim: '领取',
  queue: '合并队列',
  model: '模型服务',
}

export const INTAKE_NAMES: Record<string, string> = {
  disabled: '未启用',
  unknown: '未知',
  ok: '正常',
  error: '异常',
}

export const FEISHU_NAMES: Record<string, string> = {
  disabled: '未启用',
  webhook: 'Webhook',
  connecting: '长连接建立中',
  connected: '长连接已连接',
  disconnected: '长连接已断开',
}

export const ROLE_NAMES: Record<string, string> = {
  lead: 'Lead',
  worker: 'Worker',
  reviewer: 'Reviewer',
}

export const MEMBER_STATE_NAMES: Record<string, string> = {
  queued: '排队',
  running: '执行中',
  idle: '空闲',
  stopped: '已停止',
}

export function hasOwn(map: Record<string, string>, key: string): boolean {
  return Object.prototype.hasOwnProperty.call(map, key)
}

export function knownName(map: Record<string, string>, key: string): string {
  return hasOwn(map, key) ? map[key] : key
}

export function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

export function isCount(v: unknown): v is number {
  return typeof v === 'number' && Number.isSafeInteger(v) && v >= 0
}

export function isDateString(v: unknown): v is string {
  return typeof v === 'string' && !Number.isNaN(new Date(v).getTime())
}

// Wait timestamps must be real RFC3339 instants: correct shape, valid
// calendar day (including leap years) and a parsable instant.
export function isRFC3339(v: unknown): v is string {
  if (typeof v !== 'string') return false
  const m =
    /^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.\d+)?(?:[Zz]|([+-])(\d{2}):(\d{2}))$/.exec(
      v,
    )
  if (!m) return false
  const y = Number(m[1])
  const mo = Number(m[2])
  const d = Number(m[3])
  const h = Number(m[4])
  const mi = Number(m[5])
  const se = Number(m[6])
  const oh = m[8] === undefined ? 0 : Number(m[8])
  const om = m[9] === undefined ? 0 : Number(m[9])
  if (mo < 1 || mo > 12 || h > 23 || mi > 59 || se > 59 || oh > 23 || om > 59) return false
  const leap = (y % 4 === 0 && y % 100 !== 0) || y % 400 === 0
  const days = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
  if (d < 1 || d > days[mo - 1]) return false
  return !Number.isNaN(new Date(v).getTime())
}

function validWait(w: unknown): boolean {
  if (!isRecord(w)) return false
  if (typeof w.kind !== 'string' || !hasOwn(WAIT_KIND_NAMES, w.kind)) return false
  if (typeof w.fault !== 'boolean') return false
  if (!isCount(w.count) || w.count < 1) return false
  if (!isRFC3339(w.next)) return false
  if (w.reason !== undefined && typeof w.reason !== 'string') return false
  return true
}

function isChannel(v: unknown, states: Record<string, string>): boolean {
  if (!isRecord(v)) return false
  if (typeof v.state !== 'string' || !hasOwn(states, v.state)) return false
  if (v.at !== undefined && v.at !== null && !isDateString(v.at)) return false
  return true
}

// Audit preservation contracts (issue #706 ported into the #628 runtime
// view): the server only projects redacted, bounded facts, and every field
// must be strictly well-typed. The top-level audit_preservation is an
// optional extension: when a legacy server omits it the existing render is
// kept unchanged.
function validAuditGap(g: unknown): boolean {
  if (!isRecord(g)) return false
  if (typeof g.scope !== 'string' || typeof g.reason !== 'string') return false
  if (g.event_id !== undefined && typeof g.event_id !== 'string') return false
  if (g.preserved_at !== undefined && !isDateString(g.preserved_at)) return false
  if (g.at !== undefined && !isDateString(g.at)) return false
  return true
}

export function isValidAuditPreservation(a: unknown): a is AuditPreservationView {
  if (!isRecord(a)) return false
  if (!isCount(a.pending) || typeof a.complete !== 'boolean') return false
  if (a.gaps !== undefined) {
    if (!Array.isArray(a.gaps)) return false
    for (const g of a.gaps) {
      if (!validAuditGap(g)) return false
    }
  }
  if (a.truncated !== undefined && typeof a.truncated !== 'boolean') return false
  if (a.unpreserved !== undefined && !isCount(a.unpreserved)) return false
  if (a.last_unpreserved !== undefined && !validAuditGap(a.last_unpreserved)) return false
  if (a.diagnostic !== undefined && typeof a.diagnostic !== 'string') return false
  return true
}

const APPROVAL_MODES = ['manual', 'branch', 'paths', 'auto', 'unknown'] as const

function validApproval(a: unknown): a is ApprovalView {
  if (!isRecord(a)) return false
  if (typeof a.mode !== 'string' || !APPROVAL_MODES.includes(a.mode as ApprovalView['mode'])) {
    return false
  }
  if (
    !Array.isArray(a.protected_branches) ||
    !a.protected_branches.every((v) => typeof v === 'string') ||
    !Array.isArray(a.protected_paths) ||
    !a.protected_paths.every((v) => typeof v === 'string')
  ) {
    return false
  }
  if (a.error !== undefined && typeof a.error !== 'string') return false
  return true
}

// Optional project identity and rule payloads degrade locally: a malformed
// approval only marks that project's rules unknown/unconfirmed while its
// known name, base and queue remain visible, instead of dropping the entire
// system snapshot. Missing approval stays absent (never guessed as auto).
function normalizeProject(p: Record<string, unknown>): Record<string, unknown> {
  const out: Record<string, unknown> = { ...p }
  if (p.queue === null) out.queue = []
  if ('repo' in p) {
    const repo = typeof p.repo === 'string' ? p.repo.trim() : ''
    if (repo) out.repo = repo
    else delete out.repo
  }
  if (p.approval === undefined || p.approval === null) {
    delete out.approval
    return out
  }
  if (!isRecord(p.approval)) {
    out.approval = {
      mode: 'unknown',
      protected_branches: [],
      protected_paths: [],
      error: '交付规则资料格式异常，无法确认实际生效规则',
    }
    return out
  }
  const a = p.approval
  const notes: string[] = []
  const mode =
    typeof a.mode === 'string' && APPROVAL_MODES.includes(a.mode as ApprovalView['mode'])
      ? (a.mode as ApprovalView['mode'])
      : 'unknown'
  if (mode !== a.mode) notes.push('交付规则模式缺失或无法识别')
  const readList = (v: unknown, label: string): string[] => {
    if (v === null) return []
    if (Array.isArray(v) && v.every((item) => typeof item === 'string')) {
      return [...(v as string[])]
    }
    notes.push(`${label}缺失或格式异常`)
    return []
  }
  const protectedBranches = readList(a.protected_branches, '保护分支清单')
  const protectedPaths = readList(a.protected_paths, '受保护路径清单')
  let error: string | undefined
  if (a.error !== undefined && a.error !== null) {
    if (typeof a.error === 'string') {
      if (a.error.trim()) error = a.error.trim()
    } else {
      notes.push('规则读取异常信息缺失或格式异常')
    }
  }
  if (notes.length) {
    error = [error, ...notes].filter(Boolean).join('；')
  }
  out.approval = {
    mode,
    protected_branches: protectedBranches,
    protected_paths: protectedPaths,
    ...(error ? { error } : {}),
  }
  return out
}

function validStatus(d: unknown): d is StatusResponse {
  if (!isRecord(d)) return false
  if (!Array.isArray(d.runners) || !Array.isArray(d.teams) || !Array.isArray(d.projects)) {
    return false
  }
  if (!isRecord(d.channels)) return false
  if (
    !isChannel(d.channels.intake, INTAKE_NAMES) ||
    !isChannel(d.channels.feishu, FEISHU_NAMES)
  ) {
    return false
  }
  if (d.audit_preservation !== undefined && !isValidAuditPreservation(d.audit_preservation)) {
    return false
  }
  for (const r of d.runners) {
    if (!isRecord(r)) return false
    if (typeof r.id !== 'string' || typeof r.version !== 'string') return false
    if (!isCount(r.capacity) || !isCount(r.active) || typeof r.online !== 'boolean') return false
    if (!isDateString(r.started_at) || !isDateString(r.last_seen)) return false
  }
  for (const tm of d.teams) {
    if (!isRecord(tm)) return false
    if (
      typeof tm.project !== 'string' ||
      typeof tm.issue !== 'string' ||
      !isCount(tm.ttl_seconds) ||
      typeof tm.waiting !== 'boolean' ||
      typeof tm.started !== 'boolean'
    ) {
      return false
    }
    // title and snapshot are optional and validated at the card boundary:
    // a malformed snapshot only degrades its own team card.
  }
  for (const p of d.projects) {
    if (!isRecord(p)) return false
    if (
      typeof p.name !== 'string' ||
      typeof p.kind !== 'string' ||
      typeof p.base !== 'string' ||
      typeof p.manual !== 'boolean' ||
      typeof p.require_spec !== 'boolean'
    ) {
      return false
    }
    if (!Array.isArray(p.queue)) return false
    if (p.queue_error !== undefined && typeof p.queue_error !== 'boolean') return false
    if (p.repo !== undefined && (typeof p.repo !== 'string' || !p.repo)) return false
    if (p.approval !== undefined && !validApproval(p.approval)) return false
    for (const q of p.queue) {
      if (!isRecord(q)) return false
      if (
        typeof q.issue !== 'string' ||
        typeof q.stage !== 'string' ||
        !hasOwn(STAGE_NAMES, q.stage) ||
        !isCount(q.drifts)
      ) {
        return false
      }
      if (q.note !== undefined && typeof q.note !== 'string') return false
      if (q.wait !== undefined && !validWait(q.wait)) return false
    }
  }
  return true
}

// normalizeStatus turns Go's JSON null slices into empty arrays at the
// fetch boundary, then applies the strict contract check. Anything else
// malformed yields null so the view clears its old snapshot.
export function normalizeStatus(raw: unknown): StatusResponse | null {
  if (!isRecord(raw)) return null
  const asArray = (v: unknown) => (v === null ? [] : v)
  const projects = asArray(raw.projects)
  const normalized = {
    ...raw,
    runners: asArray(raw.runners),
    teams: asArray(raw.teams),
    projects: Array.isArray(projects)
      ? projects.map((p) => (isRecord(p) ? normalizeProject(p) : p))
      : projects,
  }
  return validStatus(normalized) ? normalized : null
}

export function isValidTeamSnapshot(snap: unknown): snap is TeamSnapshotView {
  if (!isRecord(snap)) return false
  if (
    !isCount(snap.used_seconds) ||
    !isCount(snap.limit_seconds) ||
    !isCount(snap.watchdog_seconds) ||
    !isCount(snap.rotate_bytes)
  ) {
    return false
  }
  if (snap.session !== undefined && typeof snap.session !== 'string') return false
  if (snap.instance !== undefined && typeof snap.instance !== 'string') return false
  if (typeof snap.paused !== 'boolean' || !Array.isArray(snap.members)) return false
  for (const m of snap.members) {
    if (!isRecord(m)) return false
    if (
      typeof m.id !== 'string' ||
      !m.id ||
      typeof m.role !== 'string' ||
      typeof m.state !== 'string'
    ) {
      return false
    }
    if (m.activity !== undefined && typeof m.activity !== 'string') return false
    if (m.model !== undefined && typeof m.model !== 'string') return false
    if (m.provider !== undefined && typeof m.provider !== 'string') return false
    if (
      !isCount(m.elapsed_seconds) ||
      !isCount(m.idle_seconds) ||
      !isCount(m.context_bytes) ||
      !isCount(m.rotations) ||
      typeof m.tool_active !== 'boolean'
    ) {
      return false
    }
  }
  return true
}

export function formatDuration(n: number): string {
  if (n < 60) return `${n} 秒`
  const h = Math.floor(n / 3600)
  const m = Math.floor((n % 3600) / 60)
  if (h === 0) return `${m} 分钟`
  return m === 0 ? `${h} 小时` : `${h} 小时 ${m} 分钟`
}

export function formatTime(iso: string | null | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '—' : d.toLocaleString()
}

export function summaryLine(runners: RunnerStatusView[]): string {
  let online = 0
  let run = 0
  let cap = 0
  let spare = 0
  for (const r of runners) {
    if (!r.online) continue
    online++
    run += r.active
    cap += r.capacity
    spare += Math.max(0, r.capacity - r.active)
  }
  return `在线 Runner ${online} 台 · 失联 ${runners.length - online} 台 · 运行中 ${run} / ${cap}（可再领 ${spare} 单）`
}

export function memberRoleName(m: MemberSnapshotView): string {
  return knownName(ROLE_NAMES, m.role)
}

export function memberStateName(m: MemberSnapshotView): string {
  return knownName(MEMBER_STATE_NAMES, m.state)
}
