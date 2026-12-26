import { useMemo, useState } from 'react'
import type { OpsLocateTarget } from '../ops/contracts'
import LogOriginal from '../ops/LogOriginal'
import {
  collaborationRecords,
  messageCounts,
  participantKey,
  type CollaborationRecord,
} from './collaborationRecords'
import type { ReplayMember, ReplayReport } from './contracts'
import { decisionName, roleName } from './format'
import { eventTimeMs } from './logEvents'
import { logTarget } from './locateTargets'
import { describeTimelineEvent } from './timelineDescribe'
import { Badge, LocateBtn, Note } from './ui'
import type { useReplayTimeline } from './useReplayTimeline'

const runLabel = (session?: string) => session || '未标记运行'

function memberLabel(member: ReplayMember) {
  const name = member.name && member.name !== member.id ? `${member.name} · ${member.id}` : member.id
  return member.role ? `${name}（${roleName(member.role)}）` : name
}

function RecordRow({ row, report, onLocate }: {
  row: CollaborationRecord
  report: ReplayReport
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const [open, setOpen] = useState(false)
  const ev = row.event
  const review = ev.kind === 'decision' && ev.review_round
    ? report.review.rounds.find((r) => r.round === ev.review_round && (!r.member || r.member === ev.agent))
    : undefined
  const member = report.members.find((m) => m.session === ev.session && m.id === ev.agent)
  const commits = ev.commits ?? (ev.kind === 'done' && ev.delegation
    ? member?.rounds?.find((r) => r.round === ev.delegation)?.commits
    : undefined)
  const speaker = (id: string, session?: string) => {
    const m = report.members.find((item) => item.session === session && item.id === id)
    return m ? memberLabel(m) : id
  }
  const actor = ev.agent ? speaker(ev.agent, ev.session) : '成员未记录'
  const target = row.parties[1]
  const validTime = eventTimeMs(ev) !== null
  const canLocate = !!ev.id
  const details = ev.kind === 'delivery' ? describeTimelineEvent(ev).details : []

  return (
    <li className="min-w-0 space-y-2 rounded-lg border border-line bg-surface p-3 [overflow-wrap:anywhere]">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
        <Badge>{row.label}</Badge>
        {validTime ? <time dateTime={ev.time} className="text-inkMuted">{ev.time}</time> : <span>时间未记录</span>}
        <span className="text-inkMuted">{runLabel(ev.session)}</span>
      </div>
      <div className="font-medium">
        {actor}
        {ev.kind === 'message'
          ? ev.to === 'all'
            ? ' 发起群发'
            : ` → ${ev.to ? speaker(ev.to, ev.session) : '接收人未记录'}`
          : target && ` → ${speaker(target.id, target.session)}${target.session !== ev.session ? `（${runLabel(target.session)}）` : ''}`}
        {ev.delegation ? ` · 派工第 ${ev.delegation} 轮` : ''}
      </div>
      {row.summary && <p className="whitespace-pre-wrap">{row.summary}</p>}
      {commits?.length ? <p className="text-xs">提交 {commits.join('、')}</p> : null}
      {ev.kind === 'adopt' && ev.candidate && <p className="text-xs">候选 {ev.candidate}</p>}
      {ev.kind === 'artifact' && ev.artifact_status && <p className="text-xs">原件状态 {ev.artifact_status}</p>}
      {review && <p className="text-xs">审查第 {ev.review_round} 轮 · {decisionName(review.decision)}</p>}
      {details.length > 0 && <div className="space-y-0.5 text-xs">{details.map((detail, i) => <p key={i}>{detail}</p>)}</div>}
      {row.missing && <p className="text-xs text-inkMuted">原文未保留或不可读。</p>}
      {!canLocate && <p className="text-xs text-inkMuted">旧记录缺少事件 ID，无法定位原文。</p>}
      <div className="flex flex-wrap gap-2">
        {canLocate && (
          <button
            type="button"
            className="rounded border border-line px-2 py-1 text-xs"
            aria-expanded={open}
            onClick={() => setOpen(!open)}
          >
            {open ? '收起原文' : '展开原文'}
          </button>
        )}
        <LocateBtn
          label="查找相关日志"
          target={logTarget(report.project, report.issue, describeTimelineEvent(ev).locate)}
          onLocate={onLocate}
        />
      </div>
      {open && (
        <LogOriginal event={{
          id: ev.id, time: ev.time, kind: ev.kind, agent: ev.agent, role: ev.role,
          project: report.project, issue: report.issue, text: '',
        }} index={0} />
      )}
    </li>
  )
}

export default function CollabRecords({ report, timeline, onLocate }: {
  report: ReplayReport
  timeline: ReturnType<typeof useReplayTimeline>
  onLocate?: (target: OpsLocateTarget) => void
}) {
  const [selectedRun, setSelectedRun] = useState<string | undefined>()
  const [selectedMember, setSelectedMember] = useState('')
  const { state } = timeline
  const records = useMemo(() => collaborationRecords(report, state.events), [report, state.events])
  const counts = useMemo(() => messageCounts(report.members, records), [report.members, records])
  const runs = new Set([
    ...report.members.map((m) => m.session ?? ''),
    ...records.map(({ event }) => event.session ?? ''),
  ])
  if (report.active_session) runs.add(report.active_session)
  const run = selectedRun !== undefined && runs.has(selectedRun) ? selectedRun : undefined
  const inRun = (session?: string) => run === undefined || run === (session ?? '')
  const recordInRun = ({ event, parties }: CollaborationRecord) =>
    inRun(event.session) || parties.some(({ session }) => inRun(session))
  const names = new Map<string, string>()
  const addMember = (id: string, session?: string, member?: ReplayMember) => {
    if (!inRun(session)) return
    const key = participantKey(id, session)
    if (!names.has(key)) names.set(key, `${member ? memberLabel(member) : id}${run === undefined ? ` · ${runLabel(session)}` : ''}`)
  }
  for (const member of report.members) addMember(member.id, member.session, member)
  for (const row of records) {
    if (!recordInRun(row)) continue
    const { event, parties } = row
    for (const { id, session } of parties) {
      if (id !== 'team' && id !== 'system' && !(id === event.agent && event.role === 'server')) addMember(id, session)
    }
  }
  const member = names.has(selectedMember) ? selectedMember : ''
  const matchesMember = (id: string, session?: string) => !member || member === participantKey(id, session)
  const rows = records.filter((row) =>
    recordInRun(row) && (!member || row.parties.some(({ id, session }) => matchesMember(id, session))),
  )
  const fallback = counts.filter(({ session, from, to }) =>
    inRun(session) && (matchesMember(from, session) || matchesMember(to, session)),
  )
  const loading = state.status === 'loading' || state.olderLoading
  const selectClass = 'min-w-0 w-full truncate rounded-md border border-line bg-surface px-2 py-1.5 text-sm text-ink'

  return (
    <section aria-label="按运行和成员查看协作记录" className="min-w-0 space-y-3 rounded-lg bg-surfaceRaised p-3 sm:p-4">
      <h3 className="text-sm font-semibold">协作记录</h3>
      <div className="grid gap-2 sm:grid-cols-2">
        <label className="min-w-0 space-y-1 text-xs text-inkMuted">
          <span>运行</span>
          <select className={selectClass} value={run === undefined ? 'all' : JSON.stringify(run)} onChange={(e) => {
            setSelectedRun(e.target.value === 'all' ? undefined : JSON.parse(e.target.value))
            setSelectedMember('')
          }}>
            <option value="all">全部运行</option>
            {[...runs].map((session) => (
              <option key={session} value={JSON.stringify(session)}>{runLabel(session)}{session === report.active_session ? '（当前运行）' : ''}</option>
            ))}
          </select>
        </label>
        <label className="min-w-0 space-y-1 text-xs text-inkMuted">
          <span>成员</span>
          <select className={selectClass} value={member} onChange={(e) => setSelectedMember(e.target.value)}>
            <option value="">全部成员</option>
            {[...names].map(([key, name]) => <option key={key} value={key}>{name}</option>)}
          </select>
        </label>
      </div>

      {report.archive_incomplete && <Note tone="warn">旧归档不完整，部分记录或原文可能未保留。</Note>}
      {(state.complete === false || state.dropped > 0 || state.legacy) && (
        <Note tone="warn">
          {state.complete === false && '日志归档不完整。'}
          {state.incomplete?.map((gap, i) => <p key={i} className="[overflow-wrap:anywhere]">{gap.scope} · {gap.reason}</p>)}
          {state.dropped > 0 && `有 ${state.dropped} 条日志格式异常。`}
          {state.legacy && '历史日志接口未提供完整性信息。'}
        </Note>
      )}
      {(state.error || state.olderError) && <Note tone="danger">读取本工单协作日志失败 · {report.project} #{report.issue} · {state.error || state.olderError}</Note>}
      {state.notice && <Note>{state.notice}</Note>}

      {rows.length > 0 && (
        <ol className="space-y-2">
          {rows.map((row) => <RecordRow key={row.key} row={row} report={report} onLocate={onLocate} />)}
        </ol>
      )}
      {fallback.length > 0 && (
        <div className="space-y-1 text-xs text-inkMuted">
          <p>以下方向仅有往来计数，暂无逐条消息。</p>
          {fallback.map(({ session, from, to, count }) => (
            <p key={JSON.stringify([session, from, to])} className="[overflow-wrap:anywhere]">
              {run === undefined && `${runLabel(session)} · `}{from} → {to} · {count} 次
            </p>
          ))}
        </div>
      )}
      {!rows.length && !fallback.length && <p className="text-xs text-inkMuted">当前筛选范围内暂无可显示的协作记录。</p>}
      <div className="flex flex-wrap items-center gap-2 text-xs">
        {state.status !== 'ready' && !loading && (
          <button type="button" className="rounded border border-line px-2 py-1" onClick={timeline.refresh}>
            {state.status === 'idle' ? '加载更多协作记录' : '重试读取协作日志'}
          </button>
        )}
        {state.status === 'ready' && !loading && (
          <button type="button" className="rounded border border-line px-2 py-1" onClick={timeline.refresh}>刷新协作日志</button>
        )}
        {state.nextCursor && !loading && (
          <button type="button" className="rounded border border-line px-2 py-1" onClick={timeline.loadOlder}>加载更早协作记录</button>
        )}
        {loading && (
          <>
            <span role="status">正在读取协作日志…</span>
            <button type="button" className="rounded border border-line px-2 py-1" onClick={timeline.cancel}>取消读取协作日志</button>
          </>
        )}
      </div>
    </section>
  )
}
