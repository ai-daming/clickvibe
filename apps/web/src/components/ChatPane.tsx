import { useCallback, useEffect, useRef, useState, type MutableRefObject } from 'react'
import { ApiError, apiPost, apiTalk } from '../api/client'
import type { ConvView, DraftView, Item, Message, TicketRecordRef, TalkTurn } from '../api/types'
import AttachmentEditor, { addPastedFiles, type AttachmentSet } from './AttachmentEditor'
import { newClientRef } from '../lib/attachments'

import { conflictMessage, outcomeUnknown } from '../lib/writeintent'
import { safeHttpUrl } from '../lib/url'
import type { ApprovalProps } from './ApproveButton'
import ChatHeader from './ChatHeader'
import ChatTimeline, { type BodyTabHint } from './ChatTimeline'
import { canResumeItem, currentQuestionText, issueNotice, itemWaitId, scopedChatItem, type DetailReadTracker } from './chatIssueState'
import { createBodyDecisionStore, type BodyDecisionStore } from './bodyDecisionStore'
import SafeMarkdown from './SafeMarkdown'
import { useBodyDecision } from './useBodyDecision'
import { draftKey, pendingDraft, pendingTalk, useIntakeOperation } from './intakeOperation'
import { ActiveScopeCard, StartGroupCard } from './ScopeCards957'
import { authorizedStartRound, type ItemLookup } from './scopeGroups957'
import type { OpsLocateTarget } from './ops/contracts'
import WishingTurtle from './WishingTurtle'

export { devDividerApplies, devDividerIndex } from './ChatTimeline'
export { pendingDraft } from './intakeOperation'

// A removable quote pointing at one specific ticket record (#953). The
// workspace passes it when the user asks from a ticket detail; the
// composer renders it as a removable chip and sends it as the talk
// request's `record` field. The main input never becomes a public
// comment: quote or not, ordinary sends go to the conversation's
// assistant only.
export interface ComposerQuote {
  ref: TicketRecordRef
  label: string
}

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
  // #957: the host's authoritative per-(project+issue) ticket snapshot
  // (Workspace itemFacts); start-group items join live issue status by
  // actual issue ID only — no independent polling or status source.
  itemFor?: ItemLookup
  // #953: quote carried from a ticket detail ("就此提问"). Rendered as a
  // removable chip; removal is local, and onQuoteRemove lets the workspace
  // clear its own copy so the quote does not reappear on return.
  quote?: ComposerQuote | null
  onQuoteRemove?: () => void
  // #953: the timeline's internal scroll container, for per-conversation
  // scroll position restore by the workspace.
  scrollContainerRef?: MutableRefObject<HTMLDivElement | null>
  // #1145: the standalone (project+issue) ticket work page is the only
  // surface that mounts ticket execution UI (discussion stream, Canvas,
  // delivery approval, ticket actions). A requirements conversation —
  // even a legacy one that carries issue_id/issues — stays pure Intake.
  standalone?: boolean
}

// DetailText renders one server notice line with any http(s) URL turned
// into a direct link (the #1100 manual-open entry points at the host's PR
// creation page). safeHttpUrl is the same boundary used for pr.url; every
// other text stays verbatim.
function DetailText({ text }: { text: string }) {
  const parts = text.split(/(https?:\/\/[^\s，。；、）)>]+)/g)
  return (
    <p className="whitespace-pre-wrap break-words">
      {parts.map((part, index) => {
        const href = /^https?:\/\//i.test(part) ? safeHttpUrl(part) : null
        return href
          ? <a key={index} href={href} target="_blank" rel="noopener noreferrer" className="text-accent underline break-all">{part}</a>
          : part
      })}
    </p>
  )
}

export default function ChatPane(props: Props) {
  const [localBodyDecisions] = useState(createBodyDecisionStore)
  const { conv, item } = props
  const issue = props.standalone ? conv.issue_id ?? '' : ''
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

function ConversationPane({ conv, issueMessages, item, bodyItem, modelEnabled, roundTimeoutMs, onLocate, detailRead, bodyDecisionStore, readIntakeSnapshot, bodyTabHint, targetBranch, onOpenProjectRules, onOpenIssue, itemFor, standalone, quote: quoteProp, onQuoteRemove, scrollContainerRef, ...approval }: Props) {
  const { actionBusy, onActionBusyChange, onConflict, onRefresh } = approval
  // #1145: devMode (the ticket execution form) exists only on the
  // standalone (project+issue) ticket work page. A requirements
  // conversation never switches into it, whatever associations it carries.
  const devMode = !!standalone && !!conv.issue_id
  // #1145: the standalone ticket work page keeps its own pending write and
  // draft, keyed by exact (project, issue), so it can never share or replay
  // the requirements conversation's private input or route.
  const operationScope = devMode ? `issue:${conv.project}#${conv.issue_id}` : undefined
  // #1145/#999: a requirements conversation keeps its conversation-addressed
  // talk route even after binding (conversation_id, never issue); the
  // standalone ticket work page sends on the independent (project, issue)
  // ticket channel below.
  const [text, setText] = useState(() => pendingTalk(conv, operationScope)?.text ?? '')
  const [atts, setAtts] = useState<AttachmentSet>(() => {
    const talk = pendingTalk(conv, operationScope)
    return { files: talk?.files.map((file) => ({ file })) ?? [], refs: talk?.refs ?? [] }
  })
  // The removable quote: owned by the composer once mounted, initialized
  // from the workspace prop or an unsent pending talk that carried one.
  const [quote, setQuote] = useState<ComposerQuote | null>(() => {
    const pending = pendingTalk(conv, operationScope)
    if (pending?.record) return { ref: pending.record, label: pending.quoteLabel ?? quoteLabel(pending.record) }
    return quoteProp ?? null
  })
  useEffect(() => {
    // A newly passed quote (different ticket detail entry) replaces the
    // chip; an already-removed quote stays removed only until the
    // workspace itself clears it via onQuoteRemove.
    if (quoteProp) setQuote((current) => (current?.ref === quoteProp.ref ? current : quoteProp))
  }, [quoteProp])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [actionError, setActionError] = useState<string | null>(null)
  const [pendingAction, setPendingAction] = useState<{ action: string; requestId: string } | null>(null)
  // Explicit answer intent (#950): only an explicit gesture (option click
  // or 「答复问题」) answers a live question; ordinary sends always go to
  // the conversation thread. An unknown outcome keeps the same request id
  // so the server reconciles the retry into at most one effect.
  const [intent, setIntent] = useState<{
    requestId: string
    text: string
    waitId: string
    status: string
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

  const draft = pendingDraft(conv)
  const clearComposer = useCallback(() => {
    setText('')
    setAtts({ files: [], refs: [] })
    setQuote(null)
    onQuoteRemove?.()
  }, [onQuoteRemove])
  const intake = useIntakeOperation(conv, roundTimeoutMs, onRefresh, readIntakeSnapshot, clearComposer, operationScope)
  const composerDisabled = busy || intake.running ||
    (!!intake.pending && !['settled', 'received'].includes(intake.pending.state))
  // A pending explicit answer is a reconciliation, not a fresh send: the
  // primary button (and the shortcut) must say so instead of hiding an
  // old-answer retry behind 「发送」.
  const trimmed = text.trim()
  const rows = atts.refs.map((r) => ({ name: r.name.trim(), ref: r.ref.trim() }))
  const validRefs = rows.filter((r) => r.name && r.ref)
  const files = atts.files.map((f) => f.file)
  const retryReply = !!intent && intent.text === trimmed
  const waitId = itemWaitId(item)
  const currentQuestionId = item?.question_id ?? ''
  const convIssueId = conv.issue_id ?? ''
  const discussionMessages = Array.isArray(issueMessages) ? issueMessages : devMode ? conv.messages : []
  const currentLiveQuestion = currentQuestionText(item, discussionMessages)
  const resultNotice = issueNotice(item, discussionMessages)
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

  const updateAttachments = (next: AttachmentSet) => setAtts(next)

  const send = async () => {
    if (composerDisabled || sending.current || optionSending.current) return
    // #953: the main input only ever reaches the conversation's assistant.
    // A pending unresolved answer keeps its own explicit reconciliation
    // entry (the banner's 「核对原答复」 button); a send whose text happens
    // to coincide with that answer is still an ordinary follow-up and
    // never turns into a reply — its attachments stay on the talk path.
    setError(null)
    for (let i = 0; i < rows.length; i++) {
      if (!!rows[i].name !== !!rows[i].ref) {
        setError(`第 ${i + 1} 条引用的名称与地址必须同时填写`)
        return
      }
    }
    const composerQuote = devMode ? null : quote
    if (!trimmed && !atts.files.length && !validRefs.length && !composerQuote) {
      setError('请输入消息或添加附件')
      return
    }
    sending.current = true
    setBusy(true)
    try {
      await intake.send(text, files, atts.refs, composerQuote?.ref, composerQuote?.label, async () => {
        if (devMode) {
          // #1145: the standalone ticket work page writes its message to
          // the ticket's own channel by exact (project, issue) — never as
          // a requirements conversation turn.
          await apiTalk<TalkTurn>({
            project: conv.project,
            issue: convIssueId,
            text: trimmed,
            attachments: validRefs,
          }, files)
          return
        }
        const turn = await apiTalk<TalkTurn>({
          project: conv.project,
          conversation_id: conv.id,
          text: trimmed,
          attachments: validRefs,
          ...(composerQuote ? { record: composerQuote.ref } : {}),
        }, files, roundTimeoutMs)
        // A 2xx without the expected conversation receipt is not a definite
        // failure: the write may already be journaled, so it follows the
        // unknown-outcome path (#953) instead of unlocking a resend.
        if (turn?.conversation_id !== conv.id) throw new ApiError(200, '未收到原会话回执')
      })
      return
    } finally {
      sending.current = false
      setBusy(false)
    }
  }

  const sendAnswer = async () => {
    // An unresolved original answer reconciles even after the question it
    // answered disappeared; a fresh gesture needs the live question (#950).
    if (!devMode || composerDisabled || sending.current || optionSending.current || (!currentLiveQuestion && !retryReply)) return
    setError(null)
    if (!trimmed) {
      setError('答复需要文字内容，请先输入答复正文')
      return
    }
    if (atts.files.length || validRefs.length) {
      setError('答复只发送文字。附件请先点「发送」进入原会话，再答复问题。')
      return
    }
    sending.current = true
    setBusy(true)
    try {
      const replyIntent = retryReply
        ? intent!
        : { requestId: newClientRef(), text: trimmed, waitId, status: item?.status ?? '' }
      setIntent(replyIntent)
      await apiPost('/api/actions', {
        project: conv.project,
        issue: conv.issue_id,
        action: 'reply',
        text: trimmed,
        expected_status: replyIntent.status,
        expected_wait_id: replyIntent.waitId,
        request_id: replyIntent.requestId,
      })
      setText('')
      setIntent(null)
      onRefresh()
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // 409: the ticket moved while this operation was in flight. The
        // body is never echoed; the intent is kept only for a definite
        // rejection it is dropped, the ticket refreshed.
        setIntent(null)
        setError(`答复失败。${conflict}`)
        onRefresh()
      } else {
        // Failure keeps the typed text and the request identity untouched
        // for a reconciled retry.
        const unknown = outcomeUnknown(err)
        const cause = err instanceof Error ? err.message : '发送失败'
        if (!unknown) setIntent(null)
        setError(`答复${unknown ? '结果未确认' : '失败'}。${cause}`)
        if (unknown) onRefresh()
      }
    } finally {
      sending.current = false
      setBusy(false)
    }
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
    scope: devMode
      ? bodyItem
        ? { project: bodyItem.project, issue: bodyItem.issue.id }
        : { project: conv.project, issue: conv.issue_id as string }
      : null,
    store: bodyDecisionStore!,
    actionBusy,
    onActionBusyChange,
    onRefresh,
    detailRead,
  })

  // Issue #957: the exact executable capability is the Connector's own
  // fact — a non-paused active scope whose round is still the
  // conversation's live DevRound token. Start and retry use that one
  // authorized round. The retryable group is the latest group of that round
  // while it is not done: Connector StartDevelopment resumes a running
  // group by facts without resubmitting, and re-authorizes a failed group
  // (pre-write conflict) as a fresh revision/group under the same token.
  // Paused, consumed or superseded groups stay read-only. Only that exact
  // group offers the retry action, so a round has exactly one action entry.
  const authorizedRound = authorizedStartRound(conv)
  const currentRoundGroup = authorizedRound
    ? [...(conv.start_groups ?? [])].reverse().find((g) => g.round === authorizedRound)
    : undefined
  const recoverGroup = currentRoundGroup && currentRoundGroup.phase !== 'done' ? currentRoundGroup : undefined

  const actionsDisabled = actionBusy || !!pendingAction || bodyDecision.busy

  return (
    <section aria-label="对话" className="flex h-full min-h-0 flex-col">
      <ChatHeader conv={conv} item={item} standalone={devMode} modelEnabled={modelEnabled} actionBusy={actionsDisabled} onAction={doAction} onOpenIssue={onOpenIssue} />
      <ChatTimeline
        conv={conv}
        round={intake.liveRound ?? conv.round}
        item={item}
        bodyItem={bodyItem}
        standalone={devMode}
        onLocate={onLocate}
        issueMessages={devMode ? issueMessages : null}
        hideLastDraftText={draft?.isLast ?? false}
        approvalProps={approval}
        targetBranch={targetBranch}
        onOpenProjectRules={onOpenProjectRules}
        answerBusy={busy}
        optionIntent={activeOptionIntent}
        onAnswerOption={(questionId, option) => void answerOption(questionId, option)}
        bodyDecision={bodyDecision}
        bodyTabHint={bodyTabHint}
        flowScrollRef={scrollContainerRef}
      />

      <div className="max-h-[55dvh] shrink-0 space-y-2 overflow-y-auto border-t border-line px-4 py-3">
        {!devMode && draft && (
          <DraftCard key={draftKey(draft.view)} draft={draft.view} locked={intake.running || !!intake.pending} modelEnabled={modelEnabled}
            onConfirm={(reuse) => void intake.decide({
              kind: 'confirm', version: draft.view.version, draftKey: draftKey(draft.view),
              ack: draft.view.duplicates?.map((d) => d.id) ?? [], reuse,
            })}
          />
        )}
        {!devMode && conv.delivery_summaries && conv.delivery_summaries.length > 0 && (
          <div className="space-y-2" data-testid="delivery-summaries">
            {conv.delivery_summaries.map((summary) => (
              <section key={summary.group_id}
                className="space-y-1 rounded-xl bg-surfaceRaised px-3 py-2 text-sm ring-1 ring-line"
                data-testid="delivery-summary" data-group-id={summary.group_id} data-version={summary.version}>
                {/* #958: the server-rendered summary text verbatim, through
                    the same markdown renderer as every message (SafeMarkdown,
                    no raw HTML) so the evidence anchors are ordinary
                    clickable links; the client never recomputes facts. The
                    text updates through the conversation refresh that
                    already feeds conv.delivery_summaries (ConvView). */}
                <SafeMarkdown text={summary.text} />
              </section>
            ))}
          </div>
        )}
        {!devMode && conv.start_groups && conv.start_groups.length > 0 && (
          <div className="space-y-2" data-testid="start-groups">
            {conv.start_groups.map((group) => (
              <StartGroupCard
                key={group.id}
                group={group}
                project={conv.project}
                itemFor={itemFor}
                resumable={group.id === recoverGroup?.id}
                disabled={!modelEnabled || intake.running || !!intake.pending}
                onResume={() => void intake.decide({ kind: 'start', round: group.round })}
                onOpenIssue={onOpenIssue}
              />
            ))}
          </div>
        )}
        {!devMode && conv.active_scope && !draft && (
          <ActiveScopeCard
            active={conv.active_scope}
            authorized={!!authorizedRound}
            disabled={!modelEnabled || intake.running || !!intake.pending}
            resuming={!!recoverGroup}
            onStart={() => {
              if (authorizedRound) void intake.decide({ kind: 'start', round: authorizedRound })
            }}
          />
        )}
        {!devMode && !conv.active_scope && conv.dev_round && !draft && (
          <div className="flex flex-wrap items-center gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm">
            <span>需求看起来已经清楚了。</span>
            <button type="button" data-testid="start-development" disabled={!modelEnabled || intake.running || !!intake.pending} onClick={() => void intake.decide({ kind: 'start', round: conv.dev_round! })} className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50">
              开始开发
            </button>
          </div>
        )}
        {devMode && resultNotice && (
          <div className="space-y-1 rounded-xl bg-surfaceRaised px-3 py-2 text-sm ring-1 ring-line" role="status" data-testid={resultNotice.question ? 'decision-waiting' : 'decision-result'}>
            <div className="flex items-center justify-between gap-2">
              <p className="font-medium">{resultNotice.title}</p>
              {canResumeItem(item) && (
                <button
                  key={JSON.stringify([item?.status, item?.pr?.head, waitId])}
                  type="button"
                  disabled={actionsDisabled}
                  onClick={() => void doAction('resume')}
                  className="shrink-0 rounded-lg bg-accent px-3 py-1.5 font-medium text-white disabled:opacity-50"
                >
                  恢复工单
                </button>
              )}
            </div>
            {resultNotice.question && <p className="whitespace-pre-wrap break-words">{resultNotice.question}</p>}
            {resultNotice.detail && <DetailText text={resultNotice.detail} />}
            {resultNotice.next && <p className="text-inkMuted">{resultNotice.next}</p>}
          </div>
        )}
        {devMode && actionError && (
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
        {devMode && activeOptionIntent && (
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
        {devMode && intent && !busy && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl bg-accentSoft px-3 py-2 text-sm" role="status" data-testid="intent-pending">
            <span className="min-w-0 break-words">答复「{intent.text}」结果未确认。重试将核对原答复操作（原请求 ID、原等待身份）；普通发送不受影响，仍进入原会话。</span>
            <span className="ml-auto flex shrink-0 items-center gap-2">
              <button
                type="button"
                data-testid="intent-retry"
                onClick={() => void sendAnswer()}
                className="rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
              >
                核对原答复
              </button>
              <button
                type="button"
                data-testid="intent-reset"
                onClick={() => {
                  setIntent(null)
                  setError(null)
                }}
                className="rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
              >
                改为新消息
              </button>
            </span>
          </div>
        )}
        {error && (
          <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            {error}
          </div>
        )}
        {devMode && optionErrorText && (
          <div role="alert" className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
            {optionErrorText}
          </div>
        )}
        {devMode && optionNotice && (
          <div role="status" data-testid="option-stale-notice" className="rounded-xl bg-accentSoft px-3 py-2 text-sm break-words">
            {optionNotice.kind === 'answered'
              ? currentQuestionId
                ? `已提交选项答复「${optionNotice.text}」，原问题已刷新；未向新问题提交，请核对当前问题后再答复。`
                : `已提交选项答复「${optionNotice.text}」，原问题已刷新。`
              : '原问题已变更或已回答，已刷新原问题，未向新问题提交。请核对当前问题后再答复。'}
          </div>
        )}
        {!devMode && !modelEnabled && (
          <p className="rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger" role="alert">
            需求讨论暂时不可用（讨论服务或模型未启用）。已有工单仍可查看，工单操作与明确留言仍可用。
          </p>
        )}
        {intake.notice && <p role="status" className="break-words text-sm">{intake.notice}</p>}
        {intake.running && !intake.pending && (
          <p className="text-sm text-inkMuted" role="status">
            原会话正在处理本轮讨论。 <button type="button" className="text-accent underline" onClick={onRefresh}>刷新原会话</button>
          </p>
        )}
        {intake.pending?.state === 'writing' && <p className="break-words text-sm" role="status">{intake.pending.message}</p>}
        {intake.pending && intake.pending.state !== 'writing' && (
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
        <div id="composer-recipient" className="text-xs text-inkMuted">
          <WishingTurtle />
          {devMode ? (
            <>
              <p className="font-medium text-ink">工单消息 · 公开</p>
              <p>发送写入该工单评论，供 Lead/Team 查看；需求讨论请回到对应需求会话。</p>
            </>
          ) : (
            <p className="font-medium text-ink">需求讨论 · 私有</p>
          )}
        </div>
        {!devMode && quote && (
          <div className="flex items-center justify-between gap-2 rounded-lg bg-surfaceRaised px-3 py-1.5 text-xs ring-1 ring-line" data-testid="composer-quote" role="group" aria-label="引用的工单记录">
            <span className="min-w-0 break-words">
              <span className="font-medium">引用：</span>
              {quote.label}
            </span>
            <button
              type="button"
              data-testid="composer-quote-remove"
              aria-label="移除引用"
              onClick={() => {
                setQuote(null)
                onQuoteRemove?.()
              }}
              className="shrink-0 rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface"
            >
              移除
            </button>
          </div>
        )}
        <textarea
          aria-label="需求讨论输入框"
          aria-describedby="composer-recipient"
          placeholder={devMode ? '给工单团队留言…' : '继续描述或补充需求…'}
          value={text}
          disabled={composerDisabled}
          onChange={(e) => setText(e.target.value)}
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
          {devMode && currentLiveQuestion && (
            <button
              type="button"
              data-testid="send-answer"
              disabled={composerDisabled}
              onClick={() => void sendAnswer()}
              className="rounded-lg border border-accent px-4 py-1.5 text-sm font-medium text-accent hover:bg-accentSoft disabled:opacity-50"
            >
              答复问题
            </button>
          )}
          <button
            type="button"
            onClick={() => void send()}
            disabled={composerDisabled || (!devMode && !modelEnabled)}
            title={!devMode && !modelEnabled ? '讨论服务或模型未启用' : undefined}
            className="rounded-lg bg-accent px-4 py-1.5 text-sm font-medium text-white hover:opacity-90 disabled:opacity-50"
          >
            {busy
              ? '发送中…'
              : intake.pending?.state === 'writing' && intake.pending.operation.kind === 'talk'
                ? '发送中…'
                : '发送'}
          </button>
        </div>
      </div>
    </section>
  )
}

// Human-readable locator summary for a ticket record reference.
export function quoteLabel(ref: TicketRecordRef): string {
  const issue = `Issue #${ref.issue_id}`
  if (ref.comment_id) return `${issue} · 评论`
  if (ref.event_id) return `${issue} · 团队事件`
  if (ref.commit_oid) return `${issue} · 提交 ${ref.commit_oid.slice(0, 8)}`
  if (ref.question_id) return `${issue} · 待办问题`
  if (ref.todo_id) return `${issue} · 待办`
  return issue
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
