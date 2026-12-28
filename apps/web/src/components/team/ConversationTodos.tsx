import { useState } from 'react'
import type { ConvView, Item } from '../../api/types'
import AttachmentEditor, { type AttachmentSet } from '../AttachmentEditor'
import { chatIssueStatus, currentQuestionText, itemWaitId } from '../chatIssueState'
import { replyWaitId } from '../../lib/intervention'
import { associatedIssues } from '../conversationGroups'
import { TicketNote } from './TicketNote'
import { TodoReply } from './TodoReply'

// #953/#999: the original conversation's view of its associated tickets'
// team todos. One section per server-verified association (conv.issues,
// falling back to the legacy issue_id): the ticket's status, an explicit
// TodoReply for its pending question, and a per-ticket hand-off channel —
// the TicketNote composer is always available (no separate local
// authorization switch: the explicit target, the visible-scope label and
// the server's permission check carry the contract) and sends only the
// materials named in that composer. No new storage: the todos are the
// desk's /api/items facts via the host's itemFor, the writes reuse the
// existing /api/actions reply and the explicit issue-comment contract,
// and both composers keep their own drafts across failures.

interface Props {
  conv: ConvView
  // The host's authoritative per-issue fact lookup (desk items plus the
  // displayed ticket's detail read). Project-scoped by contract.
  itemFor: (project: string, issue: string) => Item | undefined
  onConflict?: (message: string) => void
  onRefresh?: () => void
}

function TicketTodo({ conv, issue, item, onConflict, onRefresh }: {
  conv: ConvView
  issue: string
  item?: Item
  onConflict?: (message: string) => void
  onRefresh?: () => void
}) {
  // The hand-off names its explicit target and visible scope up front; the
  // Server still verifies the sender's permission on every write. Only a
  // confirmed send consumes exactly the materials that went out — filtered
  // from the LATEST selection, so a material chosen while the POST is in
  // flight survives (mirrors TicketDetail).
  const [noteAtts, setNoteAtts] = useState<AttachmentSet>({ files: [], refs: [] })
  const [noteError, setNoteError] = useState('')
  // #1006/F1: the reply identity follows the shared classification — a real
  // needs_input handback question binds to the result's verified wait
  // identity (real Server rows have no top-level question_id), and a live
  // Lead question binds to its live question identity. A handback whose
  // question_id is only the hold identity (no verified body) is a 待确认
  // decision, never a reply box.
  const replyWait = item ? replyWaitId(item) : ''
  const waitId = itemWaitId(item)
  const question = currentQuestionText(item)
  return (
    <li className="space-y-2 rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid={`conv-todo-${issue}`}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="text-sm font-semibold">工单 #{issue}</h4>
        <span className="text-xs text-inkMuted">{chatIssueStatus(item)}</span>
      </div>
      {question && <p className="text-sm" data-testid={`conv-todo-question-${issue}`}>{question}</p>}
      {replyWait ? (
        <TodoReply
          project={conv.project}
          issue={issue}
          questionId={item?.question_id ?? ''}
          waitId={replyWait}
          expectedStatus={item?.status ?? ''}
          onConflict={onConflict}
          onSent={onRefresh}
        />
      ) : (
        <p className="text-xs text-inkMuted">该工单当前没有待答问题；追问请直接在下方输入，追问只发给需求助手。</p>
      )}
      <div className="space-y-2">
        <AttachmentEditor value={noteAtts} onChange={setNoteAtts} onError={setNoteError} disabled={false} />
        {noteError && <p role="alert" className="text-xs text-danger">{noteError}</p>}
        <TicketNote
          target={{ project: conv.project, issue, conversationId: conv.id }}
          waitId={waitId}
          scopeLabel="工单留言 · 只发送上方指定材料，写入该工单评论；需求助手输入不受影响"
          files={noteAtts.files.map((file) => file.file)}
          refs={noteAtts.refs}
          onConflict={onConflict}
          onSent={(sent) => {
            if (sent) {
              setNoteAtts((current) => ({
                files: current.files.filter((pending) => !sent.files.includes(pending.file)),
                refs: current.refs.filter((ref) => !sent.refs.some((sentRef) => sentRef.name === ref.name && sentRef.ref === ref.ref)),
              }))
            }
            onRefresh?.()
          }}
        />
      </div>
    </li>
  )
}

export default function ConversationTodos({ conv, itemFor, onConflict, onRefresh }: Props) {
  const issues = associatedIssues(conv)
  if (issues.length === 0) return null
  return (
    <section className="space-y-2 border-t border-line pt-3" aria-label="关联工单待办" data-testid="conversation-todos">
      <h3 className="text-sm font-semibold">关联工单待办</h3>
      <ul className="space-y-2">
        {issues.map((issue) => (
          <TicketTodo
            key={`${conv.project}\u0000${issue}`}
            conv={conv}
            issue={issue}
            item={itemFor(conv.project, issue)}
            onConflict={onConflict}
            onRefresh={onRefresh}
          />
        ))}
      </ul>
    </section>
  )
}
