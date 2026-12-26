import { useEffect, useRef, useState } from 'react'
import { ApiError, apiPost } from '../../api/client'
import { newClientRef } from '../../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../../lib/writeintent'

// #953: one explicit answer to one pending team question, shareable by the
// ticket detail and any other host. The write reuses the existing
// POST /api/actions reply contract: question_id/expected_wait_id identity is
// verified by the Server, so an expired authorization is a definite refusal,
// never a silent republish. The draft survives every failure path; an
// unknown outcome keeps the original request identity so a retry with the
// same text reconciles that request instead of starting a new one.

export interface TodoReplyProps {
  project: string
  issue: string
  // The pending question's identity (Item.question_id / Message.question_id).
  // Empty disables sending: follow-up questions belong to the original
  // conversation, never to a specific todo.
  questionId: string
  // expected_wait_id: the waiting instance identity the host showed
  // (itemWaitId(item)). An empty string is sent explicitly — it expects no
  // current wait identity instead of degrading into no expectation (#876).
  waitId: string
  // The ticket status the answer was composed under; the retry reconciles
  // the original request, not the host's current poll.
  expectedStatus?: string
  disabled?: boolean
  // 409: the Server refused the write (state or wait identity changed).
  // The host refreshes and shows what it can; the draft stays here.
  onConflict?: (message: string) => void
  // A settled send; the host refreshes its own view.
  onSent?: () => void
}

export const followUpHint = '追问会发给需求助手，不会清除该待办；此处只处理对应问题。'

export function TodoReply({ project, issue, questionId, waitId, expectedStatus, disabled, onConflict, onSent }: TodoReplyProps) {
  const [text, setText] = useState('')
  // One send = one identity. Same text is the same reply; edited text is a
  // new intent, and the previous unresolved identity is surfaced before it
  // is replaced.
  const intent = useRef<{ requestId: string; text: string } | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [unknown, setUnknown] = useState(false)

  useEffect(() => {
    // The question moved to another todo (or expired): a kept identity would
    // reconcile against the wrong target. The draft text stays; only the
    // stale identity is dropped.
    intent.current = null
    setError('')
    setUnknown(false)
  }, [project, issue, questionId, waitId])

  async function send() {
    const trimmed = text.trim()
    if (!trimmed || busy || disabled || !questionId.trim()) return
    setError('')
    setBusy(true)
    const sameText = intent.current?.text === trimmed
    const requestId = sameText && intent.current ? intent.current.requestId : newClientRef()
    intent.current = { requestId, text: trimmed }
    try {
      await apiPost('/api/actions', {
        project,
        issue,
        action: 'reply',
        text: trimmed,
        expected_status: expectedStatus ?? '',
        // Always sent: an explicit value is verified, never silently dropped.
        expected_wait_id: waitId,
        request_id: requestId,
      })
      intent.current = null
      setText('')
      setUnknown(false)
      onSent?.()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // A 409 is a definite refusal of this authorization; the identity is
        // dead, but the draft belongs to the user and stays.
        intent.current = null
        setUnknown(false)
        setError(`${conflict}。草稿已保留，请核对工单最新状态后再答复。`)
        onConflict?.(conflict)
      } else if (outcomeUnknown(err)) {
        // The result is unknown: keep the draft and the request identity, ask
        // for a read-only recheck, never auto-republish.
        setUnknown(true)
        setError('答复结果未知。请只读核对工单状态后再重试；重试同一内容会核对原请求，不会重复写入。')
      } else {
        // A definite refusal (auth, permission, bad input…) never reached the
        // pipeline; drop the identity so a retry starts a fresh request.
        intent.current = null
        setUnknown(false)
        setError(err instanceof ApiError && err.message ? `答复失败：${err.message}` : '答复失败，请稍后重试')
      }
    } finally {
      setBusy(false)
    }
  }

  const locked = disabled || !questionId.trim()
  return (
    <div className="space-y-2 rounded-xl border border-line px-3 py-2" data-testid="todo-reply">
      <div className="text-sm font-medium">答复团队问题</div>
      {!questionId.trim() && <div className="text-xs text-muted">{followUpHint}</div>}
      <textarea
        aria-label="答复内容"
        className="min-h-16 w-full rounded-lg border border-line bg-surface px-2 py-1 text-sm"
        placeholder="输入针对该问题的答复"
        value={text}
        disabled={busy}
        onChange={(e) => setText(e.target.value)}
      />
      {error && <div role="alert" className="text-xs text-danger" data-testid="todo-reply-error">{error}</div>}
      <div className="flex items-center gap-2">
        <button
          type="button"
          className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
          disabled={locked || busy || !text.trim()}
          onClick={() => void send()}
        >
          {busy ? '发送中…' : '发送答复'}
        </button>
        {unknown && (
          <button
            type="button"
            className="rounded-lg border border-line px-3 py-1 text-sm"
            onClick={() => onSent?.()}
            data-testid="todo-reply-recheck"
          >
            只读核对工单
          </button>
        )}
      </div>
    </div>
  )
}
