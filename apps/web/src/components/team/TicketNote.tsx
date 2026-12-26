import { useEffect, useRef, useState } from 'react'
import { ApiError, apiTalk } from '../../api/client'
import type { Attachment } from '../../api/types'
import { newClientRef, validateAttachments } from '../../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../../lib/writeintent'
import { type NoteIntent, readNoteState, updateNoteState, useNoteState } from './noteDrafts'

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
  /** Called once the send is confirmed with exactly the materials that
   *  went out; the host consumes only those. The read-only recheck calls
   *  it with no argument — nothing is consumed by a read. */
  onSent?: (sent?: { files: File[]; refs: Attachment[] }) => void
}

export function TicketNote({ target, waitId, scopeLabel, files = [], refs = [], disabled, onConflict, onSent }: TicketNoteProps) {
  // Unsent text, the pinned identity and the unknown-outcome state live in
  // the per-ticket browser-tab store: closing the detail or switching
  // tickets keeps this note's draft and request identity, and returning to
  // the same ticket restores exactly what was left (A→B→A never crosses).
  const note = useNoteState(target.project, target.issue)
  const intent = useRef<NoteIntent | null>(note.intent)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const key = `${target.project}\u0000${target.issue}`

  useEffect(() => {
    // A target change adopts the new ticket's own identity from the store;
    // the previous ticket's kept intent stays under its own key.
    intent.current = readNoteState(target.project, target.issue).intent
    setError('')
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key])

  async function send() {
    const trimmed = note.text.trim()
    if (!trimmed || busy || disabled || !target.issue.trim()) return
    const pinned = intent.current
    const sameIntent = pinned?.text === trimmed
    // Retry sends exactly the pinned materials; a fresh send names the
    // composer's current ones. Either way the limit is checked on what
    // will actually go out.
    const sendFiles = sameIntent && pinned ? pinned.files : files
    const sendRefs = sameIntent && pinned ? pinned.refs : refs
    const limit = validateAttachments(sendFiles.map((file) => ({ file })), sendRefs.length)
    if (limit) {
      setError(limit)
      return
    }
    setError('')
    setBusy(true)
    const requestId = sameIntent && pinned ? pinned.requestId : newClientRef()
    const sendProject = sameIntent && pinned ? pinned.project : target.project
    const sendIssue = sameIntent && pinned ? pinned.issue : target.issue
    const hasWait = sameIntent && pinned ? typeof pinned.waitId === 'string' : typeof waitId === 'string'
    const sendWaitId = sameIntent && pinned ? pinned.waitId : waitId
    intent.current = { requestId, text: trimmed, project: sendProject, issue: sendIssue, waitId: sendWaitId, files: sendFiles, refs: sendRefs }
    updateNoteState(target.project, target.issue, (current) => ({ ...current, intent: intent.current, unknown: false }))
    try {
      await apiTalk(
        {
          project: sendProject,
          issue: sendIssue,
          text: trimmed,
          attachments: sendRefs,
          request_id: requestId,
          // Pinned at send: an explicit empty string is verified like any
          // other expectation (#876). Never conversation_id: the issue
          // branch rejects it.
          ...(hasWait ? { expected_wait_id: sendWaitId } : {}),
        },
        sendFiles,
      )
      intent.current = null
      updateNoteState(target.project, target.issue, (current) => ({ ...current, text: '', intent: null, unknown: false }))
      // Confirmed: the host consumes exactly what this send carried, so
      // the next note never re-attaches an already-delivered material.
      onSent?.({ files: sendFiles, refs: sendRefs })
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        intent.current = null
        updateNoteState(target.project, target.issue, (current) => ({ ...current, intent: null, unknown: false }))
        setError(`${conflict}。草稿已保留，请核对工单最新状态后再留言。`)
        onConflict?.(conflict)
      } else if (outcomeUnknown(err)) {
        // The pinned identity and the unknown flag are kept per ticket, so
        // the user can close the detail, work on other tickets, and come
        // back to the same unresolved retry.
        updateNoteState(target.project, target.issue, (current) => ({ ...current, unknown: true }))
        setError('留言结果未知。请只读核对工单状态后再重试；重试同一内容会核对原请求，不会重复写入。')
      } else {
        intent.current = null
        updateNoteState(target.project, target.issue, (current) => ({ ...current, intent: null, unknown: false }))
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
        value={note.text}
        disabled={busy}
        onChange={(e) => updateNoteState(target.project, target.issue, (current) => ({ ...current, text: e.target.value }))}
      />
      {error && <div role="alert" className="text-xs text-danger" data-testid="ticket-note-error">{error}</div>}
      <div className="flex items-center gap-2">
        <button
          type="button"
          className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50"
          disabled={locked || busy || !note.text.trim()}
          onClick={() => void send()}
        >
          {busy ? '发送中…' : '发送留言'}
        </button>
        {note.unknown && (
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
