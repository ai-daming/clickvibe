import React from 'react'
import {
  DaemonApiError,
  type DaemonAvailableAction,
  type DaemonTask,
  type DaemonTaskAction,
  type DaemonTaskDetail,
  apiDaemonTaskAction,
  apiDaemonTaskGet,
  apiDaemonTaskReply,
} from '../daemon-client.ts'
import { taskDuration, type WaveActivity } from '../board.ts'
import { openExistingDshSession } from '../dsh-bridge.ts'
import { TaskSplitEditorMount } from './parent-split-editor.tsx'
import { ActivityRow, TaskLinksSection } from './task-links.tsx'
import { TaskReviewPanel } from './task-review-panel.tsx'

/**
 * Action-specific confirmation wording; only approve_merge writes GitHub,
 * retry_discovery never re-sends on unknown remote outcome.
 */
const ACTION_CONFIRM: Record<DaemonTaskAction, string> = {
  resume: '恢复执行该任务（节点本地恢复）',
  resolve_unmerged: '确认 PR 实际未合并，保留工作区并恢复 Spec 继续',
  approve_merge: '一键审批合并（将写入 GitHub，仅在服务端验证合并后才推进到 merged）',
  cancel: '取消任务（仅未启动的排队/Spec 任务可取消；终态不可恢复）',
  retry_discovery: '仅在确认远端没有发生发送后重新排队发现流程；远端结果未知将进入对账（reconcile），绝不重发',
}

/** Documented reconcile fallback (daemon README executable syntax). */
function reconcileFallback(status: string): string | null {
  if (status !== 'reconcile' && status !== 'unknown') return null
  return '在节点上运行 .venv/bin/python -m pipeline --config <配置> --status 定位记录；确认 GitHub 实际状态后再显式放行：--resume-spec TASK / --resume-job JOB（确认原进程已停止且工作区、GitHub 已核对）、--resolve-unmerged JOB（确认实际未合并）、--retry-discovery OWNER/REPO#ISSUE（确认远端无发送）'
}

const OFFLINE_NOTICE = '节点离线：操作已停用；以下为最后在线快照（只读），节点恢复后自动刷新。'

function idKey(gid: string, kind: string, salt: string): string {
  return `cv194-${gid.replace(/[^\w.-]/g, '_')}-${kind}-${salt.replace(/[^\w.-]/g, '_')}`.slice(0, 128)
}

interface ActionConfirmState {
  action: DaemonTaskAction
  /** Snapshot revision captured when the confirmation was opened. */
  atRevision: number | undefined
  busy: boolean
  error: string | null
}

function timelineRows(
  task: DaemonTaskDetail,
): Array<{ key: string; phase: string; event: string; ts: string; detail?: string }> {
  return (task.timeline ?? []).map((entry, i) => ({
    key: `${entry.phase}:${entry.event}:${entry.ts}:${i}`,
    phase: entry.phase,
    event: entry.event,
    ts: entry.ts,
    detail: entry.detail,
  }))
}

/**
 * Process view for one selected global task id. The fresh task is derived
 * from the store after each authoritative snapshot; task_get is only fetched
 * while the node is online and the task is present in the latest online
 * snapshot, keyed by identity + repo + expected revision, rejecting outdated
 * responses. Offline keeps the last accepted detail read-only.
 */
export function TaskProcessView(props: {
  selectedTaskId: string
  freshTask: DaemonTask | undefined
  stale: boolean
  /** Task present in the latest snapshot from a healthy node. */
  online: boolean
  wave: Map<string, WaveActivity[]>
  onBack: () => void
  onAccepted: () => void
}) {
  const { freshTask, stale } = props
  const offline = !freshTask || stale || !props.online
  const [identity] = React.useState(() => ({ gid: props.selectedTaskId, repo: freshTask?.repo ?? '' }))
  const [detail, setDetail] = React.useState<DaemonTaskDetail | null>(null)
  const [loadError, setLoadError] = React.useState<string | null>(null)
  const [notice, setNotice] = React.useState<string | null>(null)
  const [replyOpen, setReplyOpen] = React.useState(false)
  const [replyText, setReplyText] = React.useState('')
  const [replyBusy, setReplyBusy] = React.useState(false)
  const [replyError, setReplyError] = React.useState<string | null>(null)
  const [confirm, setConfirm] = React.useState<ActionConfirmState | null>(null)
  const [sessionError, setSessionError] = React.useState<string | null>(null)
  const loadGenRef = React.useRef(0)
  const fetchKeyRef = React.useRef<string | null>(null)

  // Expected revision from the authoritative store task (observation revision).
  const expectedRevision = freshTask?.revision
  const fetchKey = freshTask && !offline ? `${identity.gid}|${freshTask.repo}|${expectedRevision ?? ''}` : null

  const refreshDetail = React.useCallback((key: string) => {
    const gen = ++loadGenRef.current
    fetchKeyRef.current = key
    setLoadError(null)
    // A failed refresh must not leave a stale detail rendered as current.
    setDetail(null)
    const [gid, repo, rev] = key.split('|')
    apiDaemonTaskGet({
      global_task_id: gid,
      node_id: gid.slice(0, gid.indexOf(':')),
      local_id: gid.slice(gid.indexOf(':') + 1),
      repo,
    })
      .then((next) => {
        if (gen !== loadGenRef.current) return // superseded mid-flight
        // Verify identity: global id exact, repo case-insensitive, numeric
        // revision not older than the authoritative snapshot revision.
        const currentRev = fetchKeyRef.current?.split('|')[2]
        if (next.global_task_id !== gid) return
        if (typeof next.repo !== 'string' || next.repo.toLowerCase() !== repo.toLowerCase()) return
        if (typeof next.revision !== 'number' || !Number.isFinite(next.revision)) return
        if (currentRev !== '' && next.revision < Number(currentRev)) return
        setDetail(next)
      })
      .catch((err) => {
        if (gen !== loadGenRef.current) return
        setLoadError(err instanceof DaemonApiError ? err.message : String(err))
      })
  }, [])

  React.useEffect(() => {
    if (fetchKey === null) return
    if (fetchKeyRef.current === fetchKey && detail !== null) return
    refreshDetail(fetchKey)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fetchKey, refreshDetail])

  // Offline: invalidate in-flight requests and reset the fetch key so a
  // reconnect always gets a fresh detail; the retained one stays read-only.
  React.useEffect(() => {
    if (offline) {
      loadGenRef.current += 1
      fetchKeyRef.current = null
    }
  }, [offline])

  React.useEffect(() => {
    return () => {
      loadGenRef.current += 1
    }
  }, [identity.gid])

  // A snapshot moving the expected revision invalidates any open confirmation.
  React.useEffect(() => {
    setConfirm((prev) => (prev && prev.busy ? prev : null))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [expectedRevision])

  const detailFresh =
    detail !== null &&
    (expectedRevision === undefined || detail.revision === undefined || detail.revision >= expectedRevision)
  const effective: DaemonTaskDetail = detailFresh ? (detail as DaemonTaskDetail) : (freshTask ?? ({} as DaemonTask))
  // Recent authoritative action list from the snapshot; click-time gating
  // uses it, the fresh detail's server list, and the confirmation revision.
  const authoritativeActions = freshTask?.available_actions ?? []
  const actions = offline ? [] : detailFresh ? (detail?.available_actions ?? []) : authoritativeActions
  // #189 adds retry_discovery only in the full detail read, so after a valid
  // read the detail's own list is authoritative.
  const actionable = (action: DaemonAvailableAction): boolean =>
    !offline && !loadError && detailFresh && actions.includes(action)
  const waveList = props.wave.get(identity.gid) ?? []
  const duration = detailFresh && detail ? taskDuration(detail) : freshTask ? taskDuration(freshTask) : null
  const question = detailFresh ? (detail?.question ?? null) : null
  const specRevision = detailFresh ? detail?.spec?.revision : undefined
  const currentStatus = freshTask?.status ?? effective.status

  const runAction = (action: DaemonTaskAction) => {
    if (!confirm || confirm.busy || confirm.action !== action) return
    if (!actionable(action)) return
    // Refuse if the snapshot revision moved while the confirmation was open.
    if (confirm.atRevision !== expectedRevision) {
      setConfirm(null)
      setNotice('任务修订号已变化，原确认已失效，请重新确认后再执行。')
      return
    }
    setConfirm({ ...confirm, busy: true, error: null })
    apiDaemonTaskAction(effective, action, {
      idempotencyKey: idKey(identity.gid, action, String(expectedRevision ?? 0)),
    })
      .then((result) => {
        setConfirm(null)
        if (result.reconcile) {
          setNotice(
            `${action} 已受理（reconcile）：结果待对账验证，不视为已合并；终态经 task.updated 送达。${
              reconcileFallback(currentStatus) ? ` ${reconcileFallback(currentStatus)}` : ''
            }`,
          )
        } else {
          setNotice(`${action} 节点已受理，正在刷新看板…`)
        }
        props.onAccepted()
      })
      .catch((err) => {
        const message = err instanceof DaemonApiError ? `${err.code}: ${err.message}` : String(err)
        const fallback =
          err instanceof DaemonApiError && err.code === 'action_unavailable' ? reconcileFallback(currentStatus) : null
        setConfirm((previous) =>
          previous?.action === action && previous.atRevision === confirm.atRevision
            ? { ...previous, busy: false, error: fallback ? `${message} — ${fallback}` : message }
            : previous,
        )
      })
  }

  const submitReply = () => {
    if (offline || !question || !replyText.trim() || replyBusy) return
    if (!actionable('reply')) return
    setReplyBusy(true)
    setReplyError(null)
    apiDaemonTaskReply(
      effective,
      { question_id: question.question_id, answer: replyText.trim(), specRevision },
      { idempotencyKey: idKey(identity.gid, 'reply', question.question_id) },
    )
      .then((result) => {
        setReplyBusy(false)
        setReplyOpen(false)
        setReplyText('')
        setNotice(result.reconcile ? '答复已受理（reconcile），待对账验证。' : '答复节点已受理，正在刷新看板…')
        props.onAccepted()
      })
      .catch((err) => {
        setReplyBusy(false)
        setReplyError(err instanceof DaemonApiError ? `${err.code}: ${err.message}` : String(err))
      })
  }

  const sessionId = detailFresh ? detail?.dsh_session_id : freshTask?.dsh_session_id

  const confirmBlock =
    confirm !== null ? (
      <div
        className="cv-banner cv-banner-error"
        role="alertdialog"
        aria-label={`确认${ACTION_CONFIRM[confirm.action]}`}
      >
        <span>
          {ACTION_CONFIRM[confirm.action]}？提交时以当前 revision {expectedRevision ?? '未知'} 为准。
        </span>
        <div className="cv-header-actions">
          <button
            type="button"
            className="cv-icon-btn"
            disabled={confirm.busy}
            onClick={() => runAction(confirm.action)}
          >
            {confirm.busy ? '提交中…' : '确认执行'}
          </button>
          <button type="button" className="cv-icon-btn" disabled={confirm.busy} onClick={() => setConfirm(null)}>
            取消
          </button>
        </div>
        {confirm.error ? <span className="cv-hint">{confirm.error}</span> : null}
      </div>
    ) : null

  return (
    <div className="cv-process" aria-label={`任务过程 ${identity.gid}`}>
      <header className="cv-header">
        <div className="cv-header-left">
          <button type="button" className="cv-icon-btn" onClick={props.onBack} aria-label="返回看板">
            ←
          </button>
          <span className="cv-task-title cv-mono">{identity.gid}</span>
          <span className="cv-pill cv-pill-muted">{freshTask?.status ?? '未知状态'}</span>
          {expectedRevision !== undefined ? (
            <span className="cv-pill cv-pill-review">rev {expectedRevision}</span>
          ) : null}
          {stale ? <span className="cv-pill cv-pill-warn">离线快照</span> : null}
        </div>
      </header>

      {confirmBlock}
      {notice ? (
        <div className="cv-banner cv-banner-info" role="status">
          <span>{notice}</span>
          <button type="button" className="cv-icon-btn" onClick={() => setNotice(null)}>
            ✕
          </button>
        </div>
      ) : null}
      {stale ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>{OFFLINE_NOTICE}</span>
        </div>
      ) : null}
      {!freshTask && !stale ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>该任务已不在最新在线快照中，可能已被移除或完成归档。</span>
        </div>
      ) : null}
      {loadError && !stale ? (
        <div className="cv-banner cv-banner-error" role="alert">
          <span>读取任务详情失败：{loadError}</span>
          {fetchKey ? (
            <button type="button" className="cv-icon-btn" onClick={() => refreshDetail(fetchKey)}>
              重试
            </button>
          ) : null}
        </div>
      ) : null}

      <div className="cv-body">
        {effective.wait ? (
          <div className="cv-task-item">
            <div className="cv-wish-meta">
              <span className="cv-pill cv-pill-warn">等待中：{effective.wait.reason}</span>
              <span>自 {effective.wait.since.slice(0, 16).replace('T', ' ')}</span>
            </div>
          </div>
        ) : null}
        {effective.block_reason ? <div className="cv-hint">阻塞原因：{effective.block_reason}</div> : null}
        {effective.dependency && effective.dependency.depends_on.length > 0 ? (
          <div className="cv-hint">
            等依赖：
            {effective.dependency.depends_on.map((d) => (
              <span key={d} className="cv-mono">
                {d}{' '}
              </span>
            ))}
          </div>
        ) : null}
        {effective.spec ? (
          <div className="cv-wish-meta">
            <span>
              Spec rev {effective.spec.revision}
              {effective.spec.diff_ref ? ` · ${effective.spec.diff_ref}` : ''}
            </span>
          </div>
        ) : null}
        {duration ? <div className="cv-hint">耗时（可推导）：{duration}</div> : null}

        <section aria-label="会话与链接">
          <div className="cv-group-head">
            <span>会话与链接</span>
          </div>
          {sessionId ? (
            <button
              type="button"
              className="cv-task-item cv-task-card"
              onClick={() => {
                void openExistingDshSession(sessionId).then((res) => {
                  if (!res.ok) setSessionError(res.error ?? null)
                })
              }}
            >
              打开原 DSH 会话（{sessionId}）
            </button>
          ) : null}
          {sessionError ? <div className="cv-hint">{sessionError}</div> : null}
          <TaskLinksSection task={effective} />
          {/* #199: one-line mount; target is the task's own Issue with its exact session. */}
          <TaskSplitEditorMount
            task={effective}
            offline={offline}
            sessionId={sessionId ?? undefined}
            onRefresh={props.onAccepted}
          />
        </section>

        <TaskReviewPanel task={effective} />

        {question && !offline ? (
          <section aria-label="待答复问题">
            <div className="cv-group-head">
              <span>Spec 问题（awaiting_reply）</span>
            </div>
            <div className="cv-task-item">
              <div className="cv-hint">{question.question}</div>
              {!replyOpen ? (
                <button
                  type="button"
                  className="cv-icon-btn"
                  disabled={!actionable('reply')}
                  onClick={() => setReplyOpen(true)}
                >
                  答复
                </button>
              ) : (
                <div>
                  <label htmlFor="cv-reply-input" className="cv-hint">
                    答复内容
                  </label>
                  <textarea
                    id="cv-reply-input"
                    value={replyText}
                    onChange={(ev) => setReplyText(ev.target.value)}
                    rows={3}
                    className="cv-reply-input"
                  />
                  <div className="cv-header-actions">
                    <button
                      type="button"
                      className="cv-icon-btn"
                      disabled={replyBusy || !replyText.trim()}
                      onClick={submitReply}
                    >
                      {replyBusy ? '提交中…' : '提交答复'}
                    </button>
                    <button
                      type="button"
                      className="cv-icon-btn"
                      disabled={replyBusy}
                      onClick={() => setReplyOpen(false)}
                    >
                      取消
                    </button>
                  </div>
                  {replyError ? <div className="cv-hint">{replyError}</div> : null}
                </div>
              )}
            </div>
          </section>
        ) : null}

        <section aria-label="可视化操作">
          <div className="cv-group-head">
            <span>操作</span>
          </div>
          {stale ? <div className="cv-hint">{OFFLINE_NOTICE}</div> : null}
          {detailFresh && detail === null && !stale ? <div className="cv-hint">正在读取服务端可用动作…</div> : null}
          {!detailFresh && !stale && freshTask ? (
            <div className="cv-hint">
              {reconcileFallback(currentStatus) ? ` ${reconcileFallback(currentStatus)}` : ''}
            </div>
          ) : null}
          <div className="cv-group-list">
            {actions
              .filter((a): a is DaemonTaskAction => a !== 'steer' && a !== 'reply')
              .map((action) => (
                <button
                  key={action}
                  type="button"
                  className="cv-task-item cv-task-card"
                  disabled={!actionable(action) || (confirm !== null && (confirm.busy || confirm.action === action))}
                  onClick={() => setConfirm({ action, atRevision: expectedRevision, busy: false, error: null })}
                >
                  <div className="cv-task-head">
                    <span className="cv-task-title">{ACTION_CONFIRM[action].split('（')[0]}</span>
                    <span className="cv-pill cv-pill-warn">需确认</span>
                  </div>
                </button>
              ))}
          </div>
          {actions.length === 0 && !stale ? (
            <div className="cv-hint">当前状态没有可用动作（以服务端 available_actions 为准）。</div>
          ) : null}
        </section>

        <section aria-label="阶段时间线">
          <div className="cv-group-head">
            <span>时间线</span>
            <span>{timelineRows(effective).length}</span>
          </div>
          <div className="cv-group-list">
            {timelineRows(effective).length === 0 ? (
              <div className="cv-hint">暂无时间线事件。</div>
            ) : (
              timelineRows(effective).map((row) => (
                <div key={row.key} className="cv-task-item">
                  <div className="cv-wish-meta">
                    <span className="cv-pill cv-pill-muted">{row.phase}</span>
                    <span>{row.event}</span>
                    <span>{row.ts.slice(0, 19).replace('T', ' ')}</span>
                  </div>
                  {row.detail ? <div className="cv-hint">{row.detail}</div> : null}
                </div>
              ))
            )}
          </div>
        </section>

        <section aria-label="Wave 实时活动">
          <div className="cv-group-head">
            <span>Wave 活动（Turn / 文件 / 命令 / Token）</span>
            <span>{waveList.length}</span>
          </div>
          <div className="cv-group-list">
            {waveList.length === 0 ? (
              <div className="cv-hint">暂无实时活动（仅运行中的任务会产生 wave 事件）。</div>
            ) : (
              waveList
                .slice(-10)
                .reverse()
                .map((activity, i) => <ActivityRow key={`${activity.ts}:${activity.turn}:${i}`} activity={activity} />)
            )}
          </div>
        </section>
      </div>
    </div>
  )
}
