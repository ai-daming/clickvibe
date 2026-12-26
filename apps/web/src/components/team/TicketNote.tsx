import { useEffect, useRef, useState } from 'react'
import { ApiError, apiTalk } from '../../api/client'
import type { Attachment } from '../../api/types'
import { newClientRef, validateAttachments } from '../../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../../lib/writeintent'

// #953: one separately edited note to one ticket, shareable by the ticket
// detail and the original conversation (hand-off). The write keeps the
// existing explicit issue-comment contract: POST /api/conversations/talk
// on the issue branch, verified by request_id and the Server's
// expired-authorization (expected_wait_id) check. The write identity is
// exactly (project, issue, request_id, expected_wait_id) — the connector
// rejects conversation_id on the issue branch (assistant input must never
// fall into the public comment path), so conversationId below only names
// the originating conversation and is never sent. Only the materials named
// here are sent — the composer's private draft is never touched. The
// component adds no new server field: hand-off authorization lives in the
// host, which enables the component only after the user explicitly
// authorized it from the original conversation.

export interface TicketNoteProps {
  // The explicit target (protocol.TalkTarget identities). project+issue
  // locate the write; conversationId optionally names the originating
  // conversation for display and is never part of the write identity.
  target: { project: string; issue: string; conversationId?: string }
  // expected_wait_id for the issue-bound write. Omitted keeps the legacy
  // nil behaviour (no expectation); a present value — including '' — is
  // always sent and verified by the Server.
  waitId?: string
  // Who can see this note, shown verbatim next to the send button. Required:
  // an explicit note never sends without its visible-scope label.
  scopeLabel: string
  // Exactly these materials. Nothing else is attached.
  files?: File[]
  refs?: Attachment[]
  disabled?: boolean
  onConflict?: (message: string) => void
  onSent?: () => void
}

export function TicketNote({ target, waitId, scopeLabel, files = [], refs = [], disabled, onConflict, onSent }: TicketNoteProps) {
  const [text, setText] = useState('')
  const intent = useRef<{ requestId: string; text: string } | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [unknown, setUnknown] = useState(false)
  const key = `${target.project}\u0000${target.issue}`

  useEffect(() => {
    // Switching target invalidates a kept identity: it belongs to the
    // previous write, not this one. The draft text stays.
    intent.current = null
    setError('')
    setUnknown(false)
  }, [key])

  async function send() {
    const trimmed = text.trim()
    if (!trimmed || busy || disabled || !target.issue.trim()) return
    const limit = validateAttachments(files.map((file) => ({ file })), refs.length)
    if (limit) {
      setError(limit)
      return
    }
    setError('')
    setBusy(true)
    const sameText = intent.current?.text === trimmed
    const requestId = sameText && intent.current ? intent.current.requestId : newClientRef()
    intent.current = { requestId, text: trimmed }
    const hasWait = typeof waitId === 'string'
    try {
      await apiTalk(
        {
          project: target.project,
          issue: target.issue,
          text: trimmed,
          attachments: refs,
          request_id: requestId,
          // Always sent when the host passed a wait identity: an explicit
          // empty string is verified like any other expectation (#876).
          // Never conversation_id: the issue branch rejects it.
          ...(hasWait ? { expected_wait_id: waitId } : {}),
        },
        files,
      )
      intent.current = null
      setText('')
      setUnknown(false)
      onSent?.()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        intent.current = null
        setUnknown(false)
        setError(`${conflict}。草稿已保留，请核对工单最新状态后再留言。`)
        onConflict?.(conflict)
      } else if (outcomeUnknown(err)) {
        setUnknown(true)
        setError('留言结果未知。请只读核对工单状态后再重试；重试同一内容会核对原请求，不会重复写入。')
      } else {
        intent.current = null
        setUnknown(false)
        setError(err instanceof ApiError && err.message ? `留言失败：${err.message}` : '留言失败，请稍后重试')
      }
    } finally {
      setBusy(false)
    }
  }

  const locked = disabled || !target.issue.trim()
  const materialNames = [...files.map((f) => f.name), ...refs.map((r) => r.name)]
  return (
    <div className="space-y-2 rounded-xl border border-line px-3 py-2" data-testid="ticket-note">
      <div className="text-sm font-medium">给工单留言</div>
      <div className="text-xs text-muted" data-testid="ticket-note-target">
        目标：{target.project} #{target.issue} · 可见范围：{scopeLabel}
      </div>
      {materialNames.length > 0 && (
        <div className="text-xs text-muted" data-testid="ticket-note-materials">
          将发送：{materialNames.join('、')}
        </div>
      )}
      <textarea
        aria-label="留言内容"
        className="min-h-16 w-full rounded-lg border border-line bg-surface px-2 py-1 text-sm"
        placeholder="单独编辑这条留言；需求助手输入不受影响"
        value={text}
        disabled={busy}
        onChange={(e) => setText(e.target.value)}
      />
      {error && <div role="alert" className="text-xs text-danger" data-testid="ticket-note-error">{error}</div>}
      <div className="flex items-center gap-2">
        <button
          type="button"
          className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
          disabled={locked || busy || !text.trim()}
          onClick={() => void send()}
        >
          {busy ? '发送中…' : '发送留言'}
        </button>
        {unknown && (
          <button
            type="button"
            className="rounded-lg border border-line px-3 py-1 text-sm"
            onClick={() => onSent?.()}
            data-testid="ticket-note-recheck"
          >
            只读核对工单
          </button>
        )}
      </div>
    </div>
  )
}
