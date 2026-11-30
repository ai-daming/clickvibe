import React from 'react'
import type { DaemonIntakeSummary, DaemonTask } from '../daemon-client.ts'
import { LANE_LABELS, LANE_ORDER, classifyLane, type BoardLane, type BoardTasks } from '../board.ts'
import { openExistingDshSession } from '../dsh-bridge.ts'
import { IssueTreeView } from './issue-tree-view.tsx'
import { SafeExternalLink, githubIssueUrl, isHttpUrl } from './task-links.tsx'

function issueLabel(task: DaemonTask): string | null {
  if (!task.issue) return null
  return `${task.issue.owner}/${task.issue.repo}#${task.issue.number}`
}

function statusPillClass(status: string): string {
  if (status === 'running' || status === 'spec' || status === 'review') return 'cv-pill cv-pill-business'
  if (classifyLane(status) === 'attention') return 'cv-pill cv-pill-warn'
  if (status === 'failed' || status === 'cancelled') return 'cv-pill cv-pill-error'
  if (classifyLane(status) === 'merged') return 'cv-pill cv-pill-success'
  return 'cv-pill cv-pill-muted'
}

function laneHeadClass(lane: BoardLane): string {
  if (lane === 'attention') return 'cv-lane-head cv-lane-head-attention'
  if (lane === 'running') return 'cv-lane-head cv-lane-head-running'
  if (lane === 'merged') return 'cv-lane-head cv-lane-head-merged'
  if (lane === 'terminal') return 'cv-lane-head cv-lane-head-terminal'
  return 'cv-lane-head'
}

function prUrl(task: DaemonTask): string | null {
  if (!task.pr) return null
  return isHttpUrl(task.pr.url) ? task.pr.url : `https://github.com/${task.repo}/pull/${task.pr.number}`
}

function TaskCard(props: { task: DaemonTask; stale: boolean; reason?: string; onOpen: (task: DaemonTask) => void }) {
  const { task, stale, reason, onOpen } = props
  const label = issueLabel(task)
  const title = task.issue?.title ?? label ?? task.global_task_id
  const meta: string[] = [task.repo]
  if (label && title !== label) meta.push(label)
  if (task.revision !== undefined) meta.push(`rev ${task.revision}`)
  if (task.updated_at) meta.push(task.updated_at.slice(0, 16).replace('T', ' '))
  const wave = task.wave_progress
  const waveText = wave ? `wave ${wave.wave} · turn ${wave.turn}` : null
  const exactReason = task.question?.question ?? (task.block_reason || undefined)
  const [sessionError, setSessionError] = React.useState<string | null>(null)
  const issue = task.issue ?? null
  const pr = prUrl(task)
  const body = (
    <>
      <div className="cv-task-head">
        <span className="cv-task-title">{title}</span>
        <span className={statusPillClass(task.status)}>{task.status}</span>
      </div>
      <div className="cv-wish-meta">
        {meta.slice(0, 3).map((m) => (
          <span key={m}>{m}</span>
        ))}
      </div>
      {/* Exact reason wins over generic wording, incl. block_reason. */}
      {exactReason ? (
        <div className="cv-hint">{exactReason}</div>
      ) : reason ? (
        <div className="cv-hint">{reason}</div>
      ) : null}
      {waveText ? <div className="cv-hint cv-mono">{waveText}</div> : null}
      {stale ? <div className="cv-hint">节点离线：数据为最后在线快照（只读）。</div> : null}
      {sessionError ? <div className="cv-hint">{sessionError}</div> : null}
    </>
  )
  // Compact direct links as siblings of the process button inside one card
  // wrapper — no nested interactive elements; links never mutate backend.
  const links =
    task.dsh_session_id || issue || pr ? (
      <div className="cv-card-links">
        {task.dsh_session_id ? (
          <button
            type="button"
            className="cv-card-link-btn"
            aria-label={`打开原 DSH 会话：${title}`}
            onClick={() => {
              void openExistingDshSession(task.dsh_session_id as string).then((res) => {
                if (!res.ok) setSessionError(res.error ?? null)
              })
            }}
          >
            DSH 会话
          </button>
        ) : null}
        {issue ? <SafeExternalLink href={githubIssueUrl(issue)}>Issue #{issue.number}</SafeExternalLink> : null}
        {pr && task.pr ? <SafeExternalLink href={pr}>PR #{task.pr.number}</SafeExternalLink> : null}
      </div>
    ) : null
  return (
    <div className="cv-task-item cv-task-card" data-stale={stale ? 'true' : undefined}>
      <button type="button" className="cv-card-process-btn" onClick={() => onOpen(task)}>
        {body}
      </button>
      {links}
    </div>
  )
}

function LaneSection(props: {
  lane: BoardLane
  tasks: DaemonTask[]
  staleIds: Set<string>
  reasons: Map<string, string>
  onOpen: (task: DaemonTask) => void
}) {
  const { lane, tasks, staleIds, reasons, onOpen } = props
  return (
    <section className={lane === 'terminal' ? 'cv-lane cv-lane-terminal' : 'cv-lane'} aria-label={LANE_LABELS[lane]}>
      <div className={laneHeadClass(lane)}>
        <span>{LANE_LABELS[lane]}</span>
        <span>{tasks.length}</span>
      </div>
      <div className="cv-group-list">
        {tasks.length === 0 ? (
          <div className="cv-hint">—</div>
        ) : (
          tasks.map((task) => (
            <TaskCard
              key={task.global_task_id}
              task={task}
              stale={staleIds.has(task.global_task_id)}
              reason={reasons.get(task.global_task_id)}
              onOpen={onOpen}
            />
          ))
        )}
      </div>
    </section>
  )
}

function IntakeCard(props: { intake: DaemonIntakeSummary & { node_id: string } }) {
  const { intake } = props
  const [sessionError, setSessionError] = React.useState<string | null>(null)
  const body = (
    <>
      <div className="cv-task-head">
        <span className="cv-task-title">收集会话 {intake.id}</span>
        <span className="cv-pill cv-pill-warn">待收集</span>
      </div>
      <div className="cv-wish-meta">
        <span>{intake.repo}</span>
        {intake.channel ? <span>{intake.channel}</span> : null}
        {intake.message_count !== undefined ? <span>{intake.message_count} 条消息</span> : null}
        <span>{intake.created_at.slice(0, 16).replace('T', ' ')}</span>
      </div>
      {sessionError ? <div className="cv-hint">{sessionError}</div> : null}
    </>
  )
  if (!intake.dsh_session_id) return <div className="cv-task-item">{body}</div>
  return (
    <button
      type="button"
      className="cv-task-item cv-task-card"
      onClick={() => {
        void openExistingDshSession(intake.dsh_session_id as string).then((res) => {
          if (!res.ok) setSessionError(res.error ?? null)
        })
      }}
    >
      {body}
    </button>
  )
}

export interface BoardAttentionItemView {
  globalTaskId: string
  level: string
  reason: string
}

/**
 * The four explicit lanes; terminal/unrecognized statuses are disclosed as a
 * separate group ONLY when non-empty and never count as Merged. Collecting
 * intakes render INSIDE the Attention lane; the Attention header count equals
 * the sidebar badge (tasks + intakes, same store source, no double count).
 */
export function BoardView(props: {
  board: BoardTasks
  tasks: DaemonTask[]
  attention: BoardAttentionItemView[]
  intakes: Array<DaemonIntakeSummary & { node_id: string }>
  attentionTotal: number
  staleIds: Set<string>
  onOpenTask: (task: DaemonTask) => void
}) {
  const { board, tasks, attention, intakes, attentionTotal, staleIds, onOpenTask } = props
  const [mode, setMode] = React.useState<'flat' | 'tree'>('flat')
  if (mode === 'tree') {
    return (
      <div className="cv-board">
        <div className="cv-group-head">
          <span>看板视图</span>
          <span className="cv-header-actions">
            <button type="button" className="cv-icon-btn" onClick={() => setMode('flat')}>
              扁平看板
            </button>
            <span className="cv-pill cv-pill-review">树形</span>
          </span>
        </div>
        <IssueTreeView tasks={tasks} staleIds={staleIds} onOpenTask={onOpenTask} />
      </div>
    )
  }
  const reasons = new Map(attention.map((a) => [a.globalTaskId, a.reason]))
  const attentionIds = new Set(attention.map((a) => a.globalTaskId))
  // Attention lane renders exactly the shared-source entries (status fallback
  // + server attention for visible ids), regardless of generic status class.
  const attentionTasks = tasks.filter((t) => attentionIds.has(t.global_task_id))
  const intakeCount = intakes.length
  return (
    <div className="cv-board">
      <div className="cv-group-head">
        <span>看板视图</span>
        <span className="cv-header-actions">
          <span className="cv-pill cv-pill-review">扁平</span>
          <button type="button" className="cv-icon-btn" onClick={() => setMode('tree')}>
            父子树
          </button>
        </span>
      </div>
      <section className="cv-lane" aria-label={LANE_LABELS.attention}>
        <div className={laneHeadClass('attention')}>
          <span>{LANE_LABELS.attention}</span>
          <span aria-label={`共 ${attentionTotal} 项需要我`}>{attentionTotal}</span>
        </div>
        <div className="cv-group-list">
          {attentionTasks.length === 0 && intakeCount === 0 ? <div className="cv-hint">—</div> : null}
          {attentionTasks.map((task) => (
            <TaskCard
              key={task.global_task_id}
              task={task}
              stale={staleIds.has(task.global_task_id)}
              reason={reasons.get(task.global_task_id)}
              onOpen={onOpenTask}
            />
          ))}
          {intakes.map((intake) => (
            <IntakeCard key={`${intake.node_id}:${intake.id}`} intake={intake} />
          ))}
        </div>
      </section>
      {LANE_ORDER.filter((lane) => lane !== 'attention').map((lane) => {
        // Tasks already rendered via the shared attention entries are not
        // duplicated in their generic-status lane.
        const tasks = board[lane].filter((t) => !attentionIds.has(t.global_task_id))
        // terminal/unrecognized disclosed only when there are entries.
        if (lane === 'terminal' && tasks.length === 0) return null
        return (
          <LaneSection key={lane} lane={lane} tasks={tasks} staleIds={staleIds} reasons={reasons} onOpen={onOpenTask} />
        )
      })}
    </div>
  )
}
