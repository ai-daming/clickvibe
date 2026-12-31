import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState, type MutableRefObject } from 'react'
import type { ConvView, Item, Message } from '../api/types'
import { formatTime, mergeTimeline, roleName } from '../lib/derive'
import ChatIssueBody, { type BodyDecisionView } from './ChatIssueBody'
import DeliveryApprovalCard, { isDeliveryPhase } from './DeliveryApprovalCard'
import { chatIssueStatus, currentQuestion, isReviewing, scopedChatItem } from './chatIssueState'
import CollabView from './CollabView'
import MaterialView from './MaterialView'
import type { ApprovalProps } from './ApproveButton'
import type { OpsLocateTarget } from './ops/contracts'
import { dependencyRefs, waitingRefs, waitNextLabel, waitNextText } from './ops/overviewModel'
import SafeMarkdown from './SafeMarkdown'
import { recommendedLabel, recommendedOf } from '../lib/recommended'

export interface BodyTabHint {
  tab: 'body'
  nonce: number
}

interface Props {
  conv: ConvView
  item?: Item
  bodyItem?: Item
  onLocate?: (target: OpsLocateTarget) => void
  issueMessages?: Message[] | null
  hideLastDraftText: boolean
  // Approve action plumbing passed through from ChatPane; the delivery
  // approval card in the execution timeline is the single approve entry.
  approvalProps?: ApprovalProps
  targetBranch?: string
  // #847: entry from the approval card to the project's rules/config page.
  onOpenProjectRules?: () => void
  bodyDecision?: BodyDecisionView
  round?: ConvView['round']
  // #1145: the tabbed ticket surface (execution stream, collab records,
  // ticket body) and its execution cards exist only on the standalone
  // (project+issue) ticket work page; a requirements conversation always
  // renders the plain requirements flow.
  standalone?: boolean
  bodyTabHint?: BodyTabHint | null
  answerBusy?: boolean
  optionIntent?: { text: string; accepted?: boolean } | null
  onAnswerOption?: (questionId: string, option: string) => void
  // #953: shared handle on the flow's scroll container so the workspace
  // can save/restore the per-conversation scroll position.
  flowScrollRef?: MutableRefObject<HTMLDivElement | null>
}

const tabs = ['执行动态', '协作记录', '工单正文']

export default function ChatTimeline(props: Props) {
  const { conv, standalone } = props
  // #1145: a conversation never re-keys into the ticket timeline; only the
  // standalone (project+issue) page binds the timeline to the issue.
  const key = JSON.stringify([conv.project, standalone ? conv.issue_id ?? '' : '', standalone ? '' : conv.id])
  return <Thread key={key} {...props} />
}

function Thread({ conv, item: candidate, bodyItem: candidateBody, onLocate, issueMessages, hideLastDraftText, approvalProps, targetBranch, onOpenProjectRules, round = conv.round, bodyDecision, bodyTabHint, answerBusy, optionIntent, onAnswerOption, flowScrollRef, standalone }: Props) {
  const scrollRef = useRef<HTMLDivElement | null>(null)
  const originRef = useRef<HTMLDivElement>(null)
  const stuckToBottom = useRef(true)
  const tablist = useRef<HTMLDivElement>(null)
  const panelID = useId()
  const [tab, setTab] = useState(0)
  useEffect(() => {
    if (bodyTabHint?.tab === 'body') setTab(2)
  }, [bodyTabHint])
  const item = standalone ? scopedChatItem(conv, candidate) : undefined
  const currentQuestionId = item?.question_id ?? ''
  const bodyItem = standalone ? scopedChatItem(conv, candidateBody ?? candidate) : undefined
  const timeline = mergeTimeline(conv.messages, standalone ? issueMessages : null)
  // #1145: the 已创建/已沿用 Issue divider stays even on a pure requirements
  // conversation — it is the message-flow read-only record of the ticket
  // the conversation produced; only the execution narration needs the
  // standalone page.
  const origin = issueOrigin(conv, item, timeline)
  const transitions = timeline.map((message) => transitionLabel(message, conv.issue_id))
  const currentStart = runStart(item, timeline, transitions)
  const hasHistory = conv.kind === 'web' && !!origin && timeline.slice(0, origin.index).some((message) =>
    message.role === 'assistant' || (!!origin.at && message.role === 'user'),
  )
  const reviewing = isReviewing(item)
  const waiting = item && !['running', 'closed', 'cancelled'].includes(item.status)
  const fact = item && !item.wait_kind && item.status !== 'blocked' ? item.result : undefined
  const question = currentQuestion(item)
  const reason = waiting
    ? [question, fact?.detail && fact.detail !== question ? fact.detail : ''].filter(Boolean).join(' ')
      || item.detail || item.progress?.pulse || ''
    : ''
  const waitNext = item && waitNextText(item)
  const hasDependencies = !!item && (dependencyRefs(item).length > 0 || waitingRefs(item).length > 0)

  const changeTab = (index: number) => {
    setTab(index)
    tablist.current?.querySelectorAll('button')[index]?.focus()
  }

  // Entering a pending approval brings the delivery card at the top of the
  // execution flow into the first screen, even with a long history behind
  // it. Ordinary chat keeps following the newest message.
  const approvalAnchor = item?.status === 'approval'
    ? `${item.project}#${item.issue.id}:${item.pr?.head ?? ''}:${item.pr?.base ?? ''}`
    : null
  const shownApproval = useRef<string | null>(null)
  useLayoutEffect(() => {
    if (tab !== 0) return
    const el = scrollRef.current
    if (!el) return
    if (approvalAnchor && shownApproval.current !== approvalAnchor) {
      shownApproval.current = approvalAnchor
      stuckToBottom.current = false
      el.scrollTop = 0
      return
    }
    shownApproval.current = approvalAnchor
    if (stuckToBottom.current) el.scrollTop = el.scrollHeight
  }, [conv.messages, issueMessages, origin?.at, currentStart?.at, round, tab, approvalAnchor])

  const flow = (
    <div
      ref={(el) => {
        scrollRef.current = el
        if (flowScrollRef) flowScrollRef.current = el
      }}
      data-testid="chat-flow"
      onScroll={(e) => {
        const el = e.currentTarget
        stuckToBottom.current = el.scrollTop + el.clientHeight >= el.scrollHeight - 24
      }}
      className="min-h-0 flex-1 space-y-3 overflow-y-auto px-4 py-3"
    >
      {item && isDeliveryPhase(item) && approvalProps && (
        <DeliveryApprovalCard item={item} {...approvalProps} targetBranch={targetBranch} onOpenReview={conv.issue_id ? () => changeTab(1) : undefined} onOpenProjectRules={onOpenProjectRules} />
      )}
      {(reviewing || waiting || hasDependencies) && (
        <section className="space-y-1 rounded-lg border border-line p-3 text-sm" aria-label="当前执行状态">
          {reviewing && <div className="flex flex-wrap items-baseline justify-between gap-x-2 gap-y-1">
            <strong>独立评审中</strong>
            <button type="button" onClick={() => changeTab(1)} className="text-xs text-accent underline">查看审查记录</button>
          </div>}
          {reviewing && item?.progress?.pulse && <p className="text-inkMuted">{item.progress.pulse}</p>}
          {waiting && <strong>{chatIssueStatus(item)}</strong>}
          {reason && <p className="whitespace-pre-wrap break-words text-inkMuted">{reason}</p>}
          {item && waitNext && <p className="text-xs text-inkMuted">{waitNextLabel(item)} {waitNext}</p>}
          {hasDependencies && <button type="button" onClick={() => changeTab(2)} className="text-xs text-accent underline">查看依赖</button>}
        </section>
      )}
      {timeline.map((m, i) => {
        const hideText = hideLastDraftText && i === timeline.length - 1 && !m.attachments?.length
        const messageQuestionId = m.role === 'lead' ? m.request_id ?? '' : ''
        const options =
          standalone && conv.issue_id && currentQuestionId && messageQuestionId === currentQuestionId && Array.isArray(m.options)
            ? m.options.filter((o) => typeof o === 'string' && o.trim() !== '')
            : []
        // #1065: the recommendation only renders on the live bound question,
        // and only when it names one of that question's offered options.
        const recommended = options.length > 0 ? recommendedOf(m, options) : ''
        return (
          <div key={i} ref={i === 0 ? originRef : undefined} tabIndex={i === 0 && hasHistory ? -1 : undefined}>
            {origin?.index === i && <Divider label={origin.label} at={origin.at} testId="issue-divider" />}
            {currentStart?.index === i && <Divider label="本段执行开始" at={currentStart.at} />}
            <TimelineMessage
              convID={conv.id}
              message={m}
              transition={transitions[i]}
              hideText={hideText}
              questionId={messageQuestionId}
              options={options}
              recommendedOption={recommended}
              answerBusy={answerBusy}
              optionIntent={optionIntent}
              onAnswerOption={onAnswerOption}
            />
          </div>
        )
      })}
      {origin?.index === timeline.length && <Divider label={origin.label} at={origin.at} testId="issue-divider" />}
      {currentStart?.index === timeline.length && <Divider label="本段执行开始" at={currentStart.at} />}
      <RoundStream round={round} />
    </div>
  )

  const issue = standalone ? conv.issue_id : undefined
  if (!issue) return flow
  return (
    <>
      <div
        ref={tablist}
        role="tablist"
        aria-label="工单内容"
        className="flex shrink-0 gap-3 border-b border-line px-4 sm:gap-5"
        onKeyDown={(event) => {
          const target = {
            ArrowLeft: (tab + tabs.length - 1) % tabs.length,
            ArrowRight: (tab + 1) % tabs.length,
            Home: 0,
            End: tabs.length - 1,
          }[event.key]
          if (target === undefined) return
          event.preventDefault()
          changeTab(target)
        }}
      >
        {tabs.map((label, index) => (
          <button
            key={label}
            id={`${panelID}-tab-${index}`}
            type="button"
            role="tab"
            aria-selected={tab === index}
            aria-controls={`${panelID}-panel-${index}`}
            tabIndex={tab === index ? 0 : -1}
            onClick={() => setTab(index)}
            className={`whitespace-nowrap border-b-2 px-1 py-2 text-sm ${tab === index ? 'border-accent font-semibold text-accent' : 'border-transparent text-inkMuted hover:text-ink'}`}
          >
            {label}
          </button>
        ))}
      </div>
      {tabs.map((label, index) => (
        <div
          key={label}
          id={`${panelID}-panel-${index}`}
          role="tabpanel"
          aria-labelledby={`${panelID}-tab-${index}`}
          tabIndex={tab === index ? 0 : undefined}
          className={tab !== index ? 'hidden' : index === 0 ? 'flex min-h-0 flex-1 flex-col' : 'min-h-0 flex-1 space-y-3 overflow-y-auto px-4 py-3 text-sm'}
          hidden={tab !== index}
        >
          {index === 0 && <>
            {hasHistory && (
              <button type="button" className="shrink-0 self-start px-4 pt-2 text-xs text-accent underline" onClick={() => {
                stuckToBottom.current = false
                originRef.current?.scrollIntoView?.({ block: 'start', inline: 'nearest' })
                originRef.current?.focus({ preventScroll: true })
              }}>回看原讨论</button>
            )}
            {flow}
          </>}
          {index === 1 && tab === index && <CollabView project={conv.project} issue={issue} onLocate={onLocate} />}
          {index === 2 && tab === index && <ChatIssueBody item={bodyItem} issueUrl={conv.issue_url} decision={bodyDecision} />}
        </div>
      ))}
    </>
  )
}

function TimelineMessage({
  convID, message, transition, hideText, questionId, options = [], recommendedOption = '', answerBusy, optionIntent, onAnswerOption,
}: {
  convID: string
  message: Message
  transition?: string
  hideText: boolean
  questionId?: string
  options?: string[]
  recommendedOption?: string
  answerBusy?: boolean
  optionIntent?: { text: string; accepted?: boolean } | null
  onAnswerOption?: (questionId: string, option: string) => void
}) {
  const time = formatTime(message.at)
  const header = (
    <div className="mb-0.5 flex flex-wrap items-baseline gap-x-2 text-xs text-inkMuted">
      <span className="font-medium">{transition || roleName(message.role)}</span>
      {time && <time dateTime={message.at}>{time}</time>}
    </div>
  )
  return (
    <div
      className={transition
        ? 'border-y border-line px-3 py-2 text-xs text-inkMuted'
        : `msg msg-${message.role} rounded-lg px-3 py-2 text-sm ${message.role === 'user' ? 'bg-accentSoft' : 'bg-surfaceRaised'}`}
      data-testid={transition ? 'thread-transition' : undefined}
    >
      {header}
      {!hideText && <SafeMarkdown text={message.text} />}
      {message.record && (
        <div data-testid="message-record" className="mt-1 text-xs text-inkMuted">
          引用工单记录：{recordLabel(message.record)}
        </div>
      )}
      {(message.attachments ?? []).map((attachment, index) =>
        <MaterialView key={JSON.stringify([attachment.id, attachment.ref, index])} convID={convID} a={attachment} />,
      )}
      {options.length > 0 && (
        <div className="mt-2 flex min-w-0 flex-wrap gap-2" role="group" aria-label="选择答复" data-testid="question-options">
          {options.map((option, index) => (
            <button
              key={index}
              type="button"
              data-testid="question-option"
              disabled={
                answerBusy ||
                !!optionIntent?.accepted ||
                (!!optionIntent && optionIntent.text !== option)
              }
              onClick={() => questionId && onAnswerOption?.(questionId, option)}
              className="min-h-8 max-w-full whitespace-normal break-words rounded-lg border border-accent bg-surface px-3 py-1.5 text-left text-sm text-accent hover:bg-accentSoft disabled:opacity-50"
            >
              {option === recommendedOption ? `${recommendedLabel} · ${option}` : option}
            </button>
          ))}
        </div>
      )}
    </div>
  )
}

function confirmationTime(conv: ConvView): string | undefined {
  return Object.values(conv.confirms ?? {}).reduce<string | undefined>((latest, receipt) => {
    const time = Date.parse(receipt.at)
    return receipt.issue_id === conv.issue_id && Number.isFinite(time) && (!latest || time > Date.parse(latest))
      ? receipt.at
      : latest
  }, undefined)
}

function indexAt(messages: Message[], at: string | undefined, after = false): number {
  if (!at) return messages.length
  const time = Date.parse(at)
  const index = messages.findIndex((message) => {
    const messageTime = Date.parse(message.at)
    return after ? messageTime > time : messageTime >= time
  })
  return index < 0 ? messages.length : index
}

export function devDividerIndex(conv: ConvView, messages: Message[]): number {
  return indexAt(messages, confirmationTime(conv), true)
}

export function devDividerApplies(conv: ConvView, messages: Message[], index: number): boolean {
  return index === devDividerIndex(conv, messages)
}

function issueOrigin(conv: ConvView, item: Item | undefined, messages: Message[]) {
  if (!conv.issue_id) return
  const label = `${conv.reused ? '已沿用' : '已创建'} Issue #${conv.issue_id}`
  const confirmedAt = confirmationTime(conv)
  // A reused conversation's receipt dates the binding, not the source issue's creation.
  if (confirmedAt) return { label, index: indexAt(messages, confirmedAt, true), at: confirmedAt }
  const noticeIndex = messages.findIndex((m) => m.role === 'server' && m.text.startsWith(label + '。') && formatTime(m.at))
  if (noticeIndex >= 0) return { label, index: noticeIndex, at: messages[noticeIndex].at }
  const issue = item?.issue
  const createdAt = issue && 'created_at' in issue && typeof issue.created_at === 'string' && formatTime(issue.created_at) ? issue.created_at : undefined
  if (!conv.reused && createdAt) return { label, index: indexAt(messages, createdAt), at: createdAt }
  if (conv.kind === 'web') return { label, index: messages.length }
}

const teamStarted = '团队已接手'

// Bounded locator summary for a message's ticket record reference.
function recordLabel(ref: NonNullable<Message['record']>): string {
  const issue = `Issue #${ref.issue_id}`
  if (ref.comment_id) return `${issue} · 评论`
  if (ref.event_id) return `${issue} · 团队事件`
  if (ref.commit_oid) return `${issue} · 提交 ${ref.commit_oid.slice(0, 8)}`
  if (ref.question_id) return `${issue} · 待办问题`
  if (ref.todo_id) return `${issue} · 待办`
  return issue
}

function transitionLabel(message: Message, issue: string | undefined): string | undefined {
  if (!issue || message.role !== 'server' || !formatTime(message.at)) return
  // The discussion API mirrors local Server notices but has no separate event type.
  if (message.text.startsWith(`✅ Issue #${issue} 已由 `) && message.text.endsWith(' 领取，开始干活了。')) return teamStarted
  if (message.text.startsWith(`本次执行结束。#${issue} `) || message.text.startsWith(`#${issue} 原 Team 的领取权已过期，`)) return '团队交回'
  if (message.text.startsWith(`本次执行结束：#${issue} `)) return '本次执行结束'
}

function runStart(item: Item | undefined, messages: Message[], transitions: (string | undefined)[]) {
  const at = item?.run_started_at
  if (!at || item?.status !== 'running' || !formatTime(at)) return
  // This clock can restart after an answer, so it only fills a missing
  // milestone and is labelled as the execution segment, not a claim.
  const recorded = transitions.filter(Boolean)
  if (recorded[recorded.length - 1] === teamStarted) return
  return { at, index: indexAt(messages, at) }
}

function Divider({ label, at, testId = 'thread-transition' }: { label: string; at?: string; testId?: string }) {
  return (
    <div className="my-2 flex items-center gap-2 text-xs text-inkMuted" data-testid={testId}>
      <span className="h-px flex-1 bg-line" />
      <span className="flex flex-wrap justify-center gap-x-2">
        {label}
        {at && <time dateTime={at}>{formatTime(at)}</time>}
      </span>
      <span className="h-px flex-1 bg-line" />
    </div>
  )
}

// Live action stream of the current intake round, when the conversation
// snapshot carries one (forward-compatible with #602/#603).
function RoundStream({ round: r }: { round?: ConvView['round'] }) {
  const details = useMemo(() => (Array.isArray(r?.events) ? r.events : []), [r])
  if (!r) return null
  const running = r.state === 'running'
  const failed = r.state === 'failed'
  const last = details[details.length - 1]
  return (
    <div className={`rounded-lg px-3 py-2 text-xs ring-1 ${failed ? 'bg-danger/10 ring-danger/30' : running ? 'bg-accentSoft ring-accent/30' : 'bg-surfaceRaised ring-line'}`} data-testid="round-stream">
      <div className="flex flex-wrap items-center gap-2" role="status">
        <span className={`rounded px-1.5 py-0.5 text-white ${running ? 'bg-accent' : failed ? 'bg-danger' : 'bg-ok'}`}>
          {running ? '本轮动作进行中' : failed ? '本轮动作失败' : '本轮动作已完成'}
        </span>
        <span className="text-inkMuted">
          {running ? last?.summary || last?.phase || '正在整理需求…' : details.length > 0 ? `${details.length} 步` : null}
        </span>
      </div>
      {details.length > 0 && (
        <details className="mt-1">
          <summary className="cursor-pointer text-inkMuted">{running ? '展开进行中的动作' : '展开本轮动作记录'}</summary>
          <ol className="mt-1 space-y-0.5 break-words">
            {details.map((e, i) => (
              <li key={e.seq ?? i}>
                {e.at && formatTime(e.at) && <time dateTime={e.at} className="mr-1 text-inkMuted">{formatTime(e.at)}</time>}
                {e.summary || e.phase}
              </li>
            ))}
          </ol>
        </details>
      )}
      {failed && r.error && (
        <div role="alert" className="mt-1 text-danger">
          {r.error}
        </div>
      )}
    </div>
  )
}
