import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { apiPost, apiTalk, discussionTimeout } from '../api/client'
import type { ConvView, Item, Message } from '../api/types'
import AttachmentEditor, { addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { newClientRef } from '../lib/attachments'
import { conflictMessage, outcomeUnknown, sameFiles, type PendingIntent } from '../lib/writeintent'
import { safePRUrl } from '../lib/url'
import ApproveButton, { type ApprovalProps } from './ApproveButton'
import ChatHeader from './ChatHeader'
import ChatTimeline from './ChatTimeline'
import { scopedChatItem } from './chatIssueState'
import type { OpsLocateTarget } from './ops/contracts'

export { devDividerApplies, devDividerIndex } from './ChatTimeline'

// ChatPane is the non-breaking single conversation flow: the same timeline
// and the same composer survive issue creation. Before binding, the round
// is an intake discussion with draft confirmation; after binding, the same
// input switches to development conversation (project + issue) and a
// divider marks「已创建 Issue #id」in the timeline.
interface Props extends ApprovalProps {
  conv: ConvView
  // Issue-side discussion messages (Lead questions + issue comments) for
  // bound conversations, fetched by Workspace from /api/issues/discussion.
  // null/undefined falls back to the snapshot's own messages.
  issueMessages?: Message[] | null
  item?: Item
  onLocate?: (target: OpsLocateTarget) => void
  modelEnabled: boolean
  roundTimeoutMs?: number
}

export default function ChatPane(props: Props) {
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
  return <ConversationPane key={selection.revision} {...props} item={scopedChatItem(conv, item)} />
}

const ACTION_LABELS: Record<string, string> = {
  pause: '暂停工单',
  resume: '恢复工单',
  cancel: '取消工单',
  partial: '记录部分交付',
  adopt_body: '采纳正文修改',
  reject_body: '拒绝正文修改',
}

function ConversationPane({ conv, issueMessages, item, modelEnabled, roundTimeoutMs, onLocate, ...approval }: Props) {
  const { actionBusy, onActionBusyChange, onConflict, onRefresh } = approval
  const [text, setText] = useState('')
  const [atts, setAtts] = useState<AttachmentSet>({ files: [], refs: [] })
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
    requestId: string; refsJson: string; files: File[]; replyHold: string | null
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
    text: string
    accepted?: boolean
  } | null>(null)
  const [optionError, setOptionError] = useState<{ questionId: string; message: string } | null>(null)

  // Preserve typed input across refreshes: ChatPane re-renders when the
  // discussion updates but is not remounted (keyed by the selected view),
  // so text and attachments simply stay where the user left them.
  const devMode = !!conv.issue_id
  const draft = pendingDraft(conv)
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
  const replying = devMode && (retryUpload || retryReply || (!retryTalk && item?.status === 'needs_input'))
  const activeLead = item?.status === 'running' && item.progress?.stage !== '等待合入'
  const recipient = composerRecipient(devMode, item, activeLead)
  const lastLead = [...(issueMessages ?? conv.messages)].reverse().find((message) => message.role === 'lead')
  const leadReceipt = JSON.stringify([lastLead?.at, lastLead?.text])
  useEffect(() => {
    setWaitingForLead((baseline) => baseline === leadReceipt && activeLead ? baseline : null)
  }, [activeLead, leadReceipt])
  const replyHold = item?.status === 'needs_input' ? item.detail ?? '' : null
  const currentReplyHold = useRef(replyHold)
  useLayoutEffect(() => { currentReplyHold.current = replyHold }, [replyHold])
  const approvalPRUrl = safePRUrl(item?.pr)
  const currentQuestionId = item?.question_id ?? ''
  const convIssueId = conv.issue_id ?? ''
  const activeOptionIntent =
    optionIntent &&
    currentQuestionId &&
    optionIntent.questionId === currentQuestionId &&
    optionIntent.project === conv.project &&
    optionIntent.issue === convIssueId
      ? optionIntent
      : null
  const optionErrorText =
    optionError && currentQuestionId && optionError.questionId === currentQuestionId ? optionError.message : null

  useEffect(() => {
    if (!item || !optionIntent) return
    if (
      optionIntent.questionId !== currentQuestionId ||
      optionIntent.project !== conv.project ||
      optionIntent.issue !== convIssueId
    ) {
      setOptionIntent(null)
    }
  }, [item, currentQuestionId, conv.project, convIssueId, optionIntent])
  const sending = useRef(false)

  const submitTalk = (payload: Record<string, unknown>) => apiTalk(payload, files, roundTimeoutMs)

  const send = async () => {
    if (busy || sending.current) return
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
    if (replying && !trimmed && !retryUpload) {
      setError('答复需要文字内容，请先输入答复正文')
      return
    }
    sending.current = true
    setBusy(true)
    let phase = replying ? '答复' : devMode ? '工单留言' : '需求讨论'
    try {
      if (replying) {
        // The reply action cannot carry files. When valid attachments are
        // pending, they ride a files-only dev talk comment first; the
        // text itself goes through the reply action exactly once, so
        // neither the attachments nor the reply text is duplicated.
        if (!retryReply && (atts.files.length || validRefs.length)) {
          phase = '附件发送'
          const uploadId = retryUpload ? pendingUpload.requestId : newClientRef()
          const originalHold = retryUpload ? pendingUpload.replyHold : replyHold
          // Saved before the request: a lost receipt retries this exact
          // upload round instead of creating a duplicate one.
          setPendingUpload({ requestId: uploadId, refsJson, files, replyHold: originalHold })
          await submitTalk({
            project: conv.project,
            text: '',
            issue: conv.issue_id,
            attachments: validRefs,
            request_id: uploadId,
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
            onRefresh()
            return
          }
          if (originalHold === null || currentReplyHold.current !== originalHold) {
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
            : { requestId: newClientRef(), kind: 'reply' as const, text: trimmed }
        setIntent(replyIntent)
        phase = '答复'
        await apiPost('/api/actions', {
          project: conv.project,
          issue: conv.issue_id,
          action: 'reply',
          text: trimmed,
          expected_status: 'needs_input',
          request_id: replyIntent.requestId,
        })
      } else {
        const payload: Record<string, unknown> = {
          project: conv.project,
          text: trimmed,
          attachments: validRefs,
        }
        let previousLeadReply: string | null = null
        if (devMode) {
          // Bound dev talk carries the request identity (same text +
          // attachments = same intent); the pre-binding intake talk
          // contract has none and leaves no intent to reconcile.
          payload.issue = conv.issue_id
          const talkIntent =
            retryTalk
              ? intent
              : {
                requestId: newClientRef(), kind: 'talk' as const, scope, text: trimmed, refsJson, files,
                leadReceipt: activeLead ? leadReceipt : null,
              }
          payload.request_id = talkIntent.requestId
          previousLeadReply = talkIntent.leadReceipt
          setIntent(talkIntent)
        } else {
          payload.conversation_id = conv.id
        }
        await submitTalk(payload)
        if (previousLeadReply !== null) setWaitingForLead(previousLeadReply)
      }
      setText('')
      // An unresolved reply only reconciles its original text. Files added
      // afterwards remain available for a separate send.
      if (!retryReply) setAtts({ files: [], refs: [] })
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
        setError(!devMode && unknown
          ? `需求讨论结果未确认。请在原会话记录核对消息和附件。${cause}`
          : `${phase}${unknown ? '结果未确认' : '失败'}。${cause}`)
        if (unknown) onRefresh()
      }
    } finally {
      sending.current = false
      setBusy(false)
    }
  }

  const answerOption = async (questionId: string, optionText: string) => {
    if (busy || !item || !devMode) return
    if (!questionId || item.question_id !== questionId || optionText.trim() === '') return
    if (item.project !== conv.project || item.issue.id !== convIssueId) return
    const pending = activeOptionIntent
    if (pending?.accepted) return
    if (pending && pending.text !== optionText) {
      setOptionError({ questionId, message: '上一次选项答复结果尚未确认，请先重试原选项或改为新答复' })
      return
    }
    const requestId = pending ? pending.requestId : newClientRef()
    const nextIntent = {
      requestId,
      project: item.project,
      issue: item.issue.id,
      questionId,
      text: optionText,
    }
    setOptionError(null)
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
        request_id: requestId,
      })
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
        setOptionError({ questionId, message: conflict })
        onRefresh()
      } else {
        // Unknown outcome (network failure / 503): keep the same request
        // identity so a retry reconciles the original request.
        setOptionError({ questionId, message: err instanceof Error ? err.message : '发送失败，请稍后重试' })
      }
    } finally {
      setBusy(false)
    }
  }

  const confirmDraft = async (reuse?: string) => {
    if (!draft) return
    setError(null)
    setBusy(true)
    try {
      await apiPost('/api/conversations/confirm', {
        conversation_id: conv.id,
        version: draft.view.version,
        ack: draft.view.duplicates?.map((d) => d.id) ?? [],
        ...(reuse ? { reuse } : {}),
      }, { timeoutMs: reuse ? undefined : discussionTimeout(roundTimeoutMs) })
      onRefresh()
    } catch (err) {
      setError(err instanceof Error ? err.message : '确认失败，请稍后重试')
    } finally {
      setBusy(false)
    }
  }

  const startDevelopment = async () => {
    if (!conv.dev_round) return
    setError(null)
    setBusy(true)
    try {
      await apiPost('/api/conversations/start', {
        conversation_id: conv.id,
        round: conv.dev_round,
      }, { timeoutMs: discussionTimeout(roundTimeoutMs) })
      onRefresh()
    } catch (err) {
      setError(err instanceof Error ? err.message : '开始开发失败，请稍后重试')
    } finally {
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
    head: item?.pr?.head,
    ...(actionText ? { text: actionText } : {}),
  })

  const decideBody = async (accept: boolean) => {
    if (!item?.proposal) return
    await submitAction(accept ? 'adopt_body' : 'reject_body', '/api/issues/body', {
      accept,
      digest: item.proposal.id ?? item.proposal.digest,
    })
  }

  return (
    <section aria-label="对话" className="flex h-full min-h-0 flex-col">
      <ChatHeader conv={conv} item={item} modelEnabled={modelEnabled} actionBusy={actionBusy || !!pendingAction} onAction={doAction} />
      <ChatTimeline
        conv={conv}
        item={item}
        onLocate={onLocate}
        issueMessages={issueMessages}
        hideLastDraftText={draft?.isLast ?? false}
        answerBusy={busy}
        optionIntent={activeOptionIntent}
        onAnswerOption={(questionId, option) => void answerOption(questionId, option)}
      />

      <div className="max-h-[55dvh] shrink-0 space-y-2 overflow-y-auto border-t border-line px-4 py-3">
        {draft && (
          <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="draft-card">
            <div className="flex items-center justify-between">
              <h3 className="text-sm font-semibold">草稿 v{draft.view.version}</h3>
              {draft.view.duplicates?.length ? (
                <span className="text-xs text-danger">发现 {draft.view.duplicates.length} 个相似 Issue</span>
              ) : null}
            </div>
            <p className="mt-1 text-sm font-medium">{draft.view.title}</p>
            <details className="mt-1 text-sm">
              <summary className="cursor-pointer text-inkMuted">查看完整契约正文</summary>
              <pre className="mt-1 whitespace-pre-wrap rounded bg-surface p-2 text-xs">{draft.view.body}</pre>
            </details>
            {draft.view.duplicates?.length ? (
              <>
                <ul className="mt-1 space-y-1 text-xs text-inkMuted">
                  {draft.view.duplicates.map((d) => (
                    <li key={d.id}>
                      相似：#{d.id} {d.title}
                      <button type="button" disabled={busy} onClick={() => void confirmDraft(d.id)} className="ml-2 text-accent underline">
                        沿用已有单 #{d.id}
                      </button>
                    </li>
                  ))}
                </ul>
                <label className="mt-1 flex items-center gap-1 text-xs">
                  <input
                    type="checkbox"
                    aria-label="已核对相似 Issue，确认为不同需求"
                    onChange={(e) => {
                      const card = (e.target as HTMLInputElement).closest<HTMLElement>('[data-testid="draft-card"]')
                      if (card) card.dataset.ackChecked = e.target.checked ? '1' : ''
                    }}
                  />
                  已核对以上相似 Issue，确认为不同需求
                </label>
                <DraftConfirmButton ackRequired onConfirm={() => void confirmDraft()} busy={busy} />
              </>
            ) : (
              <DraftConfirmButton onConfirm={() => void confirmDraft()} busy={busy} />
            )}
          </div>
        )}
        {conv.dev_round && !conv.issue_id && !draft && (
          <div className="flex items-center gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm">
            <span>需求看起来已经清楚了。</span>
            <button type="button" disabled={busy} onClick={() => void startDevelopment()} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
              开始开发
            </button>
          </div>
        )}
        {item && (item.status === 'needs_input' || (activeLead && item.question_id)) && (
          <div className="rounded-xl bg-danger/10 px-3 py-2 text-sm text-danger" role="status" data-testid="decision-waiting">
            {item.status === 'needs_input' ? '团队已交回工单。工单正在等待你的答复，答复后等待领取。' : 'Lead 正在等待你的答复。'}
            {item.detail && <p>{item.detail}</p>}
          </div>
        )}
        {item?.proposal && (
          <div className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="decision-proposal">
            <h3 className="text-sm font-semibold">Lead 提议修改 Issue 正文</h3>
            {item.proposal.reason && <p className="mt-1 text-xs text-inkMuted">原因：{item.proposal.reason}</p>}
            <details className="mt-1 text-sm">
              <summary className="cursor-pointer text-inkMuted">查看修改前后的正文</summary>
              <div className="mt-1 grid gap-2 text-xs md:grid-cols-2">
                <pre className="whitespace-pre-wrap rounded bg-surface p-2">{item.issue.body || '（空）'}</pre>
                <pre className="whitespace-pre-wrap rounded bg-surface p-2">{item.proposal.body || ''}</pre>
              </div>
            </details>
            <div className="mt-2 flex gap-2">
              <button type="button" disabled={actionBusy || !!pendingAction} onClick={() => void decideBody(true)} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
                采纳修改
              </button>
              <button type="button" disabled={actionBusy || !!pendingAction} onClick={() => void decideBody(false)} className="rounded-lg border border-line px-3 py-1 text-sm">
                拒绝修改
              </button>
            </div>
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
        {item?.status === 'approval' && item.pr?.head && (
          <div className="rounded-xl bg-ok/10 px-3 py-2 text-sm" data-testid="decision-approve">
            <span className="text-ink">
              交付已就绪，候选 <code className="rounded bg-surface px-1">{item.pr.head.slice(0, 10)}</code>
              {approvalPRUrl && (
                <a href={approvalPRUrl} target="_blank" rel="noopener noreferrer" className="ml-1 text-accent underline">
                  查看 PR
                </a>
              )}
            </span>
            <span className="ml-3">
              <ApproveButton {...approval} project={item.project} issue={item.issue.id} head={item.pr.head} />
            </span>
          </div>
        )}
        {sentAtts && sentAtts.length > 0 && (
          <div className="space-y-1 rounded-xl bg-ok/10 px-3 py-2 text-sm" role="status" data-testid="sent-attachments">
            <div>
              <span className="font-medium">已发送附件：</span>
              {sentAtts.join('、')}
              <span className="text-inkMuted">（已送达，重试不会重复发送）</span>
            </div>
            {replying && text.trim() ? (
              <div data-testid="pending-reply">
                <span className="font-medium">待重试答复：</span>
                {text.trim()}
                <span className="text-inkMuted">（送达结果待确认，重试只核对答复文字）</span>
              </div>
            ) : text.trim() ? (
              <div>其余内容待确认，重试不会重复发送已确认的附件。</div>
            ) : null}
          </div>
        )}
        {activeOptionIntent && (
          <div
            className="flex items-center justify-between rounded-xl bg-accentSoft px-3 py-2 text-sm"
            role="status"
            data-testid={activeOptionIntent.accepted ? 'option-intent-accepted' : 'option-intent-pending'}
          >
            <span>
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
                className="ml-3 shrink-0 rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
              >
                改为新答复
              </button>
            )}
          </div>
        )}
        {(retryTalk || retryReply || retryUpload) && !busy && (
          <div className="flex items-center justify-between rounded-xl bg-accentSoft px-3 py-2 text-sm" role="status" data-testid="intent-pending">
            <span>结果未确认，重试将核对原操作。{retryReply ? '原操作为答复。' : retryUpload ? '原操作为附件发送。' : '原操作为工单留言。'}</span>
            <button
              type="button"
              data-testid="intent-reset"
              onClick={() => {
                setIntent(null)
                setPendingUpload(null)
                setError(null)
              }}
              className="ml-3 shrink-0 rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
            >
              改为新消息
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
        <div id="composer-recipient" className="text-xs text-inkMuted">
          <p className="font-medium text-ink">{recipient.label}</p>
          {recipient.detail && <p>{recipient.detail}</p>}
        </div>
        {activeLead && waitingForLead === leadReceipt && (
          <p role="status" className="text-xs text-inkMuted">已写入工单评论，等待 Lead 回复。</p>
        )}
        <textarea
          aria-label={devMode ? '开发对话输入框' : '需求讨论输入框'}
          aria-describedby="composer-recipient"
          placeholder={replying ? '输入答复…' : recipient.placeholder}
          value={text}
          disabled={busy}
          onChange={(e) => setText(e.target.value)}
          onPaste={(e) => addPastedFiles(e, atts, setAtts, setError)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
              e.preventDefault()
              void send()
            }
          }}
          rows={3}
          className="w-full resize-y rounded-xl border border-line bg-surfaceRaised p-3 text-sm focus:border-accent focus:outline-none"
        />
        <AttachmentEditor value={atts} onChange={setAtts} onError={setError} disabled={busy} />
        <div className="flex justify-end">
          <button
            type="button"
            onClick={() => void send()}
            disabled={busy}
            className="rounded-lg bg-accent px-4 py-1.5 text-sm font-medium text-white hover:opacity-90 disabled:opacity-50"
          >
            {busy ? '发送中…' : '发送'}
          </button>
        </div>
      </div>
    </section>
  )
}

function composerRecipient(devMode: boolean, item: Item | undefined, activeLead: boolean) {
  if (!devMode) return { label: '需求讨论 · 私有', placeholder: '继续描述或补充需求…' }
  if (activeLead) return { label: 'Lead · 同步至工单评论', placeholder: '给 Lead 留言…' }
  if (item?.status === 'needs_input') return { label: '答复 · 同步至工单评论', placeholder: '输入答复…' }

  const detail = item?.progress?.stage === '等待合入' ? '当前在合并队列。留言不会立即暂停合并。' : {
    available: '当前无活跃团队，等待团队领取。',
    starting: '已领取，等待团队启动。',
    blocked: '当前受阻，暂无活跃团队。',
    paused: '工单已暂停。留言不会恢复工单。',
    approval: '当前待批准。留言不会批准交付或暂停合并。',
    closed: '工单已关闭。',
    cancelled: '工单已取消。',
  }[item?.status ?? ''] ?? '当前团队状态待确认。'
  return { label: '工单留言', detail: [detail, item?.detail].filter(Boolean).join(' '), placeholder: '在工单中留言…' }
}

function DraftConfirmButton({ onConfirm, busy, ackRequired }: { onConfirm: () => void; busy: boolean; ackRequired?: boolean }) {
  if (!ackRequired) {
    return (
      <button type="button" disabled={busy} onClick={onConfirm} className="mt-2 rounded-lg bg-accent px-3 py-1.5 text-sm text-white">
        确认建单
      </button>
    )
  }
  return (
    <button
      type="button"
      disabled={busy}
      data-testid="draft-confirm-new"
      onClick={(e) => {
        const card = (e.currentTarget as HTMLElement).closest<HTMLElement>('[data-testid="draft-card"]')
        if (card?.dataset.ackChecked !== '1') {
          e.preventDefault()
          const alert = card?.querySelector('[data-ack-error]')
          if (alert) (alert as HTMLElement).hidden = false
          return
        }
        onConfirm()
      }}
      className="mt-2 rounded-lg bg-accent px-3 py-1.5 text-sm text-white"
    >
      确认新建
    </button>
  )
}

// The unconfirmed, still-confirmable draft of the latest assistant round.
export function pendingDraft(conv: ConvView) {
  if (conv.issue_id) return null
  const list = conv.messages
  const last = list[list.length - 1]
  if (!last || last.role !== 'assistant' || !last.draft_version) return null
  const receipt = conv.confirms?.[last.draft_version]
  if (receipt?.issue_id) return null
  const record = conv.drafts.find((d) => d.version === last.draft_version)
  if (!record) return null
  return { view: record, isLast: true }
}
