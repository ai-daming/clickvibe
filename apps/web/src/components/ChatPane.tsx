import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { apiPost, apiTalk } from '../api/client'
import type { ConvView, DraftView, Item, Message, TalkTurn } from '../api/types'
import AttachmentEditor, { addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { newClientRef } from '../lib/attachments'
import { conflictMessage, outcomeUnknown, sameFiles, type PendingIntent } from '../lib/writeintent'
import type { ApprovalProps } from './ApproveButton'
import ChatHeader from './ChatHeader'
import ChatTimeline, { type BodyTabHint } from './ChatTimeline'
import { currentQuestion, issueNotice, itemWaitId, scopedChatItem, type DetailReadTracker } from './chatIssueState'
import { createBodyDecisionStore, type BodyDecisionStore } from './bodyDecisionStore'
import { useBodyDecision } from './useBodyDecision'
import { draftKey, pendingDraft, pendingTalk, useIntakeOperation } from './intakeOperation'
import { continuedDiscussion } from '../lib/derive'
import type { OpsLocateTarget } from './ops/contracts'

export { devDividerApplies, devDividerIndex } from './ChatTimeline'
export { pendingDraft } from './intakeOperation'

// The timeline and unsent draft follow the conversation through binding.
// Input submitted in a private operation belongs to that operation.
interface Props extends ApprovalProps {
  conv: ConvView
  // Issue-side discussion messages (Lead questions + issue comments) for
  // bound conversations, fetched by Workspace from /api/issues/discussion.
  // null/undefined falls back to the snapshot's own messages.
  issueMessages?: Message[] | null
  item?: Item
  // Authoritative detail item for the issue body/proposal decision. Other
  // chat surfaces (status, comments, delivery approval) keep `item`.
  bodyItem?: Item
  onLocate?: (target: OpsLocateTarget) => void
  // Full target branch name from the selected project's status; PR.base is a
  // baseline SHA and must not stand in for it.
  targetBranch?: string
  // #847: entry from the delivery approval card to the project's rules page.
  onOpenProjectRules?: () => void
  modelEnabled: boolean
  roundTimeoutMs?: number
  detailRead?: DetailReadTracker
  bodyDecisionStore?: BodyDecisionStore
  readIntakeSnapshot: (id: string) => Promise<ConvView | undefined>
  bodyTabHint?: BodyTabHint | null
  // #952: in-app read-only navigation to one of the conversation's verified
  // associations (existing project+issue entry; never creates a link).
  onOpenIssue?: (project: string, issue: string) => void
}

export default function ChatPane(props: Props) {
  const [localBodyDecisions] = useState(createBodyDecisionStore)
  const { conv, item } = props
  const issue = conv.issue_id ?? ''
  // An external issue can acquire a conversation ID after its first
  // comment. A private conversation can acquire its first issue in place.
  const source = JSON.stringify([conv.project, conv.kind === 'development' ? '' : conv.id])
  const [selection, setSelection] = useState({ source, issue, revision: 0 })
  if (selection.source !== source || selection.issue !== issue) {
    const changed = selection.source !== source || !!selection.issue
    setSelection({ source, issue, revision: selection.revision + Number(changed) })
  }
  return (
    <ConversationPane
      key={selection.revision}
      {...props}
      item={scopedChatItem(conv, item)}
      bodyItem={scopedChatItem(conv, props.bodyItem ?? item)}
      bodyDecisionStore={props.bodyDecisionStore ?? localBodyDecisions}
    />
  )
}

const ACTION_LABELS: Record<string, string> = {
  pause: '暂停工单',
  resume: '恢复工单',
  cancel: '取消工单',
  partial: '记录部分交付',
  adopt_body: '采纳正文修改',
  reject_body: '拒绝正文修改',
}

function ConversationPane({ conv, issueMessages, item, bodyItem, modelEnabled, roundTimeoutMs, onLocate, detailRead, bodyDecisionStore, readIntakeSnapshot, bodyTabHint, targetBranch, onOpenProjectRules, onOpenIssue, ...approval }: Props) {
  const { actionBusy, onActionBusyChange, onConflict, onRefresh } = approval
  const devMode = !!conv.issue_id
  // #952: server-controlled opt-in. Without it, a bound conversation keeps
  // the legacy single-issue composer (issue comments only); with it the
  // same private requirements thread stays usable beside the issue target.
  const continued = continuedDiscussion(conv)
  const [inputOwner, setInputOwner] = useState<'private-draft' | 'private-talk' | 'issue'>(() => {
    // Legacy (no opt-in) bound conversations keep the issue-comment composer.
    // #952: the ordinary composer of an opted-in conversation belongs to the
    // owner-private thread on entry, remount and through binding; the work
    // item is an explicit target selection.
    if (devMode && !continued) return 'issue'
    return pendingTalk(conv) ? 'private-talk' : 'private-draft'
  })
  const [text, setText] = useState(() => pendingTalk(conv)?.text ?? '')
  const [atts, setAtts] = useState<AttachmentSet>(() => {
    const talk = pendingTalk(conv)
    return { files: talk?.files.map((file) => ({ file })) ?? [], refs: talk?.refs ?? [] }
  })
  // The result identity visible when the draft was composed. Replies and
  // talk messages carry it as expected_wait_id, so a poll that switches
  // to a different question cannot silently reroute the send.
  const [draftWaitId, setDraftWaitId] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [actionError, setActionError] = useState<string | null>(null)
  const [pendingAction, setPendingAction] = useState<{ action: string; requestId: string } | null>(null)
  const [waitingForLead, setWaitingForLead] = useState<string | null>(null)
  // Attachments already delivered by a successful files-only talk of the
  // pending reply. The reply action cannot carry files, so when it fails
  // after the upload succeeded, a retry must resubmit only the reply
  // text — the delivered attachments are shown as sent and never
  // re-uploaded.
  const [sentAtts, setSentAtts] = useState<string[] | null>(null)
  // Pending write intent of the composer (see lib/writeintent): an unknown
  // outcome (lost response, timeout, 5xx) keeps the same request id so the
  // server reconciles the retry into at most one effect; any content or
  // mode change starts a fresh intent. The intent survives status changes:
  // a reply already written whose response was lost stays a reply (same id,
  // same expected_status) even when a poll shows the desk as available.
  const [intent, setIntent] = useState<PendingIntent | null>(null)
  // Pending attachment upload round, independent of the text intent: the
  // identity is saved BEFORE the request goes out, so a lost receipt
  // retries the same upload id instead of re-generating one (duplicate
  // upload). Editing the reply text never changes it; replacing the File
  // objects or the valid references does.
  const [pendingUpload, setPendingUpload] = useState<{
    requestId: string; refsJson: string; files: File[]; replyHold: string | null; waitId: string; label: string
  } | null>(null)
  // Direct option answers carry their own identity, separate from the
  // composer intent: clicking an option never consumes or clears the typed
  // draft or unsent attachments, and an unknown outcome retries the exact
  // same question/answer request. The intent is scoped to the question it
  // answers, so a changed or answered question can never reuse it.
  const [optionIntent, setOptionIntent] = useState<{
    requestId: string
    project: string
    issue: string
    questionId: string
    waitId: string
    text: string
    accepted?: boolean
  } | null>(null)
  const [optionError, setOptionError] = useState<{ questionId: string; waitId: string; message: string } | null>(null)
  // Shown when an answer belonged to a question that has since changed or
  // been answered: the old answer is never applied to the new question, and
  // the user is told why the old options disappeared. An accepted answer
  // keeps its own wording once the refresh clears/replaces the question.
  const [optionNotice, setOptionNotice] = useState<
    null | { kind: 'stale' } | { kind: 'answered'; text: string }
  >(null)

  if (devMode && inputOwner !== 'issue' && !continued) {
    // A first binding keeps an ordinary unsent draft. Once used for a
    // private send, the input can only be recovered as part of that talk.
    // #952: under the opt-in the private owner stays valid after binding.
    if (inputOwner === 'private-talk') {
      setText('')
      setAtts({ files: [], refs: [] })
      setDraftWaitId(null)
    }
    setError(null)
    setInputOwner('issue')
  }
  const draft = pendingDraft(conv)
  const inputOwnerRef = useRef(inputOwner)
  useLayoutEffect(() => { inputOwnerRef.current = inputOwner }, [inputOwner])
  const clearComposer = useCallback(() => {
    // A private talk receipt/settlement belongs to the private thread only.
    // If the user has explicitly moved to the work-item target, their draft
    // and target must stay intact rather than being wiped by a late receipt.
    if (inputOwnerRef.current === 'issue') return
    setText('')
    setAtts({ files: [], refs: [] })
    setDraftWaitId(null)
    setInputOwner('private-draft')
  }, [])
  const intake = useIntakeOperation(conv, roundTimeoutMs, onRefresh, readIntakeSnapshot, clearComposer)
  // #952: under continued discussion the composer can address the private
  // requirements thread (conversation_id talk) or the work item; explicit
  // operations keep their own targets. Legacy (no flag) has one owner.
  const privateMode = !devMode || (continued && inputOwner !== 'issue')
  // Intake side operations (private talk, draft confirm/reuse, explicit
  // start) need the discussion service regardless of which composer target
  // is currently selected. Issue comments and header operations do not.
  const intakeLocked = !modelEnabled || intake.running || !!intake.pending
  const privateLocked = privateMode && intakeLocked
  const composerDisabled = busy || privateLocked
  // Reconcile an unchanged operation on its original endpoint even after a
  // poll. An edited message uses the ticket's current status. An attachment
  // upload has its own identity, independent of edits to the reply text.
  const trimmed = text.trim()
  const rows = atts.refs.map((r) => ({ name: r.name.trim(), ref: r.ref.trim() }))
  const validRefs = rows.filter((r) => r.name && r.ref)
  const files = atts.files.map((f) => f.file)
  const refsJson = JSON.stringify(validRefs)
  const scope = JSON.stringify([conv.project, conv.issue_id])
  const retryUpload = pendingUpload && pendingUpload.refsJson === refsJson && sameFiles(pendingUpload.files, files)
  const retryTalk = intent?.kind === 'talk' && intent.scope === scope && intent.text === trimmed &&
    intent.refsJson === refsJson && sameFiles(intent.files, files)
  const retryReply = intent?.kind === 'reply' && intent.text === trimmed
  const waitId = itemWaitId(item)
  const currentQuestionId = item?.question_id ?? ''
  const convIssueId = conv.issue_id ?? ''
  // A live question keeps a plain send on the talk path; answering is an
  // explicit gesture (option click or 「答复问题」) or an unclassified hold
  // clarification, never an inference from needs_input with a question shown.
  // #952: a private continued send is never a reply to the work item.
  const wantsReply = privateMode ? false : retryUpload || retryReply ||
    (!retryTalk && item?.status === 'needs_input' && !currentQuestion(item))
  const activeLead = item?.status === 'running' && item.progress?.stage !== '等待合入'
  const expectedWaitId = draftWaitId ?? waitId
  const draftWaitChanged = devMode && draftWaitId !== null && draftWaitId !== waitId
  const draftNeedsReview = draftWaitChanged && !retryTalk && !retryReply && !retryUpload
  // Ordinary comments can release nothing (#950): they still carry the
  // wait identity the composer saw (#876 barrier) but the Server treats
  // them as supplements — only a bound reply or option answer clears a
  // question. A shown question binds to its verified wait identity; a live
  // Lead question binds to the question ID the desk exposed.
  const commentWaitId = currentQuestion(item) ? waitId : activeLead ? item?.question_id ?? '' : ''
  // A pending reply or reply-bound upload is a reconciliation, not a fresh
  // send: the primary button (and the shortcut, which triggers the same
  // action) must say so instead of hiding an old-reply retry behind 「发送」.
  // A plain talk retry keeps its 「发送」 label — it reconciles a comment.
  const retryReplyLabel = retryReply
    ? (intent?.kind === 'reply' ? intent.label : '说明')
    : retryUpload
      ? (pendingUpload?.label || '答复')
      : ''
  const resultNotice = issueNotice(item)
  const recipient: { label: string; detail?: string; placeholder: string } = privateMode
    ? {
        label: '需求讨论 · 私有',
        detail: devMode ? '普通发送只进入私有需求讨论，不会写入工单评论；工单留言请先明确选择目标。' : undefined,
        placeholder: '继续描述或补充需求…',
      }
    : composerRecipient(devMode, item, activeLead, retryReplyLabel || null)
  const lastLead = [...(issueMessages ?? conv.messages)].reverse().find((message) => message.role === 'lead')
  const leadReceipt = JSON.stringify([lastLead?.at, lastLead?.text])
  useEffect(() => {
    setWaitingForLead((baseline) => baseline === leadReceipt && activeLead ? baseline : null)
  }, [activeLead, leadReceipt])
  // The comparable wait identity an attachment-riding reply is bound to:
  // a needs_input hold keeps its [waitId, detail] pair; a running team
  // question keeps ['running', questionId] — the question the composer
  // saw. An unchanged question lets the reply text deliver after the
  // upload; a replaced question (or status change) fails the comparison
  // and blocks the stale body instead of echoing the old hold as null.
  const replyHold = item?.status === 'needs_input'
    ? JSON.stringify([waitId, waitId ? '' : item.detail])
    : currentQuestion(item) && waitId
      ? JSON.stringify(['running', waitId])
      : null
  const currentReplyHold = useRef(replyHold)
  useLayoutEffect(() => { currentReplyHold.current = replyHold }, [replyHold])
  const activeOptionIntent =
    optionIntent &&
    currentQuestionId &&
    optionIntent.questionId === currentQuestionId &&
    optionIntent.waitId === waitId &&
    optionIntent.project === conv.project &&
    optionIntent.issue === convIssueId
      ? optionIntent
      : null
  const optionErrorText =
    optionError && currentQuestionId && optionError.questionId === currentQuestionId && optionError.waitId === waitId
      ? optionError.message
      : null

  useEffect(() => {
    if (!item) return
    if (
      optionIntent &&
      (optionIntent.questionId !== currentQuestionId ||
        optionIntent.waitId !== waitId ||
        optionIntent.project !== conv.project ||
        optionIntent.issue !== convIssueId)
    ) {
      setOptionNotice(optionIntent.accepted ? { kind: 'answered', text: optionIntent.text } : { kind: 'stale' })
      setOptionIntent(null)
    }
    if (optionError && (optionError.questionId !== currentQuestionId || optionError.waitId !== waitId)) {
      setOptionError(null)
      setOptionNotice((prev) => prev ?? { kind: 'stale' })
    }
  }, [item, currentQuestionId, waitId, conv.project, convIssueId, optionIntent, optionError])
  const sending = useRef(false)
  const optionSending = useRef(false)

  const submitTalk = (payload: Record<string, unknown>) => apiTalk(payload, files, roundTimeoutMs)

  const updateDraftWait = (nextText: string, nextAtts: AttachmentSet) => {
    // #952: the wait-identity guard belongs to issue-side drafts only.
    if (!devMode || privateMode) return
    if (nextText || nextAtts.files.length || nextAtts.refs.length) {
      setDraftWaitId((current) => current ?? waitId)
    } else {
      setDraftWaitId(null)
    }
  }
  const updateAttachments = (next: AttachmentSet) => {
    updateDraftWait(text, next)
    setAtts(next)
  }

  const send = async (explicitAnswer = false) => {
    const answering = explicitAnswer && !!currentQuestion(item)
    const replyRound = wantsReply || answering
    if (composerDisabled || sending.current || optionSending.current || draftNeedsReview) return
    setError(null)
    for (let i = 0; !retryReply && i < rows.length; i++) {
      if (!!rows[i].name !== !!rows[i].ref) {
        setError(`第 ${i + 1} 条引用的名称与地址必须同时填写`)
        return
      }
    }
    if (!trimmed && !atts.files.length && !validRefs.length) {
      setError('请输入消息或添加附件')
      return
    }
    if (replyRound && retryTalk && !retryUpload) {
      // #950: an unresolved plain comment with the same content keeps its
      // own request identity. An answer gesture must not fork a second
      // upload (new id) beside it — the original comment has to be
      // reconciled on its own endpoint first (#876).
      setError('上一条相同内容的工单留言结果未确认。请先用「发送」核对原留言，再答复问题。')
      return
    }
    if (privateMode) {
      setInputOwner('private-talk')
      await intake.send(text, files, atts.refs, async () => {
        const turn = await apiTalk<TalkTurn>({
          project: conv.project, conversation_id: conv.id, text: trimmed, attachments: validRefs,
        }, files, roundTimeoutMs)
        if (turn?.conversation_id !== conv.id) throw new Error('未收到原会话回执')
      })
      return
    }
    if (replyRound && !trimmed && !retryUpload) {
      setError(currentQuestion(item) ? '答复需要文字内容，请先输入答复正文' : '请先填写说明，再发送附件。')
      return
    }
    sending.current = true
    setBusy(true)
    const replyLabel = retryReply ? intent.label : answering ? '答复' : '说明'
    let phase = replyRound ? replyLabel : devMode ? '工单留言' : '需求讨论'
    try {
      if (replyRound) {
        // The reply action cannot carry files. When valid attachments are
        // pending, they ride a files-only dev talk comment first; the
        // text itself goes through the reply action exactly once, so
        // neither the attachments nor the reply text is duplicated.
        if (!retryReply && (atts.files.length || validRefs.length)) {
          phase = '附件发送'
          const uploadId = retryUpload ? pendingUpload.requestId : newClientRef()
          const originalHold = retryUpload ? pendingUpload.replyHold : replyHold
          const uploadWaitId = retryUpload ? pendingUpload.waitId : commentWaitId
          // Saved before the request: a lost receipt retries this exact
          // upload round instead of creating a duplicate one.
          setPendingUpload({ requestId: uploadId, refsJson, files, replyHold: originalHold, waitId: uploadWaitId, label: replyLabel })
          await submitTalk({
            project: conv.project,
            text: '',
            issue: conv.issue_id,
            attachments: validRefs,
            request_id: uploadId,
            expected_wait_id: uploadWaitId,
          })
          // The upload round committed: record what was delivered and
          // drop it from the composer so a retry cannot send it again.
          setSentAtts((prev) => [
            ...(prev ?? []),
            ...atts.files.map((f) => f.file.name),
            ...validRefs.map((r) => r.name),
          ])
          setAtts({ files: [], refs: [] })
          setPendingUpload(null)
          if (!trimmed) {
            setDraftWaitId(null)
            onRefresh()
            return
          }
          if (draftWaitChanged || originalHold === null || currentReplyHold.current !== originalHold) {
            setError('附件已送达。工单状态已变化，请按当前收件人核对后发送草稿。')
            onRefresh()
            return
          }
        }
        // The reply intent carries its original identity: same text is the
        // same reply (same id, always bound to needs_input); edited text is
        // a new intent. The route and identity are independent of the
        // desk status a poll may currently show.
        const replyIntent =
          retryReply
            ? intent
            : {
                requestId: newClientRef(),
                kind: 'reply' as const,
                text: trimmed,
                waitId: expectedWaitId,
                label: replyLabel,
                // The desk status the answer was composed under; a retry
                // reconciles the original request, not the current poll.
                status: item?.status ?? '',
              }
        setIntent(replyIntent)
        phase = replyLabel
        await apiPost('/api/actions', {
          project: conv.project,
          issue: conv.issue_id,
          action: 'reply',
          text: trimmed,
          expected_status: replyIntent.status,
          expected_wait_id: replyIntent.waitId,
          request_id: replyIntent.requestId,
        })
      } else {
        const payload: Record<string, unknown> = {
          project: conv.project,
          issue: conv.issue_id,
          text: trimmed,
          attachments: validRefs,
        }
        const talkIntent = retryTalk ? intent : {
          requestId: newClientRef(), kind: 'talk' as const, scope, text: trimmed, refsJson, files,
          waitId: commentWaitId,
          leadReceipt: activeLead ? leadReceipt : null,
        }
        payload.request_id = talkIntent.requestId
        payload.expected_wait_id = talkIntent.waitId
        setIntent(talkIntent)
        await submitTalk(payload)
        if (talkIntent.leadReceipt !== null) setWaitingForLead(talkIntent.leadReceipt)
      }
      setText('')
      // An unresolved reply only reconciles its original text. Files added
      // afterwards remain available for a separate send.
      if (!retryReply) setAtts({ files: [], refs: [] })
      if (!retryReply || (!files.length && !atts.refs.length)) setDraftWaitId(null)
      setSentAtts(null)
      setIntent(null)
      setPendingUpload(null)
      onRefresh()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // 409: the ticket moved while this operation was in flight. The
        // body is never echoed; the intent and ids are kept so a retry
        // reconciles the same operation, the ticket is refreshed, and a
        // failed refresh keeps the composer and this diagnostic intact.
        setError(`${phase}失败。${conflict}`)
        onRefresh()
      } else {
        // Failure keeps the typed text and pending attachments — and the
        // request identities — untouched for a reconciled retry.
        const unknown = outcomeUnknown(err)
        const cause = err instanceof Error ? err.message : '发送失败'
        if (!unknown) {
          setIntent(null)
          setPendingUpload(null)
        }
        setError(`${phase}${unknown ? '结果未确认' : '失败'}。${cause}`)
        if (unknown) onRefresh()
      }
    } finally {
      sending.current = false
      setBusy(false)
    }
  }

  // Any unresolved issue-side operation keeps its target and reconciliation
  // entries (original request id, wait identity, endpoint) until the user
  // explicitly resets or reconciles it. Under #952 the work item is not the
  // default target, so a target switch must never silently drop this state.
  const issueTargetPending = !!intent || pendingUpload !== null
  const switchComposerOwner = (owner: 'private-talk' | 'issue') => {
    if (!continued || owner === inputOwner || issueTargetPending) return
    // The two targets are separate conversations with separate visibility:
    // composed content never crosses a target switch. Pending private input
    // stays in the intake store under this conversation and is recovered
    // only when the private target is selected again.
    if (owner === 'issue') {
      setText('')
      setAtts({ files: [], refs: [] })
    } else {
      const pending = pendingTalk(conv)
      setText(pending?.text ?? '')
      setAtts({
        files: pending?.files.map((file) => ({ file })) ?? [],
        refs: pending?.refs ?? [],
      })
    }
    setDraftWaitId(null)
    setError(null)
    setSentAtts(null)
    setInputOwner(owner)
  }

  const answerOption = async (questionId: string, optionText: string) => {
    if (busy || sending.current || optionSending.current || !item || !devMode) return
    if (!questionId || item.question_id !== questionId || optionText.trim() === '') return
    if (item.project !== conv.project || item.issue.id !== convIssueId) return
    const pending = activeOptionIntent
    if (pending?.accepted) return
    if (pending && pending.text !== optionText) {
      setOptionError({ questionId, waitId, message: '上一次选项答复结果尚未确认，请先重试原选项或改为新答复' })
      return
    }
    const requestId = pending ? pending.requestId : newClientRef()
    const nextIntent = {
      requestId,
      project: item.project,
      issue: item.issue.id,
      questionId,
      waitId,
      text: optionText,
    }
    optionSending.current = true
    setOptionError(null)
    setOptionNotice(null)
    setOptionIntent(nextIntent)
    setBusy(true)
    try {
      await apiPost('/api/actions', {
        project: item.project,
        issue: item.issue.id,
        action: 'reply',
        text: optionText,
        question_id: questionId,
        expected_status: item.status,
        expected_wait_id: waitId,
        request_id: requestId,
      })
      // Success is bound to the exact question that was answered. Keep the
      // accepted marker scoped to that question so its options stay
      // disabled until the refresh shows the next live question (or none).
      setOptionIntent({ ...nextIntent, accepted: true })
      onRefresh()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // A definite 409 means the request was rejected — the outcome is
        // known, not unknown. Drop the pending intent immediately so the
        // "结果未确认" banner never appears and re-choosing is not
        // blocked while the refresh is still in flight; the conflict
        // notice and the refresh stay.
        setOptionIntent(null)
        setOptionError({ questionId, waitId, message: conflict })
        onRefresh()
      } else if (outcomeUnknown(err)) {
        // Timeout / lost receipt / 5xx: the write may have landed. Keep the
        // same request identity for reconciled retries, and reread the
        // original ticket so the question state can be verified first.
        const cause = err instanceof Error ? err.message : '发送失败'
        setOptionError({ questionId, waitId, message: `选项答复结果未确认：${cause}` })
        onRefresh()
      } else {
        // A definite client refusal wrote nothing: allow a fresh choice
        // while the original question remains unchanged.
        setOptionIntent(null)
        const cause = err instanceof Error ? err.message : '发送失败'
        setOptionError({ questionId, waitId, message: `选项答复失败：${cause}` })
      }
    } finally {
      optionSending.current = false
      setBusy(false)
    }
  }
  const submitAction = async (action: string, path: string, fields: Record<string, unknown>) => {
    if (!item || actionBusy || pendingAction) return false
    setActionError(null)
    onActionBusyChange(true)
    const requestId = newClientRef()
    try {
      await apiPost(path, {
        project: item.project,
        issue: item.issue.id,
        ...fields,
        request_id: requestId,
      })
      onRefresh()
      return true
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        onConflict(conflict)
        onRefresh()
      } else {
        const cause = err instanceof Error ? err.message : '操作失败'
        setActionError(`${ACTION_LABELS[action] ?? '工单操作'}。${cause}`)
        if (outcomeUnknown(err)) {
          // These actions have audit IDs, but the Server does not replay
          // them idempotently. Refresh the original issue and let the
          // operator inspect the original request before any new action.
          setPendingAction({ action, requestId })
          onRefresh()
        }
      }
      return false
    } finally {
      onActionBusyChange(false)
    }
  }

  const doAction = (action: string, actionText?: string) => submitAction(action, '/api/actions', {
    action,
    expected_status: item?.status,
    expected_wait_id: waitId,
    head: item?.pr?.head,
    ...(actionText ? { text: actionText } : {}),
  })

  const bodyDecision = useBodyDecision({
    item: bodyItem,
    scope: bodyItem
      ? { project: bodyItem.project, issue: bodyItem.issue.id }
      : conv.issue_id
        ? { project: conv.project, issue: conv.issue_id }
        : null,
    store: bodyDecisionStore!,
    actionBusy,
    onActionBusyChange,
    onRefresh,
    detailRead,
  })

  return (
    <section aria-label="对话" className="flex h-full min-h-0 flex-col">
      <ChatHeader conv={conv} item={item} modelEnabled={modelEnabled} actionBusy={actionBusy || !!pendingAction || bodyDecision.busy} onAction={doAction} onOpenIssue={onOpenIssue} />
      <ChatTimeline
        conv={conv}
        round={intake.liveRound ?? conv.round}
        item={item}
        bodyItem={bodyItem}
        onLocate={onLocate}
        issueMessages={issueMessages}
        hideLastDraftText={draft?.isLast ?? false}
        approvalProps={approval}
        targetBranch={targetBranch}
        onOpenProjectRules={onOpenProjectRules}
        answerBusy={busy}
        optionIntent={activeOptionIntent}
        onAnswerOption={(questionId, option) => void answerOption(questionId, option)}
        bodyDecision={bodyDecision}
        bodyTabHint={bodyTabHint}
      />

      <div className="max-h-[55dvh] shrink-0 space-y-2 overflow-y-auto border-t border-line px-4 py-3">
        {draft && (
          <DraftCard key={draftKey(draft.view)} draft={draft.view} locked={intake.running || !!intake.pending} modelEnabled={modelEnabled}
            onConfirm={(reuse) => void intake.decide({
              kind: 'confirm', version: draft.view.version, draftKey: draftKey(draft.view),
              ack: draft.view.duplicates?.map((d) => d.id) ?? [], reuse,
            })}
          />
        )}
        {conv.dev_round && (!conv.issue_id || continued) && !draft && (
          <div className="flex flex-wrap items-center gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm">
            <span>需求看起来已经清楚了。</span>
            <button type="button" data-testid="start-development" disabled={intakeLocked} onClick={() => void intake.decide({ kind: 'start', round: conv.dev_round! })} className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50">
              开始开发
            </button>
          </div>
        )}
        {resultNotice && (
          <div className="space-y-1 rounded-xl bg-surfaceRaised px-3 py-2 text-sm ring-1 ring-line" role="status" data-testid={resultNotice.question ? 'decision-waiting' : 'decision-result'}>
            <p className="font-medium">{resultNotice.title}</p>
            {resultNotice.question && <p className="whitespace-pre-wrap">{resultNotice.question}</p>}
            {resultNotice.detail && <p className="whitespace-pre-wrap">{resultNotice.detail}</p>}
            {resultNotice.next && <p className="text-inkMuted">{resultNotice.next}</p>}
          </div>
        )}
        {actionError && (
          <div role="alert" className="space-y-1 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            {pendingAction && (
              <p>{ACTION_LABELS[pendingAction.action]}结果未确认。请结合原操作记录和工单状态核对。</p>
            )}
            <p>{actionError}</p>
            {pendingAction && (
              <>
                <p>请求 ID {pendingAction.requestId}</p>
                <button type="button" className="underline" onClick={() => {
                  setPendingAction(null)
                  setActionError(null)
                }}>
                  已核对，允许新操作
                </button>
              </>
            )}
          </div>
        )}
        {sentAtts && sentAtts.length > 0 && (
          <div className="space-y-1 rounded-xl bg-ok/10 px-3 py-2 text-sm" role="status" data-testid="sent-attachments">
            <div>
              <span className="font-medium">已发送附件：</span>
              {sentAtts.join('、')}
              <span className="text-inkMuted">（已送达，重试不会重复发送）</span>
            </div>
            {retryReply ? (
              <div data-testid="pending-reply">
                <span className="font-medium">待重试{intent?.kind === 'reply' ? intent.label : '说明'}：</span>
                {text.trim()}
                <span className="text-inkMuted">（送达结果待确认，重试只核对文字）</span>
              </div>
            ) : text.trim() ? (
              <div>其余内容待确认，重试不会重复发送已确认的附件。</div>
            ) : null}
          </div>
        )}
        {activeOptionIntent && (
          <div
            className="flex flex-wrap items-center justify-between gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm"
            role="status"
            data-testid={activeOptionIntent.accepted ? 'option-intent-accepted' : 'option-intent-pending'}
          >
            <span className="min-w-0 break-words">
              {activeOptionIntent.accepted
                ? `已提交选项答复「${activeOptionIntent.text}」，正在刷新结果。`
                : `选项答复「${activeOptionIntent.text}」结果未确认，重试将核对原操作。`}
            </span>
            {!activeOptionIntent.accepted && (
              <button
                type="button"
                data-testid="option-intent-reset"
                onClick={() => {
                  setOptionIntent(null)
                  setOptionError(null)
                }}
                className="shrink-0 rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
              >
                改为新答复
              </button>
            )}
          </div>
        )}
        {((retryTalk || retryReply || retryUpload) || (continued && issueTargetPending)) && !busy && (
          <div className="flex items-center justify-between rounded-xl bg-accentSoft px-3 py-2 text-sm" role="status" data-testid="intent-pending">
            <span>结果未确认，重试将核对原操作。原操作为{retryReply ? (intent?.kind === 'reply' ? intent.label : '说明') : retryUpload ? '附件发送' : '工单留言'}。</span>
            <button
              type="button"
              data-testid="intent-reset"
              onClick={() => {
                setIntent(null)
                setPendingUpload(null)
                setError(null)
                setDraftWaitId(waitId)
              }}
              className="ml-3 shrink-0 rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
            >
              改为新消息
            </button>
          </div>
        )}
        {draftNeedsReview && (
          <div role="status" className="flex items-center justify-between gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm">
            <span>起草期间工单的等待事项已变化。请核对当前说明和草稿。</span>
            <button type="button" className="shrink-0 underline" onClick={() => {
              setIntent(null)
              setPendingUpload(null)
              setDraftWaitId(waitId)
              setError(null)
            }}>
              已核对，改发当前工单
            </button>
          </div>
        )}
        {error && (
          <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            {error}
          </div>
        )}
        {optionErrorText && (
          <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            {optionErrorText}
          </div>
        )}
        {optionNotice && (
          <div role="status" data-testid="option-stale-notice" className="rounded-xl bg-accentSoft px-3 py-2 text-sm break-words">
            {optionNotice.kind === 'answered'
              ? currentQuestionId
                ? `已提交选项答复「${optionNotice.text}」，原问题已刷新；未向新问题提交，请核对当前问题后再答复。`
                : `已提交选项答复「${optionNotice.text}」，原问题已刷新。`
              : '原问题已变更或已回答，已刷新原问题，未向新问题提交。请核对当前问题后再答复。'}
          </div>
        )}
        {privateMode && !modelEnabled && (
          <p className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger" role="alert">
            需求讨论暂时不可用（讨论服务或模型未启用）。已有工单仍可查看和留言。
          </p>
        )}
        {privateMode && intake.notice && <p role="status" className="break-words text-sm">{intake.notice}</p>}
        {privateMode && intake.running && !intake.pending && (
          <p className="text-sm text-inkMuted" role="status">
            原会话正在处理本轮讨论。 <button type="button" className="text-accent underline" onClick={onRefresh}>刷新原会话</button>
          </p>
        )}
        {privateMode && intake.pending?.state === 'writing' && <p className="break-words text-sm" role="status">{intake.pending.message}</p>}
        {privateMode && intake.pending && intake.pending.state !== 'writing' && (
          <div className="space-y-1 rounded-lg bg-accentSoft px-3 py-2 text-sm">
            <p className="break-words" role={intake.pending.state === 'unknown' ? 'alert' : 'status'}>
              {intake.pending.message ?? '正在读取原会话…'}
            </p>
            <div className="flex flex-wrap gap-3">
              <button type="button" className="text-accent underline" disabled={intake.pending.state === 'checking'}
                onClick={() => void intake.check()}>核对原操作</button>
              {!intake.running && intake.pending.state === 'retry' && intake.pending.operation.kind !== 'talk' &&
                (modelEnabled || intake.pending.operation.kind === 'confirm' && intake.pending.operation.reuse) && (
                  <button type="button" className="text-accent underline" onClick={() => {
                    const original = intake.pending?.operation
                    if (original && original.kind !== 'talk') void intake.decide(original)
                  }}>重试原操作</button>
              )}
              {!intake.running && intake.pending.state === 'review' && (
                <button type="button" className="text-accent underline" onClick={intake.continueEditing}>已核对，继续编辑</button>
              )}
            </div>
          </div>
        )}
        {continued && devMode && (
          <div className="flex flex-wrap items-center gap-2 text-xs" role="group" aria-label="发送目标" data-testid="composer-target">
            <button
              type="button"
              aria-pressed={privateMode}
              disabled={actionBusy || busy || issueTargetPending}
              onClick={() => switchComposerOwner('private-talk')}
              className={`rounded-md border px-2 py-0.5 ${privateMode ? 'border-accent text-accent' : 'border-line text-inkMuted hover:bg-surface'}`}
            >
              私有需求讨论
            </button>
            <button
              type="button"
              aria-pressed={!privateMode}
              disabled={actionBusy || busy || issueTargetPending}
              onClick={() => switchComposerOwner('issue')}
              className={`rounded-md border px-2 py-0.5 ${!privateMode ? 'border-accent text-accent' : 'border-line text-inkMuted hover:bg-surface'}`}
            >
              工单留言
            </button>
          </div>
        )}
        <div id="composer-recipient" className="text-xs text-inkMuted">
          <p className="font-medium text-ink">{recipient.label}</p>
          {recipient.detail && <p>{recipient.detail}</p>}
        </div>
        {activeLead && waitingForLead === leadReceipt && (
          <p role="status" className="text-xs text-inkMuted">已写入工单评论，等待 Lead 回复。</p>
        )}
        <textarea
          aria-label={privateMode ? '需求讨论输入框' : '开发对话输入框'}
          aria-describedby="composer-recipient"
          placeholder={recipient.placeholder}
          value={text}
          disabled={composerDisabled}
          onChange={(e) => {
            updateDraftWait(e.target.value, atts)
            setText(e.target.value)
          }}
          onPaste={(e) => { if (!composerDisabled) addPastedFiles(e, atts, updateAttachments, setError) }}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault()
              void send()
            }
          }}
          rows={3}
          className="w-full resize-y rounded-xl border border-line bg-surfaceRaised p-3 text-sm focus:border-accent focus:outline-none"
        />
        <AttachmentEditor value={atts} onChange={(next) => { if (!composerDisabled) updateAttachments(next) }} onError={setError} disabled={composerDisabled} />
        <div className="flex justify-end gap-2">
          {currentQuestion(item) && (
            <button
              type="button"
              data-testid="send-answer"
              disabled={composerDisabled || draftNeedsReview}
              onClick={() => void send(true)}
              className="rounded-lg border border-accent px-4 py-1.5 text-sm font-medium text-accent hover:bg-accentSoft disabled:opacity-50"
            >
              答复问题
            </button>
          )}
          <button
            type="button"
            onClick={() => void send()}
            disabled={composerDisabled || draftNeedsReview}
            className="rounded-lg bg-accent px-4 py-1.5 text-sm font-medium text-white hover:opacity-90 disabled:opacity-50"
          >
            {busy
              ? (retryReplyLabel ? '核对中…' : '发送中…')
              : intake.pending?.state === 'writing' && intake.pending.operation.kind === 'talk'
                ? '发送中…'
                : retryReplyLabel ? `核对${retryReplyLabel}` : '发送'}
          </button>
        </div>
      </div>
    </section>
  )
}
function composerRecipient(devMode: boolean, item: Item | undefined, activeLead: boolean, retryReplyLabel: string | null = null) {
  if (!devMode) return { label: '需求讨论 · 私有', placeholder: '继续描述或补充需求…' }
  const proposalNote = item?.proposal
    ? '正文修改提案请在「工单正文」中采纳或拒绝；这里的留言不会代替正文决定。'
    : ''
  if (retryReplyLabel) {
    const placeholder = currentQuestion(item)
      ? '核对原答复时无需改动；要发新消息请先点「改为新消息」。'
      : '原问题已不在，重试仍核对原答复请求；要发新消息请先点「改为新消息」。'
    return {
      label: `核对${retryReplyLabel} · 结果未确认`,
      detail: `主按钮和快捷键重试的是原来的${retryReplyLabel}请求（原请求 ID、原等待身份），不会改道、不会重复发送；要发新的工单留言，请先点「改为新消息」。`,
      placeholder,
    }
  }
  if (currentQuestion(item)) {
    return {
      label: '工单留言 · 不结束当前问题',
      detail: ['发送仅作为工单留言，不会答复当前问题；要答复，请点击问题选项或选择「答复问题」。', proposalNote].filter(Boolean).join(' '),
      placeholder: '给团队留言或补充说明…',
    }
  }
  if (activeLead) return { label: 'Lead · 同步至工单评论', detail: proposalNote || undefined, placeholder: '给 Lead 留言…' }
  if (item?.status === 'needs_input') {
    return { label: '提交说明 · 同步至工单评论', detail: proposalNote || undefined, placeholder: '填写工单说明…' }
  }

  const detail = item?.progress?.stage === '等待合入' ? '当前在合并队列。留言不会立即暂停合并。' : {
    available: '当前无活跃团队，等待团队领取。',
    starting: '已领取，等待团队启动。',
    blocked: issueNotice(item) ? '' : '当前受阻，暂无活跃团队。',
    paused: issueNotice(item) ? '' : '工单已暂停。留言不会恢复工单。',
    approval: '当前待批准。留言不会批准交付或暂停合并。',
    closed: '工单已关闭。',
    cancelled: '工单已取消。',
  }[item?.status ?? ''] ?? '当前团队状态待确认。'
  return { label: '工单留言', detail: [detail, !issueNotice(item) && item?.detail, proposalNote].filter(Boolean).join(' '), placeholder: '在工单中留言…' }
}

function DraftCard({ draft, locked, modelEnabled, onConfirm }: {
  draft: DraftView
  locked: boolean
  modelEnabled: boolean
  onConfirm: (reuse?: string) => void
}) {
  const [acknowledged, setAcknowledged] = useState(false)
  const duplicates = draft.duplicates ?? []
  return (
    <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="draft-card">
      <h3 className="text-sm font-semibold">草稿 v{draft.version}</h3>
      <p className="mt-1 break-words text-sm font-medium">{draft.title}</p>
      <details className="mt-1 text-sm">
        <summary className="cursor-pointer text-inkMuted">查看完整契约正文</summary>
        <pre className="mt-1 whitespace-pre-wrap break-words rounded bg-surface p-2 text-xs">{draft.body}</pre>
      </details>
      {duplicates.length > 0 && (
        <>
          <h4 className="mt-2 text-xs font-medium">相似工单（{duplicates.length}）</h4>
          <ul className="mt-1 space-y-1 text-xs text-inkMuted">
            {duplicates.map((duplicate) => (
              <li key={duplicate.id} className="flex flex-wrap items-baseline gap-x-2">
                <span className="min-w-0 break-words">#{duplicate.id} {duplicate.title}</span>
                <button type="button" disabled={locked} onClick={() => {
                  setAcknowledged(false)
                  onConfirm(duplicate.id)
                }}
                  className="text-accent underline disabled:opacity-50">沿用已有单 #{duplicate.id}</button>
              </li>
            ))}
          </ul>
          {modelEnabled && (
            <label className="mt-2 flex items-start gap-2 text-xs">
              <input type="checkbox" aria-label="已核对相似 Issue，确认为不同需求" checked={acknowledged}
                disabled={locked} onChange={(event) => setAcknowledged(event.target.checked)} />
              已核对以上相似 Issue，确认为不同需求
            </label>
          )}
        </>
      )}
      <button type="button" disabled={locked || !modelEnabled || (duplicates.length > 0 && !acknowledged)}
        data-testid={duplicates.length ? 'draft-confirm-new' : undefined} onClick={() => onConfirm()}
        className="mt-2 rounded-lg bg-accent px-3 py-1.5 text-sm text-white disabled:opacity-50">
        {duplicates.length ? '确认新建' : '确认建单'}
      </button>
    </div>
  )
}
