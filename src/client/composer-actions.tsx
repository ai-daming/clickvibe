/**
 * #195 composer-slot actions (conversation.input.left owner props).
 *
 * The slot receives the InputZone owner share ({ session, input }); the
 * component is keyed by the slot session id so late async results never
 * bleed between sessions. Task gating reads the RAW online store snapshot
 * only (streamError makes the raw snapshot untrusted; the durable cache
 * cannot enable task buttons). Every callback captures the exact session
 * id / draft / draftRev at click time and never substitutes the global
 * selected session.
 *
 * Controls: 放行建单 (create+append+promote; hidden once a genuine bound
 * task exists unless a pending retry is known), 重试放行 (pending only,
 * no history re-read), 发送 Steering / 答复 Spec 问题 (explicit canSteer /
 * canReply only). Status is one point-in-time line.
 */

import { useSyncExternalStore, useState } from 'react'
import { conversationAlignment } from './conversation-actions.ts'
import { clearDraftIfUnchanged, resolveSessionFace, resolveSessionRepo } from './conversation-context.ts'
import { collectConfirmedHistory } from './conversation-history.ts'
import { getStoreState, refreshBoardAfterMutation, subscribeStore } from './daemon-store.ts'
import { deriveAuthoritativeBinding, type DerivedBinding } from './session-binding.ts'

/** Structural subset of the InputZone owner share (contract/slots.d.ts). */
export interface ComposerZoneProps {
  session: { sessionId: string }
  input: { draft: string; draftRev: number }
}

interface SlotStatus {
  level: 'busy' | 'info' | 'error'
  text: string
}

function useDaemonStore(): ReturnType<typeof getStoreState> {
  return useSyncExternalStore(subscribeStore, getStoreState, getStoreState)
}

/** Raw online snapshot only: untrusted while the stream is in error. */
function authoritativeBinding(
  store: ReturnType<typeof getStoreState>,
  sessionId: string,
): { binding: DerivedBinding | null; error: string | null } {
  if (store.streamError !== null || store.snapshot === null) return { binding: null, error: null }
  const derived = deriveAuthoritativeBinding(store.snapshot, sessionId)
  return derived.ok ? { binding: derived.binding, error: null } : { binding: null, error: derived.reason }
}

export function ComposerActions(props: { zone: ComposerZoneProps }) {
  const storeState = useDaemonStore()
  const [status, setStatus] = useState<SlotStatus | null>(null)
  const [busy, setBusy] = useState(false)
  const sessionId = props.zone.session.sessionId
  const auth = authoritativeBinding(storeState, sessionId)
  const binding = auth.binding
  const pending = sessionId ? conversationAlignment.pendingBySession(sessionId) : []
  // A frozen pending attempt for this session keeps the phase pending: show
  // Retry even when a placeholder task is visible, and hide Steering/reply
  // until the own Intake is no longer pending.
  const pendingActive = pending.length > 0

  function show(level: SlotStatus['level'], text: string): void {
    setStatus({ level, text })
  }

  const hasTask = Boolean(binding?.task)
  const showPromote = !hasTask && !pendingActive
  const showRetry = pendingActive

  async function promote() {
    if (busy) return
    setBusy(true)
    show('busy', '正在沉淀并放行…')
    try {
      // Exact session from the slot share at click time; repo resolved
      // before any write, no fallback.
      const repo = await resolveSessionRepo(sessionId)
      if (!repo.ok) {
        show('error', `${repo.reason}；无法在未确定仓库前建单`)
        return
      }
      const face = resolveSessionFace(sessionId)
      if (!face.ok) {
        show('error', face.reason)
        return
      }
      const history = await collectConfirmedHistory(face.face, sessionId)
      if (!history.ok) {
        show('error', history.reason)
        return
      }
      const outcome = await conversationAlignment.approveAndPromote(sessionId, repo.repo, history.entries)
      reportPromote(outcome)
    } catch (err) {
      show('error', `放行出现意外错误：${err instanceof Error ? err.message : String(err)}`)
    } finally {
      setBusy(false)
    }
  }

  async function retry() {
    if (busy) return
    setBusy(true)
    show('busy', '正在核对并重试放行…')
    try {
      // Retry does NOT read new history: the frozen title/intake/key is reused.
      const repo = await resolveSessionRepo(sessionId)
      if (!repo.ok) {
        show('error', `${repo.reason}；无法在未确定仓库前重试`)
        return
      }
      const outcome = await conversationAlignment.retryPromote(sessionId, repo.repo)
      reportPromote(outcome)
    } catch (err) {
      show('error', `重试出现意外错误：${err instanceof Error ? err.message : String(err)}`)
    } finally {
      setBusy(false)
    }
  }

  function reportPromote(outcome: Awaited<ReturnType<typeof conversationAlignment.approveAndPromote>>) {
    if (!outcome.ok) {
      show('error', `放行失败：${outcome.reason}`)
      return
    }
    refreshBoardAfterMutation()
    if (outcome.deduped) {
      // In flight, already settled, or an unverified projected binding:
      // nothing new written, nothing cleared. Confirmed enqueued (deduped)
      // is accepted even without a task identity; only reconcile is worded
      // as unverified.
      if (outcome.status !== 'enqueued') {
        show(
          'info',
          outcome.task
            ? `检测到该会话已关联任务 ${outcome.task.global_task_id}（对账中，未验证）；未做任何新写入`
            : '检测到未完成的放行关联（未验证）；未做任何新写入',
        )
        return
      }
      show(
        'info',
        outcome.task
          ? `该会话已绑定任务 ${outcome.task.global_task_id}，未重复建单`
          : '该会话的放行已确认入队（未返回任务标识），未重复建单',
      )
      return
    }
    if (outcome.status === 'reconcile') {
      show(
        'info',
        outcome.task
          ? `放行已提交，结果对账中（任务 ${outcome.task.global_task_id}）；可点击重试放行，不会重复建单`
          : '放行已提交，GitHub 结果对账中；稍后可点击重试放行，不会重复建单',
      )
      return
    }
    // Server replied enqueued: explicitly accepted.
    show('info', `已建单并入队：${outcome.task?.global_task_id ?? '任务确认中'}`)
  }

  async function steer() {
    if (busy) return
    // Click-time draft identity straight from the native slot owner share.
    const capture = { draft: props.zone.input.draft, draftRev: props.zone.input.draftRev }
    const text = capture.draft.trim()
    if (!text) {
      show('error', '请先在输入框输入 Steering 内容，再点击发送')
      return
    }
    setBusy(true)
    show('busy', '正在发送 Steering…')
    try {
      // draftRev separates a deliberate re-send of the same text from the
      // retry of one click event; the same event keeps a stable key.
      const outcome = await conversationAlignment.sendSteering(sessionId, text, capture.draftRev)
      if (!outcome.ok) {
        show('error', `Steering 发送失败，草稿已保留：${outcome.reason}`)
        return
      }
      // In-flight dedupe never consumes the draft.
      if (!outcome.deduped) clearDraftIfUnchanged(sessionId, capture)
      show('info', outcome.deduped ? 'Steering 已在处理中，草稿保留' : 'Steering 已发送到绑定任务')
    } catch (err) {
      show('error', `Steering 出现意外错误，草稿已保留：${err instanceof Error ? err.message : String(err)}`)
    } finally {
      setBusy(false)
    }
  }

  async function reply() {
    if (busy) return
    const questionId = binding?.task?.question?.question_id
    if (!questionId) {
      show('error', '当前没有可见的待答复问题')
      return
    }
    // Click-time draft identity straight from the native slot owner share.
    const capture = { draft: props.zone.input.draft, draftRev: props.zone.input.draftRev }
    const answer = capture.draft.trim()
    if (!answer) {
      show('error', '请先在输入框输入答复，再点击提交')
      return
    }
    setBusy(true)
    show('busy', '正在提交答复…')
    try {
      const outcome = await conversationAlignment.answerSpecQuestion(sessionId, questionId, answer)
      if (!outcome.ok) {
        show('error', `答复失败，草稿已保留：${outcome.reason}`)
        return
      }
      if (!outcome.deduped) clearDraftIfUnchanged(sessionId, capture)
      refreshBoardAfterMutation()
      show('info', outcome.deduped ? '答复已在处理中，草稿保留' : '答复已提交，任务继续执行')
    } catch (err) {
      show('error', `答复出现意外错误，草稿已保留：${err instanceof Error ? err.message : String(err)}`)
    } finally {
      setBusy(false)
    }
  }

  return (
    <>
      {showPromote ? (
        <button type="button" className="cv-composer-trigger" disabled={busy} onClick={() => void promote()}>
          放行建单
        </button>
      ) : null}
      {showRetry ? (
        <button
          type="button"
          className="cv-composer-trigger"
          disabled={busy}
          title={pending[0]?.intakeId}
          onClick={() => void retry()}
        >
          重试放行
        </button>
      ) : null}
      {!pendingActive && hasTask && binding?.task?.canSteer ? (
        <button type="button" className="cv-composer-trigger" disabled={busy} onClick={() => void steer()}>
          发送 Steering
        </button>
      ) : null}
      {!pendingActive && hasTask && binding?.task?.canReply && binding.task.question ? (
        <>
          <span className="cv-composer-trigger" role="status">
            待答复：{binding.task.question.question}
          </span>
          <button type="button" className="cv-composer-trigger" disabled={busy} onClick={() => void reply()}>
            答复 Spec 问题
          </button>
        </>
      ) : null}
      {auth.error ? (
        <span className="cv-composer-trigger" role="status" data-level="error">
          {auth.error}
        </span>
      ) : null}
      {status ? (
        <span className="cv-composer-trigger" role="status" data-level={status.level}>
          {status.text}
        </span>
      ) : null}
    </>
  )
}
