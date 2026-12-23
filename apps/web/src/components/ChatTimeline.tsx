import { useEffect, useMemo, useRef } from 'react'
import type { ConvView, Message } from '../api/types'
import { formatTime, mergeTimeline, roleName } from '../lib/derive'
import MaterialView from './MaterialView'
import SafeMarkdown from './SafeMarkdown'

interface Props {
  conv: ConvView
  issueMessages?: Message[] | null
  hideLastDraftText: boolean
}

export default function ChatTimeline({ conv, issueMessages, hideLastDraftText }: Props) {
  const scrollRef = useRef<HTMLDivElement>(null)
  const stuckToBottom = useRef(true)

  useEffect(() => {
    const el = scrollRef.current
    if (el && stuckToBottom.current) el.scrollTop = el.scrollHeight
  }, [conv.messages, issueMessages])

  // The timeline of record: the snapshot's own history (pre-binding
  // requirement chat and local server notices) unioned with the issue-side
  // discussion (Lead questions, dev comments, own server notices), without
  // duplicated bound messages; an empty or failed discussion read keeps the
  // snapshot so the pane never blanks and pre-issue history never vanishes.
  const timeline = mergeTimeline(conv.messages, issueMessages)

  return (
    <div
      ref={scrollRef}
      onScroll={(e) => {
        const el = e.currentTarget
        stuckToBottom.current = el.scrollTop + el.clientHeight >= el.scrollHeight - 24
      }}
      className="min-h-0 flex-1 space-y-3 overflow-y-auto px-4 py-3"
    >
      {timeline.map((m, i) => {
        return (
          <div key={i}>
            {conv.issue_id && devDividerApplies(conv, timeline, i) && <IssueDivider conv={conv} />}
            <div className={`msg msg-${m.role} rounded-lg px-3 py-2 text-sm ${m.role === 'user' ? 'bg-accentSoft' : 'bg-surfaceRaised'}`}>
              <div className="mb-0.5 flex items-baseline gap-2 text-xs text-inkMuted">
                <span className="font-medium">{roleName(m.role)}</span>
                <span>{formatTime(m.at)}</span>
              </div>
              {!(hideLastDraftText && i === timeline.length - 1 && !m.attachments?.length) && (
                <SafeMarkdown text={m.text} />
              )}
              {(m.attachments ?? []).map((a, j) => (
                <MaterialView key={j} convID={conv.id} a={a} />
              ))}
            </div>
          </div>
        )
      })}
      {conv.issue_id && devDividerApplies(conv, timeline, timeline.length) && <IssueDivider conv={conv} />}
      <RoundStream conv={conv} />
    </div>
  )
}

// Exported for tests: the divider placement rule is pure and pins the
// non-fragmentation contract.
export function devDividerIndex(conv: ConvView, messages: Message[]): number {
  // The divider sits before the first message that arrived after the issue
  // was confirmed; when every message predates the confirmation (or none
  // exist yet) it sits at the end of the timeline. Exactly one index is
  // returned so the timeline can never render a second divider.
  const times = Object.values(conv.confirms ?? {})
    .map((r) => r.at)
    .filter(Boolean)
    .map((at) => Date.parse(at))
    .filter((t) => !Number.isNaN(t))
    .sort((a, b) => a - b)
  const receiptAt = times[times.length - 1]
  if (receiptAt === undefined) return messages.length
  const i = messages.findIndex((m) => Date.parse(m.at) > receiptAt)
  return i === -1 ? messages.length : i
}

export function devDividerApplies(conv: ConvView, messages: Message[], index: number): boolean {
  return index === devDividerIndex(conv, messages)
}

function IssueDivider({ conv }: { conv: ConvView }) {
  return (
    <div className="my-2 flex items-center gap-2 text-xs text-inkMuted" data-testid="issue-divider">
      <span className="h-px flex-1 bg-line" />
      <span>
        {conv.reused ? '已沿用' : '已创建'} Issue #{conv.issue_id}
      </span>
      <span className="h-px flex-1 bg-line" />
    </div>
  )
}

// Live action stream of the current intake round, when the conversation
// snapshot carries one (forward-compatible with #602/#603).
function RoundStream({ conv }: { conv: ConvView }) {
  const r = conv.round
  const details = useMemo(() => (Array.isArray(r?.events) ? r.events : []), [r])
  if (!r) return null
  const running = r.state === 'running'
  const failed = r.state === 'failed'
  const last = details[details.length - 1]
  return (
    <div className={`rounded-lg px-3 py-2 text-xs ring-1 ${failed ? 'bg-danger/10 ring-danger/30' : running ? 'bg-accentSoft ring-accent/30' : 'bg-surfaceRaised ring-line'}`} data-testid="round-stream">
      <div className="flex items-center gap-2">
        <span className={`rounded px-1.5 py-0.5 text-white ${running ? 'bg-accent' : failed ? 'bg-danger' : 'bg-ok'}`}>
          {running ? '进行中' : failed ? '失败' : '已完成'}
        </span>
        <span className="text-inkMuted">
          {running ? last?.summary || '正在整理本轮动作…' : failed ? '本轮动作流已结束' : `本轮动作 ${details.length} 步，已折叠留存`}
        </span>
      </div>
      {details.length > 0 && (
        <details className="mt-1">
          <summary className="cursor-pointer text-inkMuted">{running ? '展开进行中的动作' : '展开本轮动作记录'}</summary>
          <ul className="mt-1 space-y-0.5">
            {details.map((e, i) => (
              <li key={i}>
                {e.at ? <span className="mr-1 text-inkMuted">{new Date(e.at).toLocaleTimeString()}</span> : null}
                {e.summary || e.phase}
              </li>
            ))}
          </ul>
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
