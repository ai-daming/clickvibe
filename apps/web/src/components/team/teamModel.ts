// Pure assembly of TeamDetailData from the exact issue scope's collaboration
// report, optional list Item and /api/status Runner fact. Nothing here
// invents a value: runs and members merge strictly by (session, member id),
// a stale or unbound live snapshot is ignored, and each malformed/local
// failure becomes one bounded TeamNotice while verified siblings stay.
import type {
  FirstStart,
  Item,
  LatestModel,
  LogGapView,
  RunFacts,
  RuntimeReport,
  StartMissingReason,
  TeamSnapshotView,
  UsageSummary,
} from '../../api/types'
import { isCount, isRFC3339, isRecord } from '../ops/runtimeModel'
import { normalizeUsageReport, type UsageDetailView } from '../ops/usageContract'
import type {
  ReplayConversationMessage,
  ReplayMemberAction,
  ReplayReport,
} from '../replay/contracts'
import {
  MODEL_SOURCE_SNAPSHOT,
  START_MISSING_ARCHIVE,
  START_MISSING_UNPROVEN,
  START_MISSING_UNSTARTED,
  START_QUEUE,
  START_TEAM,
  type TeamDetailData,
  type TeamMemberSummary,
  type TeamNotice,
  type TeamRunGroup,
  type TeamRunnerRef,
  type TeamSection,
} from './contracts'
import { parseUsageSummary, summarizeUsageRows } from './usageFacts'
import { boundedText } from './teamRunner'

const START_MISSING = new Set<string>([
  START_MISSING_UNSTARTED,
  START_MISSING_UNPROVEN,
  START_MISSING_ARCHIVE,
])

export function collaborationRequestPath(project: string, issue: string): string {
  const q = new URLSearchParams({ project, issue })
  return `/api/logs/collaboration?${q.toString()}`
}

function sectionForNote(note: string): TeamSection {
  if (note.includes('快照')) return 'snapshot'
  if (note.includes('用量')) return 'usage'
  if (note.includes('消息')) return 'messages'
  if (
    note.includes('运行') ||
    note.includes('轮次') ||
    note.includes('首次开始') ||
    note.includes('开始缺失') ||
    note.includes('成员运行事实')
  ) {
    return 'runtime'
  }
  return 'collaboration'
}

function validFirstStart(v: unknown): FirstStart | undefined {
  if (!isRecord(v) || !isRFC3339(v.started_at)) return undefined
  if (v.kind !== START_TEAM && v.kind !== START_QUEUE) return undefined
  if (v.session !== undefined && typeof v.session !== 'string') return undefined
  const session = typeof v.session === 'string' && v.session.trim() ? v.session : undefined
  return {
    started_at: v.started_at,
    kind: v.kind,
    ...(session ? { session } : {}),
  }
}

function validStartMissing(v: unknown): StartMissingReason | undefined {
  return typeof v === 'string' && START_MISSING.has(v)
    ? (v as StartMissingReason)
    : undefined
}

interface ItemFacts {
  firstStart?: FirstStart
  startMissing?: StartMissingReason
  runSeconds?: number
  runStartedAt?: string
  runUntil?: string
  usage?: UsageSummary
}

function readItemFacts(item: Item | undefined): ItemFacts {
  if (!item) return {}
  const facts: ItemFacts = {}
  if (item.first_start !== undefined && item.first_start !== null) {
    facts.firstStart = validFirstStart(item.first_start)
  }
  if (item.start_missing !== undefined && item.start_missing !== null) {
    facts.startMissing = validStartMissing(item.start_missing)
  }
  if (isCount(item.run_seconds)) facts.runSeconds = item.run_seconds
  if (isRFC3339(item.run_started_at)) facts.runStartedAt = item.run_started_at
  if (isRFC3339(item.run_until)) facts.runUntil = item.run_until
  if (item.usage !== undefined && item.usage !== null) {
    const parsed = parseUsageSummary(item.usage)
    if (parsed.summary) facts.usage = parsed.summary
  }
  return facts
}

function matchesScope(project: string | undefined, issue: string | undefined, wantedProject: string, wantedIssue: string): boolean {
  if (project !== undefined && project !== wantedProject) return false
  if (issue !== undefined && issue !== wantedIssue) return false
  return true
}

function actionTime(time: string): number | null {
  const ms = Date.parse(time)
  return Number.isNaN(ms) ? null : ms
}

function recentActions(actions: ReplayMemberAction[] | undefined): ReplayMemberAction[] | undefined {
  if (!actions?.length) return undefined
  const ordered = actions
    .map((action, index) => ({ action, index, at: actionTime(action.time) }))
    .sort((a, b) => {
      if (a.at === b.at) return a.index - b.index
      if (a.at === null) return 1
      if (b.at === null) return -1
      return b.at - a.at
    })
  return ordered.slice(0, 3).map((entry) => entry.action)
}

interface MemberDraft {
  session: string
  id: string
  role?: string
  specialist?: string
  name?: string
  goal?: string
  version?: string
  active?: boolean
  state?: string
  activity?: string
  toolActive?: boolean
  elapsedSeconds?: number
  cumulativeSeconds?: number
  latestModel?: LatestModel
  usage?: UsageSummary
  actions?: ReplayMemberAction[]
  conversation?: ReplayConversationMessage[]
}

interface GroupDraft {
  session: string
  run?: RunFacts
  members: Map<string, MemberDraft>
  order: string[]
}

function ensureMember(group: GroupDraft, id: string): MemberDraft {
  let member = group.members.get(id)
  if (!member) {
    member = { session: group.session, id }
    group.members.set(id, member)
    group.order.push(id)
  }
  return member
}

function snapshotSourceStillProves(
  member: MemberDraft,
  snapshot: TeamSnapshotView | undefined,
  activeSession: string | undefined,
  staleSnapshot: boolean,
  model: LatestModel,
): boolean {
  if (model.source !== MODEL_SOURCE_SNAPSHOT) return true
  if (!activeSession || member.session !== activeSession) return false
  if (staleSnapshot) return false
  if (model.session !== undefined && model.session !== activeSession) return false
  if (!snapshot) return true
  if (snapshot.session !== undefined && snapshot.session !== '' && snapshot.session !== activeSession) return false
  const observed = snapshot.members.find((m) => m.id === member.id)
  if (!observed) return false
  if (observed.state === 'idle' || observed.state === 'stopped' || observed.state === 'queued') return false
  if (!observed.model || observed.model !== model.model) return false
  return true
}

function finalizeMember(member: MemberDraft): TeamMemberSummary {
  const out: TeamMemberSummary = { session: member.session, id: member.id }
  if (member.role !== undefined) out.role = member.role
  if (member.specialist !== undefined) out.specialist = member.specialist
  if (member.name !== undefined) out.name = member.name
  if (member.goal !== undefined) out.goal = member.goal
  if (member.version !== undefined) out.version = member.version
  if (member.active !== undefined) out.active = member.active
  if (member.state !== undefined) out.state = member.state
  if (member.activity !== undefined) out.activity = member.activity
  if (member.toolActive !== undefined) out.toolActive = member.toolActive
  if (member.elapsedSeconds !== undefined) out.elapsedSeconds = member.elapsedSeconds
  if (member.cumulativeSeconds !== undefined) out.cumulativeSeconds = member.cumulativeSeconds
  if (member.latestModel !== undefined) out.latestModel = member.latestModel
  if (member.usage !== undefined) out.usage = member.usage
  if (member.actions !== undefined) out.actions = member.actions
  if (member.conversation !== undefined) out.conversation = member.conversation
  return out
}

export interface BuildTeamDetailArgs {
  project: string
  issue: string
  item?: Item
  report: ReplayReport
  runner?: TeamRunnerRef
  runnerNotice?: TeamNotice
}

/** Merge one verified collaboration/runtime report into TeamDetailData. */
export function buildTeamDetailData({
  project,
  issue,
  item,
  report,
  runner,
  runnerNotice,
}: BuildTeamDetailArgs): TeamDetailData {
  const request = collaborationRequestPath(project, issue)
  const notices: TeamNotice[] = []
  const addNotice = (notice: TeamNotice) => {
    const clean: TeamNotice = {
      ...notice,
      message: boundedText(notice.message.replace(/\s+/g, ' ').trim()),
    }
    if (
      notices.some(
        (n) =>
          n.section === clean.section &&
          n.message === clean.message &&
          n.request === clean.request,
      )
    ) {
      return
    }
    notices.push(clean)
  }
  for (const note of report.notes) {
    addNotice({ section: sectionForNote(note), message: note, request })
  }
  if (runnerNotice) addNotice(runnerNotice)

  // The Item only contributes when it belongs to this exact (project, issue):
  // a stale same-number Item from another project is never folded in.
  const scopedItem = item && item.project === project && item.issue?.id === issue ? item : undefined
  const itemFacts = readItemFacts(scopedItem)
  if (scopedItem) {
    if (scopedItem.first_start != null && !itemFacts.firstStart) {
      addNotice({ section: 'runtime', message: '工单首次开始字段异常，已忽略。', request })
    }
    if (scopedItem.start_missing != null && !itemFacts.startMissing && !itemFacts.firstStart) {
      addNotice({ section: 'runtime', message: '工单开始缺失原因字段异常，已忽略。', request })
    }
    if (scopedItem.usage != null && !itemFacts.usage) {
      addNotice({ section: 'usage', message: '工单用量摘要字段异常，已忽略。', request })
    } else if (scopedItem.usage != null) {
      const parsed = parseUsageSummary(scopedItem.usage)
      if (parsed.gapsDropped) {
        addNotice({ section: 'usage', message: '工单部分用量缺口字段异常，已跳过。', request })
      }
    }
  }

  const runtime: RuntimeReport | undefined = report.runtime
  const activeSession = report.active_session
  const firstStart = runtime?.first_start ?? itemFacts.firstStart
  const startMissing = firstStart
    ? undefined
    : runtime?.start_missing ?? itemFacts.startMissing

  // Live snapshot is usable only when bound to the current run. A snapshot
  // for another session or without any active-run proof is stale/unknown and
  // contributes neither live state nor a current model.
  let snapshot: TeamSnapshotView | undefined
  let staleSnapshot = false
  if (report.snapshot) {
    if (!activeSession) {
      staleSnapshot = true
      addNotice({
        section: 'snapshot',
        message: '运行快照缺少当前运行标记，已忽略，未据此判断成员状态或当前模型。',
        request,
      })
    } else if (
      report.snapshot.session !== undefined &&
      report.snapshot.session !== '' &&
      report.snapshot.session !== activeSession
    ) {
      staleSnapshot = true
      addNotice({
        section: 'snapshot',
        message: '运行快照属于其他运行，已忽略，未据此判断成员状态或当前模型。',
        request,
      })
    } else {
      snapshot = report.snapshot
    }
  }
  // Degraded live facts: only when the valid snapshot is unavailable and no
  // stale snapshot contradicts it. Progress carries no session, so it binds
  // only to members of the proven active session group.
  const progressMembers =
    activeSession && !staleSnapshot && !snapshot ? report.progress?.members : undefined

  // Normalize the issue usage report and keep only details/rows belonging
  // to this exact project+issue when they carry scope metadata.
  let runtimeUsage: ReturnType<typeof normalizeUsageReport> = null
  if (runtime?.usage) {
    runtimeUsage = normalizeUsageReport(runtime.usage)
    if (!runtimeUsage) {
      addNotice({ section: 'usage', message: '运行用量数据异常，已跳过。', request })
    }
  }
  let usageDetails: UsageDetailView[] | undefined
  let usage: UsageSummary | undefined = itemFacts.usage
  const usageGaps: LogGapView[] | undefined = runtimeUsage?.gaps
  if (runtimeUsage) {
    const rows = runtimeUsage.rows.filter((row) => matchesScope(row.project, row.issue, project, issue))
    const details = runtimeUsage.details.filter((d) => matchesScope(d.project, d.issue, project, issue))
    const droppedRows = runtimeUsage.rows.length - rows.length
    const droppedDetails = runtimeUsage.details.length - details.length
    if (droppedRows > 0 || droppedDetails > 0) {
      addNotice({
        section: 'usage',
        message: `已忽略 ${droppedRows + droppedDetails} 条不属于当前项目/工单的用量明细。`,
        request,
      })
    }
    usageDetails = details
    if (!usage && !(droppedRows > 0 && rows.length === 0)) {
      usage = summarizeUsageRows(rows, usageGaps)
    }
  }

  // Groups: the current run first, then recorded earlier runs, then any
  // remaining member-only session. Members never merge across sessions.
  const groups = new Map<string, GroupDraft>()
  const groupOrder: string[] = []
  const ensureGroup = (session: string): GroupDraft => {
    let group = groups.get(session)
    if (!group) {
      group = { session, members: new Map(), order: [] }
      groups.set(session, group)
      groupOrder.push(session)
    }
    return group
  }
  if (activeSession) ensureGroup(activeSession)
  for (const run of runtime?.runs ?? []) {
    const group = ensureGroup(run.session ?? '')
    if (!group.run) group.run = run
  }
  for (const member of report.members) ensureGroup(member.session ?? '')
  for (const member of runtime?.members ?? []) ensureGroup(member.session ?? '')
  if (snapshot && activeSession) ensureGroup(activeSession)

  for (const member of report.members) {
    const group = ensureGroup(member.session ?? '')
    const draft = ensureMember(group, member.id)
    if (draft.role === undefined && member.role !== undefined) draft.role = member.role
    if (draft.specialist === undefined && member.specialist !== undefined) draft.specialist = member.specialist
    if (draft.name === undefined && member.name !== undefined) draft.name = member.name
    if (draft.version === undefined && member.version !== undefined) draft.version = member.version
    if (member.active !== undefined) draft.active = member.active
    const latest = member.rounds?.reduce((a, b) => b.round > a.round ? b : a, member.rounds[0])
    if (latest?.task?.trim()) draft.goal = latest.task.trim()
    const actions = recentActions(member.actions)
    if (actions) draft.actions = actions
    if (member.conversation?.length) draft.conversation = [...member.conversation]
  }

  for (const member of runtime?.members ?? []) {
    const group = ensureGroup(member.session ?? '')
    const draft = ensureMember(group, member.id)
    if (draft.role === undefined && member.role !== undefined) draft.role = member.role
    if (member.seconds !== undefined) draft.cumulativeSeconds = member.seconds
    if (member.usage !== undefined) draft.usage = member.usage
    if (member.latest_model !== undefined) draft.latestModel = member.latest_model
  }

  if (snapshot && activeSession) {
    const group = ensureGroup(activeSession)
    for (const observed of snapshot.members) {
      const draft = ensureMember(group, observed.id)
      if (draft.role === undefined && observed.role) draft.role = observed.role
      if (observed.state) draft.state = observed.state
      if (observed.activity) draft.activity = observed.activity
      draft.toolActive = observed.tool_active
      draft.elapsedSeconds = observed.elapsed_seconds
    }
  }

  if (progressMembers && activeSession) {
    const group = groups.get(activeSession)
    if (group) {
      const byId = new Map(progressMembers.map((member) => [member.id, member]))
      for (const draft of group.members.values()) {
        const progress = byId.get(draft.id)
        if (!progress) continue
        if (draft.role === undefined && progress.role) draft.role = progress.role
        if (draft.state === undefined && progress.state) draft.state = progress.state
        if (draft.activity === undefined && progress.activity) draft.activity = progress.activity
        if (draft.elapsedSeconds === undefined && progress.elapsed_seconds !== undefined) {
          draft.elapsedSeconds = progress.elapsed_seconds
        }
      }
    }
  }

  let staleModels = 0
  for (const group of groups.values()) {
    for (const draft of group.members.values()) {
      if (!draft.latestModel) continue
      if (
        !snapshotSourceStillProves(
          draft,
          snapshot,
          activeSession,
          staleSnapshot,
          draft.latestModel,
        )
      ) {
        draft.latestModel = undefined
        staleModels++
      }
    }
  }
  if (staleModels > 0 && !staleSnapshot) {
    addNotice({
      section: 'snapshot',
      message: '部分成员的当前模型与快照证据不一致，已忽略其当前模型声明。',
      request,
    })
  }

  const finalGroups: TeamRunGroup[] = groupOrder.map((session) => {
    const group = groups.get(session) as GroupDraft
    const members = group.order.map((id) =>
      finalizeMember(group.members.get(id) as MemberDraft),
    )
    return {
      session,
      current: session !== '' && session === activeSession,
      ...(group.run ? { run: group.run } : {}),
      members,
    }
  })

  const data: TeamDetailData = { project, issue, groups: finalGroups }
  if (runner) data.runner = runner
  if (firstStart) data.firstStart = firstStart
  if (startMissing) data.startMissing = startMissing
  if (itemFacts.runSeconds !== undefined) data.runSeconds = itemFacts.runSeconds
  if (itemFacts.runStartedAt !== undefined) data.runStartedAt = itemFacts.runStartedAt
  if (itemFacts.runUntil !== undefined) data.runUntil = itemFacts.runUntil
  if (runtime?.run_history_incomplete) data.runHistoryIncomplete = true
  if (usage) data.usage = usage
  if (usageDetails !== undefined) data.usageDetails = usageDetails
  if (runtime?.gaps) data.gaps = runtime.gaps
  if (report.archive_incomplete === true) data.archiveIncomplete = true
  if (report.unattributed !== undefined && report.unattributed > 0) {
    data.unattributed = report.unattributed
  }
  if (activeSession) data.activeSession = activeSession
  if (snapshot) data.snapshot = snapshot
  if (notices.length) data.notices = notices
  return data
}
