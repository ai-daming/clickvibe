import { useCallback, useEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react'
import { ArrowLeft, X } from 'lucide-react'
import { apiGet, discussionQuery } from '../api/client'
import type { ConvView, Item, LogEventView, Message, TicketRecordRef } from '../api/types'
import { chatIssueStatus, currentQuestionText, itemWaitId } from './chatIssueState'
import { liveQuestionId, replyWaitId } from '../lib/intervention'
import { recommendedLabel, recommendedOf } from '../lib/recommended'
import { boundChoices as boundChoicesOf, replyChoiceTarget } from '../lib/questionChoices'
import AttachmentEditor, { type AttachmentSet } from './AttachmentEditor'
import { safeHttpUrl, safePRUrl } from '../lib/url'
import { TicketNote } from './team/TicketNote'
import { TodoReply } from './team/TodoReply'
import EnvBlockCard from './EnvBlockCard'

// #953: the standalone ticket detail. It reads existing facts only —
// /api/issues/discussion (goal, status, team questions, comments, PR,
// result) and /api/logs (journaled events, review and approval records) —
// and adds no new storage. Every quotable record carries a verifiable
// TicketRecordRef locator (an event id, or the ticket's own todo/question
// identity); free text is never turned into a locator. Asking with a quote
// hands the removable quote back to the host: the original conversation
// keeps its draft and position, a ticket without any conversation brings
// the quote into a new requirements conversation. The separately edited
// note goes through TicketNote (project+issue write identity,
// conversation_id never sent). The dialog renders above the conversation so
// returning keeps the composer draft and scroll position untouched.

/** One removable record reference handed between the detail and a conversation. */
export interface TicketQuote {
  ref: TicketRecordRef
  label: string
}

export function quoteLabel(project: string, issue: string, quote: TicketQuote): string {
  const base = `${project} #${issue}`
  if (quote.ref.event_id) return `${base} · ${quote.label}`
  if (quote.ref.question_id) return `${base} · 团队问题`
  return `${base} · 工单待办`
}

interface Props {
  project: string
  issue: string
  /** Present when opened from a bound conversation; 返回 goes back there
   *  with draft and position intact. Absent for a source-less ticket. */
  conversationId?: string
  onClose: () => void
  /** Every successful discussion read of this detail (initial load and
   *  note-triggered re-reads alike) hands the SAME read result to the host,
   *  so the workspace can merge approval evidence without a second fetch. */
  onDiscussionReadStart?: () => (read: DiscussionRead) => void
  /** Hand a removable quote to the host. target 'original' returns to
   *  the source conversation; 'new' brings it into a new requirements
   *  conversation. */
  onAsk: (quote: TicketQuote, target: 'original' | 'new') => void
}

export interface DiscussionRead {
  item?: Item
  messages: Message[]
}

interface LogsRead {
  events: LogEventView[]
}

interface LogsResponse {
  events?: LogEventView[]
}

function logsQuery(project: string, issue: string): string {
  return `/api/logs?${new URLSearchParams({ project, issue, limit: '50' })}`
}

function readDiscussion(project: string, issue: string): Promise<DiscussionRead> {
  return apiGet<ConvView>(discussionQuery(project, issue)).then((data) => {
    if (
      (data.project && data.project !== project) ||
      (data.issue_id && data.issue_id !== issue) ||
      (data.item && (data.item.project !== project || data.item.issue.id !== issue))
    ) {
      throw new Error('详情与当前工单不匹配，请重新打开')
    }
    return { item: data.item, messages: Array.isArray(data.messages) ? data.messages : [] }
  })
}

function readLogs(project: string, issue: string): Promise<LogsRead> {
  return apiGet<LogsResponse>(logsQuery(project, issue)).then((data) => ({
    events: Array.isArray(data.events)
      ? data.events.filter((event) => event && event.id && (!event.project || event.project === project))
      : [],
  }))
}

// Group the journal events into work batches ("各次开工分组"): consecutive
// events sharing one recorded session stay together; events without a
// session form their own batch. The first group carries the most recent
// work.
export function groupBySession(events: LogEventView[]): { session: string; label: string; events: LogEventView[] }[] {
  const groups: { session: string; label: string; events: LogEventView[] }[] = []
  for (const event of events) {
    const session = event.session?.trim() || ''
    const last = groups[groups.length - 1]
    if (last && last.session === session) {
      last.events.push(event)
      continue
    }
    groups.push({ session, label: session || '未记录批次', events: [event] })
  }
  return groups
}

import { readNoteState, updateNoteState } from './team/noteDrafts'

export default function TicketDetail({ project, issue, conversationId, onClose, onAsk, onDiscussionReadStart }: Props) {
  const [discussion, setDiscussion] = useState<DiscussionRead | null>(null)
  const [logs, setLogs] = useState<LogsRead | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [loaded, setLoaded] = useState(false)
  const [quote, setQuote] = useState<TicketQuote | null>(null)
  // #953: the note's own explicitly chosen materials, edited separately
  // from any conversation composer draft. Only these are ever sent; a
  // failed send keeps them for the retry, and the pinned retry intent
  // never picks up edits made after the send. Kept per ticket in the
  // browser-tab store: closing the detail or switching tickets keeps the
  // unsent materials, and returning to the same ticket restores them.
  const [noteAtts, setNoteAtts] = useState<AttachmentSet>(() => {
    const kept = readNoteState(project, issue)
    return { files: kept.files, refs: kept.refs }
  })
  useEffect(() => {
    updateNoteState(project, issue, (current) => ({ ...current, files: noteAtts.files, refs: noteAtts.refs }))
  }, [project, issue, noteAtts])
  const [noteError, setNoteError] = useState('')
  const gen = useRef(0)
  // The host callback is kept in a ref: its identity may change on every
  // parent render (e.g. an inline arrow in the Workspace), but it must
  // never re-issue the refresh or reset the detail — only project/issue do.
  const onDiscussionReadStartRef = useRef(onDiscussionReadStart)
  onDiscussionReadStartRef.current = onDiscussionReadStart
  useEffect(() => () => { gen.current++ }, [])

  const refresh = useCallback(async () => {
    const mine = ++gen.current
    const publishDiscussion = onDiscussionReadStartRef.current?.()
    const scope = `读取工单详情失败（${project} #${issue}）`
    // Both reads start together; each result lands only while this open is
    // still the live one. One failed read keeps the other fact but is
    // reported; nothing silently clears previously confirmed results.
    const [discussionResult, logsResult] = await Promise.allSettled([
      readDiscussion(project, issue),
      readLogs(project, issue),
    ])
    if (mine !== gen.current) return
    let failed: string | null = null
    if (discussionResult.status === 'fulfilled') {
      setDiscussion(discussionResult.value)
      // The host merges its approval/detail evidence from this same read;
      // it never needs a second discussion fetch for what is shown here.
      publishDiscussion?.(discussionResult.value)
    }
    else failed = discussionResult.reason instanceof Error ? discussionResult.reason.message : String(discussionResult.reason)
    if (logsResult.status === 'fulfilled') setLogs(logsResult.value)
    else if (!failed) failed = logsResult.reason instanceof Error ? logsResult.reason.message : String(logsResult.reason)
    setError(failed ? `${scope}：${failed}` : null)
    setLoaded(true)
    // Only the target re-issues the refresh; the host callback rides the
    // ref above so an unstable callback identity cannot loop the reads.
  }, [project, issue])

  useEffect(() => {
    setDiscussion(null)
    setLogs(null)
    setQuote(null)
    // noteAtts is intentionally not cleared here: it hydrates from the
    // per-ticket store on mount and is re-keyed by the host, so a
    // project/issue change remounts with that ticket's own kept materials.
    setNoteError('')
    setError(null)
    setLoaded(false)
    void refresh()
  }, [refresh])

  // Escape closes like the team dialog; the conversation underneath (and
  // its draft and scroll position) stays untouched.
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault()
        onClose()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose])

  const pickQuote = (ref: TicketRecordRef, label: string) => setQuote({ ref, label })

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/30 p-0 sm:p-4"
      data-testid="ticket-detail-backdrop"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose()
      }}
    >
      <section
        role="dialog"
        aria-modal="true"
        aria-label={`工单详情 ${project} #${issue}`}
        data-testid="ticket-detail"
        className="flex h-full max-h-[100dvh] w-full flex-col overflow-hidden bg-surface shadow-xl ring-1 ring-line sm:h-auto sm:max-h-[90vh] sm:max-w-2xl sm:rounded-xl"
      >
        <DetailBody
          project={project}
          issue={issue}
          conversationId={conversationId}
          onClose={onClose}
          onAsk={onAsk}
          pickQuote={pickQuote}
          quote={quote}
          setQuote={setQuote}
          noteAtts={noteAtts}
          setNoteAtts={setNoteAtts}
          noteError={noteError}
          setNoteError={setNoteError}
          discussion={discussion}
          logs={logs}
          error={error}
          loaded={loaded}
          refresh={refresh}
        />
      </section>
    </div>
  )
}

function DetailBody({
  project,
  issue,
  conversationId,
  onClose,
  onAsk,
  pickQuote,
  quote,
  setQuote,
  noteAtts,
  setNoteAtts,
  noteError,
  setNoteError,
  discussion,
  logs,
  error,
  loaded,
  refresh,
}: Props & {
  pickQuote: (ref: TicketRecordRef, label: string) => void
  quote: TicketQuote | null
  setQuote: (quote: TicketQuote | null) => void
  noteAtts: AttachmentSet
  setNoteAtts: Dispatch<SetStateAction<AttachmentSet>>
  noteError: string
  setNoteError: (message: string) => void
  discussion: DiscussionRead | null
  logs: LogsRead | null
  error: string | null
  loaded: boolean
  refresh: () => void
}) {
  const item = discussion?.item
  const issueBody = item?.issue
  const messages = discussion?.messages ?? []
  const question = currentQuestionText(item, messages)
  const replyTarget = item ? replyWaitId(item) : ''
  // #1065: the one-click choices shown beside the reply box are the options
  // of the Lead message bound to the replyable question identity — shared
  // confirmation via replyChoiceTarget covers both the running live question
  // and a truly persisted needs_input hold (whose verified wait identity is
  // the original Lead comment's request id, so the click binds question_id ==
  // expected_wait_id to exactly the shown question). A stale or unbound
  // message never lends its options; legacy holds keep free input.
  const choiceTarget = replyChoiceTarget(item)
  const choices = choiceTarget ? boundChoicesOf(messages, choiceTarget) : undefined
  const prUrl = safePRUrl(item?.pr)
  const issueUrl = safeHttpUrl(item?.issue.url)
  const leadQuestions = messages.filter(
    (message) => message.role === 'lead' && (message.question_id || message.options?.length),
  )
  // #953: the note thread reads back into the detail — a plain Lead reply
  // (no question identity) lands in the comments next to the user's notes;
  // questions keep their own section.
  const comments = messages.filter(
    (message) =>
      message.role === 'user' ||
      message.role === 'server' ||
      (message.role === 'lead' && !message.question_id && !(message.options && message.options.length > 0)),
  )
  const groups = groupBySession(logs?.events ?? [])

  return (
    <>
      <div className="flex shrink-0 flex-wrap items-center gap-2 border-b border-line px-4 py-3">
        {conversationId ? (
          <button type="button" className="cv-button" onClick={onClose} data-testid="ticket-detail-back">
            <ArrowLeft size={15} aria-hidden="true" /> 返回原会话
          </button>
        ) : (
          <button type="button" className="cv-button" onClick={onClose} data-testid="ticket-detail-close">
            <X size={15} aria-hidden="true" /> 关闭详情
          </button>
        )}
        <h2 className="break-words text-base font-semibold" data-testid="ticket-detail-title">
          {project} #{issue}{issueBody?.title ? ` · ${issueBody.title}` : ''}
        </h2>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto px-4 py-3">
        {error && (
          <div role="alert" className="cv-error" data-testid="ticket-detail-error">
            {error}。当前显示最近一次读到的记录。
            <button type="button" className="ml-2 underline" onClick={() => void refresh()}>重试读取</button>
          </div>
        )}
        {!loaded && !error && <p role="status" className="text-sm text-inkMuted">正在读取工单详情…</p>}
        {loaded && (
          <div className="space-y-3 text-sm">
            <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-goal">
              <h3 className="text-base font-semibold">目标</h3>
              {issueBody ? (
                <>
                  <p className="mt-1 font-medium">{issueBody.title}</p>
                  {issueBody.body && <p className="mt-1 whitespace-pre-wrap text-inkMuted">{issueBody.body}</p>}
                </>
              ) : (
                <p className="mt-1 text-inkMuted">暂未读到工单描述。</p>
              )}
            </section>

            <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-status">
              <h3 className="text-base font-semibold">状态与结果</h3>
              <p className="mt-1 font-medium">{chatIssueStatus(item)}</p>
              {item?.result?.detail && <p className="mt-1 text-inkMuted">{item.result.detail}</p>}
              {item?.pr?.head && (
                <p className="mt-1" data-testid="ticket-detail-pr">
                  PR：<code className="rounded bg-surface px-1">{item.pr.head.slice(0, 12)}</code>
                  {item.pr.base ? ` → ${item.pr.base}` : ''}
                  {item.pr.merged ? ' · 已合入' : item.pr.closed ? ' · 已关闭' : ''}
                  {prUrl && <> · <a className="underline" href={prUrl} target="_blank" rel="noopener noreferrer">查看 PR</a></>}
                </p>
              )}
              {issueUrl && (
                <p className="mt-1">
                  <a className="underline" href={issueUrl} target="_blank" rel="noopener noreferrer">查看 GitHub Issue</a>
                </p>
              )}
            </section>

            {/* Issue #1027: the environment block renders only when the Server
                projected one; absence keeps the original rendering byte-for-byte. */}
            {item?.env_block && (
              <EnvBlockCard
                project={project}
                issue={issue}
                block={item.env_block}
                onRecheck={() => void refresh()}
              />
            )}

            {item && (question || liveQuestionId(item)) && (
              <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-question">
                <h3 className="text-base font-semibold">团队问题</h3>
                {question ? (
                  <p className="mt-1">{question}</p>
                ) : (
                  <p className="mt-1 text-inkMuted">问题内容未随工单详情返回，见下方历史提问或讨论记录。</p>
                )}
                <button
                  type="button"
                  className="cv-button mt-2"
                  data-testid="ticket-quote-question"
                  onClick={() => pickQuote(
                    { issue_id: issue, todo_id: issue, question_id: item.question_id || undefined },
                    '团队问题',
                  )}
                >
                  引用此问题提问
                </button>
                {/* #953: the explicit answer lives here too — one reply to
                    exactly this question, verified by question/expected_wait
                    identity; asking the assistant back in the conversation
                    stays a separate gesture. A real handback has no top-level
                    question_id, so the reply renders whenever the shared
                    classification confirms a reply wait identity. */}
                {replyTarget && (
                  <div className="mt-2">
                    <TodoReply
                      project={project}
                      issue={issue}
                      questionId={choiceTarget?.questionId || item.question_id || ''}
                      waitId={replyTarget}
                      expectedStatus={item.status}
                      options={choices?.options}
                      recommendedOption={choices?.recommended}
                      onSent={() => void refresh()}
                    />
                  </div>
                )}
              </section>
            )}

            {leadQuestions.length > 0 && (
              <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-team-questions">
                <h3 className="text-base font-semibold">历史提问</h3>
                <ul className="mt-2 space-y-2">
                  {leadQuestions.map((message, index) => (
                    <li key={message.id || `${message.at}:${index}`}>
                      <p>{message.text}</p>
                      {message.options && message.options.length > 0 && (
                        <p className="mt-1 text-xs text-inkMuted">
                          选项：
                          {message.options.map((option, optionIndex) => {
                            const recommended = recommendedOf(message, message.options ?? [])
                            return (
                              <span key={optionIndex}>
                                {optionIndex > 0 ? ' / ' : ''}
                                {option === recommended ? `${recommendedLabel} · ${option}` : option}
                              </span>
                            )
                          })}
                        </p>
                      )}
                    </li>
                  ))}
                </ul>
              </section>
            )}

            {comments.length > 0 && (
              <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-comments">
                <h3 className="text-base font-semibold">评论</h3>
                <ul className="mt-2 space-y-2">
                  {comments.map((message, index) => (
                    <li key={message.id || `${message.at}:${index}`} className="rounded-lg bg-surface px-2 py-1.5">
                      <p className="text-xs text-inkMuted">{message.role === 'user' ? '我' : '系统'} · {message.at.slice(0, 16).replace('T', ' ')}</p>
                      <p className="mt-0.5 whitespace-pre-wrap">{message.text}</p>
                    </li>
                  ))}
                </ul>
              </section>
            )}

            <section className="rounded-xl bg-surfaceRaised p-3 ring-1 ring-line" data-testid="ticket-detail-events">
              <h3 className="text-base font-semibold">事件</h3>
              {groups.length === 0 ? (
                <p className="mt-1 text-inkMuted">暂无事件记录。</p>
              ) : (
                <div className="mt-2 space-y-3">
                  {groups.map((group, groupIndex) => (
                    <details key={`${group.session}:${groupIndex}`} open={groupIndex === 0} data-testid="ticket-detail-batch">
                      <summary className="cursor-pointer font-medium">
                        开工批次 {groups.length - groupIndex} · {group.label}
                        <span className="ml-2 text-xs text-inkMuted">{group.events.length} 条</span>
                      </summary>
                      <ul className="mt-2 space-y-2">
                        {group.events.map((event) => (
                          <li key={event.id} className="rounded-lg bg-surface px-2 py-1.5">
                            <p className="text-xs text-inkMuted">
                              {event.time?.slice(0, 16).replace('T', ' ')} · {event.kind}{event.agent ? ` · ${event.agent}` : ''}
                            </p>
                            <p className="mt-0.5 whitespace-pre-wrap">{event.summary || event.text}</p>
                            {event.commits && event.commits.length > 0 && (
                              <p className="mt-0.5 text-xs text-inkMuted">提交：{event.commits.map((commit) => commit.slice(0, 12)).join('、')}</p>
                            )}
                            <button
                              type="button"
                              className="cv-button mt-1"
                              data-testid={`ticket-quote-event-${event.id}`}
                              onClick={() => pickQuote({ issue_id: issue, event_id: event.id }, `事件 ${event.kind || ''}`.trim())}
                            >
                              引用此事件提问
                            </button>
                          </li>
                        ))}
                      </ul>
                    </details>
                  ))}
                </div>
              )}
            </section>

            <div className="space-y-2">
              <AttachmentEditor value={noteAtts} onChange={setNoteAtts} onError={setNoteError} />
              {noteError && <p role="alert" className="text-xs text-danger">{noteError}</p>}
              <TicketNote
                target={{ project, issue, conversationId }}
                waitId={item ? itemWaitId(item) : undefined}
                scopeLabel="工单留言 · 只发送上方指定材料，写入该工单评论；需求助手输入不受影响"
                files={noteAtts.files.map((file) => file.file)}
                refs={noteAtts.refs}
                // #953: a delivered note re-reads the DETAIL's own reads
                // (discussion + logs) so the note and the Lead's follow-up
                // replies show up here. A failed or stale refresh keeps the
                // confirmed facts — refresh never clears what was already
                // shown, and the generation guard discards out-of-scope
                // reads. This is the detail's refresh, never the original
                // conversation's. The confirmed send consumes exactly the
                // materials that went out; a failed or unknown outcome keeps
                // everything, and the read-only recheck consumes nothing.
                onSent={(sent) => {
                  if (sent) {
                    // Filter from the LATEST state, not the snapshot the
                    // send captured: the editor stays enabled while the
                    // POST is in flight, so a material chosen during the
                    // wait must survive the consumption.
                    setNoteAtts((current) => ({
                      files: current.files.filter((pending) => !sent.files.includes(pending.file)),
                      refs: current.refs.filter((ref) => !sent.refs.some((sentRef) => sentRef.name === ref.name && sentRef.ref === ref.ref)),
                    }))
                  }
                  void refresh()
                }}
              />
            </div>

            {quote && (
              <div className="rounded-xl bg-accentSoft p-3 ring-1 ring-line" data-testid="ticket-detail-quote">
                <p className="font-medium">将引用：{quote.label}</p>
                <p className="mt-1 text-xs text-inkMuted">引用随消息一起发送，发送前可移除；不会自动发布任何内容。</p>
                <div className="mt-2 flex flex-wrap gap-2">
                  {conversationId && (
                    <button
                      type="button"
                      className="cv-button"
                      data-testid="ticket-quote-ask-original"
                      onClick={() => onAsk(quote, 'original')}
                    >
                      回原会话就此提问
                    </button>
                  )}
                  <button
                    type="button"
                    className="cv-button"
                    data-testid="ticket-quote-ask-new"
                    onClick={() => onAsk(quote, 'new')}
                  >
                    带引用新建对话
                  </button>
                  <button type="button" className="cv-button" data-testid="ticket-quote-remove" onClick={() => setQuote(null)}>
                    移除引用
                  </button>
                </div>
              </div>
            )}
          </div>
        )}
      </div>
    </>
  )
}
