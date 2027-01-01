import type {
  ApprovalView,
  AuditGapView,
  AuditPreservationView,
  ChannelStatusView,
  MemberSnapshotView,
  ProjectStatusView,
  QueueEntryView,
  QueueWaitView,
  RunnerStatusView,
  StatusResponse,
  TeamSnapshotView,
  TeamStatusView,
} from '../../api/types'
import { normalizeRunnerCapabilities } from './runnerCapabilities'

// Known maps only accept own properties, so prototype keys cannot count as
// states, queue stages or wait kinds.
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

function validWait(w: unknown): w is QueueWaitView {
  if (!isRecord(w)) return false
  if (typeof w.kind !== 'string' || !hasOwn(WAIT_KIND_NAMES, w.kind)) return false
  if (typeof w.fault !== 'boolean') return false
  if (!isCount(w.count) || w.count < 1) return false
  if (!isRFC3339(w.next)) return false
  if (w.reason !== undefined && typeof w.reason !== 'string') return false
  return true
}

function validAuditGap(g: unknown): g is AuditGapView {
  if (!isRecord(g)) return false
  if (typeof g.scope !== 'string' || typeof g.reason !== 'string') return false
  if (g.event_id !== undefined && typeof g.event_id !== 'string') return false
  if (g.preserved_at !== undefined && !isDateString(g.preserved_at)) return false
  if (g.at !== undefined && !isDateString(g.at)) return false
  return true
}

const APPROVAL_MODES = ['manual', 'branch', 'paths', 'auto', 'unknown'] as const

// Optional project identity and rule payloads degrade locally: a malformed
// approval only marks that project's rules unknown/unconfirmed while its
// known name, base and queue remain visible, instead of dropping the entire
// system snapshot. Missing approval stays absent (never guessed as auto).
function normalizeApproval(a: unknown): ApprovalView | undefined {
  if (a === undefined || a === null) return undefined
  if (!isRecord(a)) {
    return {
      mode: 'unknown',
      protected_branches: [],
      protected_paths: [],
      error: '交付规则资料格式异常，无法确认实际生效规则',
    }
  }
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
  return {
    mode,
    protected_branches: protectedBranches,
    protected_paths: protectedPaths,
    ...(error ? { error } : {}),
  }
}

export type RuntimeRunner = Pick<RunnerStatusView, 'id'> & Partial<RunnerStatusView>
type TeamObservation = 'ttl_seconds' | 'started' | 'waiting'
export type RuntimeTeam = Omit<TeamStatusView, TeamObservation | 'snapshot'> &
  Partial<Pick<TeamStatusView, TeamObservation>> & { snapshot?: unknown }
type StatusArea = 'runners' | 'teams' | 'projects' | 'channels' | 'audit' | 'project_tasks'
type ReportProblem = (message: string) => void
type AuditSummaryFields = 'pending' | 'complete'
export type RuntimeAudit = Omit<AuditPreservationView, AuditSummaryFields> &
  Partial<Pick<AuditPreservationView, AuditSummaryFields>>

export interface RuntimeStatus extends Omit<StatusResponse, 'runners' | 'teams' | 'channels' | 'audit_preservation' | 'project_tasks'> {
  runners: RuntimeRunner[]
  teams: RuntimeTeam[]
  channels: Partial<StatusResponse['channels']>
  audit_preservation?: RuntimeAudit
  project_tasks?: RuntimeProjectTask[]
  problems?: Partial<Record<StatusArea, string[]>>
  incompleteLists?: Partial<Record<'runners' | 'teams' | 'projects' | 'project_tasks', true>>
}

// Unknown counts stay undefined so they do not contribute to column totals.
export interface RuntimeProjectTask {
  project: string
  running?: number
  available?: number
  availableError?: string
  waitingDependencies?: number
  waitingDependenciesError?: string
}

// Reads the opt-in project_tasks list. undefined (field absent — plain
// caller or legacy server) keeps the whole overview unknown; null is Go's
// nil slice and reads as present-but-empty. A malformed list also reads as
// unknown (never as an empty project set). A row without a project id or a
// duplicate row is dropped and reported — markIncomplete records that the
// remaining rows no longer cover the full project set, so their totals must
// not display as complete; a malformed count degrades only that cell.
function readProjectTasks(
  raw: unknown,
  report: ReportProblem,
  markIncomplete: () => void,
): RuntimeProjectTask[] | undefined {
  if (raw === undefined) return undefined
  if (raw === null) return []
  if (!Array.isArray(raw)) {
    report('project_tasks 列表格式异常')
    markIncomplete()
    return undefined
  }
  const seen = new Set<string>()
  return raw.flatMap((row, index): RuntimeProjectTask[] => {
    if (!isRecord(row) || !nonempty(row.project)) {
      report(`项目任务概况第 ${index + 1} 行缺少有效项目标识`)
      markIncomplete()
      return []
    }
    if (seen.has(row.project)) {
      report(`项目 ${row.project} 的项目任务概况记录重复，已保留首条`)
      markIncomplete()
      return []
    }
    seen.add(row.project)
    if (row.running !== undefined && !isCount(row.running)) {
      report(`项目 ${row.project} 的执行中工单数格式异常`)
    }
    if (row.available !== undefined && !isCount(row.available)) {
      report(`项目 ${row.project} 的排队待领取工单数格式异常`)
    }
    const waiting = row.waiting_dependencies
    const waitingError = optionalText(row.waiting_dependencies_error)
    const waitingCount = isCount(waiting) && !waitingError ? waiting : undefined
    return [{
      project: row.project,
      running: isCount(row.running) ? row.running : undefined,
      available: isCount(row.available) ? row.available : undefined,
      availableError: optionalText(row.available_error),
      waitingDependencies: waitingCount,
      waitingDependenciesError: waitingError ?? (waiting !== undefined && waitingCount === undefined
        ? '等待依赖工单数格式异常。'
        : undefined),
    }]
  })
}

// Column totals are complete only when every row's cell is known: partial
// data must not masquerade as a complete 合计, so any unknown cell turns
// that column's total unknown (undefined).
export function projectTaskTotals(rows: RuntimeProjectTask[]): {
  running?: number
  available?: number
  waitingDependencies?: number
} {
  const total = (pick: (row: RuntimeProjectTask) => number | undefined) => {
    let sum = 0
    for (const row of rows) {
      const value = pick(row)
      if (value === undefined) return undefined
      sum += value
    }
    return sum
  }
  return {
    running: total((r) => r.running),
    available: total((r) => r.available),
    waitingDependencies: total((r) => r.waitingDependencies),
  }
}

function nonempty(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0
}

function optionalText(value: unknown): string | undefined {
  return nonempty(value) ? value : undefined
}

function isBoolean(value: unknown): value is boolean {
  return typeof value === 'boolean'
}

function isString(value: unknown): value is string {
  return typeof value === 'string'
}

function readField<T>(
  value: unknown,
  check: (input: unknown) => input is T,
  label: string,
  invalid: ReportProblem,
): T | undefined {
  if (value === undefined || value === null) return undefined
  if (check(value)) return value
  invalid(label)
  return undefined
}

function readRunner(raw: unknown, index: number, report: ReportProblem): RuntimeRunner | undefined {
  if (!isRecord(raw) || !nonempty(raw.id)) {
    report(`Runner 第 ${index + 1} 条记录缺少有效标识`)
    return undefined
  }
  const fields: string[] = []
  const invalid = (label: string) => fields.push(label)
  let capabilities
  if (raw.capabilities !== undefined && raw.capabilities !== null) {
    const normalized = normalizeRunnerCapabilities(raw.capabilities)
    capabilities = normalized.capabilities
    for (const label of normalized.invalidFields) invalid(label)
  }
  const runner = {
    id: raw.id,
    name: optionalText(raw.name),
    version: optionalText(readField(raw.version, isString, '版本', invalid)),
    active: readField(raw.active, isCount, '已用槽位', invalid),
    capacity: readField(raw.capacity, isCount, '容量', invalid),
    online: readField(raw.online, isBoolean, '联系状态', invalid),
    started_at: readField(raw.started_at, isDateString, '启动时间', invalid),
    last_seen: readField(raw.last_seen, isDateString, '最近联系', invalid),
    paths_support: readField(raw.paths_support, isString, '路径探测支持', invalid),
    capabilities,
  }
  if (fields.length) report(`${runner.id} 的 ${fields.join('、')} 格式异常`)
  return runner
}

function readTeam(raw: unknown, index: number, report: ReportProblem): RuntimeTeam | undefined {
  if (!isRecord(raw) || !nonempty(raw.project) || !nonempty(raw.issue)) {
    report(`Team 第 ${index + 1} 条记录缺少有效的项目或工单来源`)
    return undefined
  }
  const fields: string[] = []
  const invalid = (label: string) => fields.push(label)
  const team = {
    project: raw.project,
    issue: raw.issue,
    runner_id: optionalText(readField(raw.runner_id, isString, 'Runner 标识', invalid)),
    runner_name: optionalText(raw.runner_name),
    title: optionalText(raw.title),
    stage: optionalText(raw.stage),
    ttl_seconds: readField(raw.ttl_seconds, isCount, '租约心跳', invalid),
    waiting: readField(raw.waiting, isBoolean, '等待状态', invalid),
    started: readField(raw.started, isBoolean, '启动状态', invalid),
    // RuntimeSnapshot validates the observation and each member at render time.
    snapshot: raw.snapshot,
  }
  if (fields.length) report(`${team.project} · #${team.issue} 的 ${fields.join('、')} 格式异常`)
  return team
}

function readQueue(project: Record<string, unknown> & { name: string }, report: ReportProblem) {
  const queue: QueueEntryView[] = []
  if (project.queue_error === true) return { queue, queue_error: true }
  const entries = project.queue === null ? [] : project.queue
  if (!Array.isArray(entries)) {
    report(`${project.name} 的合并队列缺失或格式异常`)
    return { queue, queue_error: true }
  }
  if (project.queue_error !== undefined && typeof project.queue_error !== 'boolean') {
    report(`${project.name} 的合并队列读取状态格式异常`)
    return { queue, queue_error: true }
  }
  let partial = false
  entries.forEach((q: unknown, index: number) => {
    const position = index + 1
    const source = isRecord(q) && nonempty(q.issue) ? `${project.name} · #${q.issue}` : `${project.name} 队列第 ${position} 项`
    if (!isRecord(q) || !nonempty(q.issue) || typeof q.stage !== 'string' || !hasOwn(STAGE_NAMES, q.stage) || !isCount(q.drifts)) {
      partial = true
      report(`${source} 的队列记录格式异常`)
      return
    }
    const wait = validWait(q.wait) ? q.wait : undefined
    const note = typeof q.note === 'string' ? q.note : undefined
    if (q.wait !== undefined && !wait) {
      partial = true
      report(`${source} 的等待详情格式异常`)
    }
    if (q.note !== undefined && note === undefined) {
      partial = true
      report(`${source} 的队列说明格式异常`)
    }
    queue.push({ issue: q.issue, stage: q.stage, drifts: q.drifts, note, wait, position })
  })
  return { queue, ...(partial ? { queue_partial: true } : {}) }
}

function readProject(raw: unknown, index: number, report: ReportProblem): ProjectStatusView | undefined {
  if (!isRecord(raw) || !nonempty(raw.name)) {
    report(`项目第 ${index + 1} 条记录缺少有效名称`)
    return undefined
  }
  const fields: string[] = []
  const invalid = (label: string) => fields.push(label)
  const project = {
    name: raw.name,
    kind: readField(raw.kind, isString, '仓库类型', invalid) ?? '',
    base: readField(raw.base, isString, '目标分支', invalid) ?? '',
    manual: readField(raw.manual, isBoolean, '人工审批状态', invalid),
    require_spec: readField(raw.require_spec, isBoolean, '实施说明要求', invalid),
    repo: readField(raw.repo, isString, '仓库标识', invalid)?.trim() || undefined,
    approval: normalizeApproval(raw.approval),
    ...readQueue({ ...raw, name: raw.name }, report),
  }
  if (fields.length) report(`${project.name} 的 ${fields.join('、')} 格式异常`)
  return project
}

function readChannel(raw: unknown, names: Record<string, string>, label: string, report: ReportProblem): ChannelStatusView | undefined {
  if (raw === undefined || raw === null) return undefined
  if (!isRecord(raw) || typeof raw.state !== 'string' || !hasOwn(names, raw.state)) {
    report(`${label}状态格式异常`)
    return undefined
  }
  return {
    state: raw.state,
    at: readField(raw.at, isDateString, '时间', () => report(`${label}状态时间格式异常`)),
  }
}

function readAudit(raw: unknown, report: ReportProblem): RuntimeAudit | undefined {
  if (raw === undefined) return undefined
  if (!isRecord(raw)) {
    report('审计留证状态格式异常')
    return undefined
  }
  let gaps: AuditGapView[] | undefined
  if (Array.isArray(raw.gaps)) {
    gaps = raw.gaps.filter((gap: unknown, index: number): gap is AuditGapView => {
      if (validAuditGap(gap)) return true
      report(`审计留证第 ${index + 1} 条待补记录格式异常`)
      return false
    })
  } else if (raw.gaps !== undefined) {
    report('审计待补记录列表格式异常')
  }
  const invalid = (label: string) => report(`审计${label}格式异常`)
  if (raw.pending === undefined) report('审计保全暂存计数未返回')
  if (raw.complete === undefined) report('审计留证完整状态未返回')
  function readAuditField<T>(value: unknown, check: (input: unknown) => input is T, label: string): T | undefined {
    if (value === null) invalid(label)
    return readField(value, check, label, invalid)
  }
  return {
    pending: readAuditField(raw.pending, isCount, '保全暂存计数'),
    complete: readAuditField(raw.complete, isBoolean, '留证完整状态'),
    gaps,
    truncated: readAuditField(raw.truncated, isBoolean, '待补截断状态'),
    unpreserved: readAuditField(raw.unpreserved, isCount, '无法保全计数'),
    last_unpreserved: readAuditField(raw.last_unpreserved, validAuditGap, '最近无法保全记录'),
    diagnostic: readAuditField(raw.diagnostic, isString, '诊断'),
  }
}

// Go encodes empty nil slices as null. Missing and malformed lists are
// explicitly marked incomplete; callers can display valid rows while keeping
// totals and empty states honest.
export function normalizeStatus(raw: unknown): RuntimeStatus | null {
  if (!isRecord(raw)) return null
  const data = raw
  const problems: NonNullable<RuntimeStatus['problems']> = {}
  const incompleteLists: NonNullable<RuntimeStatus['incompleteLists']> = {}
  const report = (area: StatusArea): ReportProblem => (message) => (problems[area] ??= []).push(message)
  function readList<T>(
    key: keyof typeof incompleteLists,
    label: string,
    read: (value: unknown, index: number, report: ReportProblem) => T | undefined,
  ): T[] {
    const list = data[key]
    if (list === null) return []
    if (!Array.isArray(list)) {
      incompleteLists[key] = true
      report(key)(`${label} 列表${list === undefined ? '未返回' : '格式异常'}`)
      return []
    }
    return list.flatMap((value: unknown, index: number) => {
      const row = read(value, index, report(key))
      if (row !== undefined) return [row]
      incompleteLists[key] = true
      return []
    })
  }
  const channels = isRecord(raw.channels) ? raw.channels : {}
  if (raw.channels != null && !isRecord(raw.channels)) {
    report('channels')('渠道状态格式异常')
  }
  const markProjectTasksIncomplete = () => {
    incompleteLists.project_tasks = true
  }
  const projects = readList('projects', '项目', readProject)
  const project_tasks = readProjectTasks(data.project_tasks, report('project_tasks'), markProjectTasksIncomplete)
  // Issue #982: when the overview was requested and the configured project
  // set itself read completely, every configured project must have a row. A
  // missing row stays visible with unknown cells and keeps the totals from
  // masquerading as complete over the projects that did report.
  if (project_tasks !== undefined && !incompleteLists.projects) {
    const known = new Set(project_tasks.map((row) => row.project))
    for (const project of projects) {
      if (!known.has(project.name)) {
        report('project_tasks')(`项目 ${project.name} 缺少项目任务概况记录`)
        markProjectTasksIncomplete()
        project_tasks.push({ project: project.name })
      }
    }
  }
  return {
    runners: readList('runners', 'Runner', readRunner),
    teams: readList('teams', 'Team', readTeam),
    projects,
    project_tasks,
    channels: {
      intake: readChannel(channels.intake, INTAKE_NAMES, 'Intake 讨论服务', report('channels')),
      feishu: readChannel(channels.feishu, FEISHU_NAMES, '飞书', report('channels')),
    },
    audit_preservation: readAudit(raw.audit_preservation, report('audit')),
    problems,
    incompleteLists,
  }
}

function hasTeamSnapshotTotals(snap: unknown): snap is Omit<TeamSnapshotView, 'members'> & { members?: unknown } {
  return isRecord(snap) &&
    isCount(snap.used_seconds) &&
    isCount(snap.limit_seconds) &&
    isCount(snap.watchdog_seconds) &&
    isCount(snap.rotate_bytes) &&
    typeof snap.paused === 'boolean' &&
    (snap.session === undefined || typeof snap.session === 'string') &&
    (snap.instance === undefined || typeof snap.instance === 'string')
}

export function isValidMemberSnapshot(member: unknown): member is MemberSnapshotView {
  return isRecord(member) &&
    nonempty(member.id) &&
    typeof member.role === 'string' &&
    typeof member.state === 'string' &&
    (member.activity === undefined || typeof member.activity === 'string') &&
    (member.model === undefined || typeof member.model === 'string') &&
    (member.provider === undefined || typeof member.provider === 'string') &&
    isCount(member.elapsed_seconds) &&
    isCount(member.idle_seconds) &&
    isCount(member.context_bytes) &&
    isCount(member.rotations) &&
    typeof member.tool_active === 'boolean'
}

export function isValidTeamSnapshot(snap: unknown): snap is TeamSnapshotView {
  return hasTeamSnapshotTotals(snap) && Array.isArray(snap.members) && snap.members.every(isValidMemberSnapshot)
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

export function summaryLine(runners: RuntimeRunner[], incomplete = false): string {
  if (incomplete && !runners.length) return 'Runner 状态不可用'
  const online = runners.filter(r => r.online === true)
  const offline = runners.filter(r => r.online === false)
  const unknown = runners.length - online.length - offline.length
  const counts = `在线 Runner ${online.length} 台 · 失联 ${offline.length} 台`
  const scope = incomplete || unknown ? `已知 ${counts}` : counts
  if (incomplete || unknown || online.some(r => r.active === undefined || r.capacity === undefined)) {
    return `${scope}${unknown ? ` · 联系状态未上报 ${unknown} 台` : ''} · 在线槽位统计不完整`
  }
  let used = 0
  let capacity = 0
  let spare = 0
  for (const { active, capacity: slots } of online) {
    if (active === undefined || slots === undefined) continue
    used += active
    capacity += slots
    spare += Math.max(0, slots - active)
  }
  return `${scope} · 运行中 ${used} / ${capacity}（可再领 ${spare} 单）`
}

export function memberRoleName(m: MemberSnapshotView): string {
  return knownName(ROLE_NAMES, m.role)
}

export function memberStateName(m: MemberSnapshotView): string {
  return knownName(MEMBER_STATE_NAMES, m.state)
}
