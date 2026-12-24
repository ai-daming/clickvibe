import { useState } from 'react'
import type { LogAttachmentView, LogEventView } from '../../api/types'
import LogOriginal from './LogOriginal'
import { attachmentStatusLabel } from './logOriginalModel'
import { describeLocate, type LogLocate } from './locate'

// LogList is the ONE reusable log list of the console (issue #646 wave 1).
// It is purely presentational: no list fetching, no filter state, no
// export. Owners (OpsLogs, usage drill-down, per-issue replay) pass events
// plus callbacks. Cross-entry locate is emitted through `onLocate`; the
// shell re-renders this single top-level list with new parameters.
//
// Each row expands its authoritative body on demand through LogOriginal
// (GET /api/logs/event?project=&issue=&id=): the index row itself only
// shows metadata/summary and keeps 置顶 long-term retention available.
// Nesting another LogList inside a row is forbidden by design — that is
// what keeps drill-down recursion-free.
//
// Locate identity stays exact: `candidate` is a candidate commit SHA,
// `digest` is an artifact/original content digest, and `delegation` is
// the member dispatch round — never confused with an original digest or
// a real attempt number.

interface LogListProps {
  events: LogEventView[]
  onPin?: (ev: LogEventView, att: LogAttachmentView, index: number) => Promise<void>
  onOpenIssue?: (project: string, issue: string) => void
  /** Emit a cross-entry locate (logs drill-down / usage / collab). */
  onLocate?: (locate: LogLocate) => void
}

export default function LogList({ events, onPin, onOpenIssue, onLocate }: LogListProps) {
  return (
    <ol aria-label="日志列表" className="space-y-2">
      {events.map((ev, i) => (
        <LogRow
          key={`${ev.project ?? ''}\u0000${ev.issue ?? ''}\u0000${ev.id || ev.time}\u0000${i}`}
          ev={ev}
          index={i}
          onPin={onPin}
          onOpenIssue={onOpenIssue}
          onLocate={onLocate}
        />
      ))}
    </ol>
  )
}

// The row's locate adds dispatch delegation (a separate fact from a real
// attempt) and leaves original digests to the artifact action below.
type RowLocate = LogLocate & { delegation?: number; digest?: string }

function rowLocate(ev: LogEventView): RowLocate {
  return {
    project: ev.project,
    issue: ev.issue,
    delegation: ev.delegation,
    candidate: ev.candidate,
    session: ev.session,
    kind: ev.kind,
    agent: ev.agent,
    call: ev.call,
    model: ev.model,
    provider: ev.provider,
    result: ev.result,
    messageId: ev.audit?.message_id,
  }
}

function artifactLocate(ev: LogEventView, att: LogAttachmentView): RowLocate {
  return { ...rowLocate(ev), digest: att.digest }
}

function LogRow({
  ev,
  index,
  onPin,
  onOpenIssue,
  onLocate,
}: {
  ev: LogEventView
  index: number
  onPin?: (ev: LogEventView, att: LogAttachmentView, index: number) => Promise<void>
  onOpenIssue?: (project: string, issue: string) => void
  onLocate?: (locate: LogLocate) => void
}) {
  const [expanded, setExpanded] = useState(false)
  const scope = [ev.project, ev.issue].filter(Boolean).join(' #')
  const canExpand = Boolean(ev.project && ev.issue && ev.id)
  const missingScope = [!ev.project && '项目', !ev.issue && '工单号', !ev.id && '事件 ID'].filter(
    Boolean,
  )
  const locatable = [
    ev.project ? `项目 ${ev.project}` : '',
    ev.issue ? `工单 #${ev.issue}` : '',
    ev.id ? `事件 ${ev.id}` : '',
  ].filter(Boolean)
  return (
    <li
      data-testid={`log-row-${ev.project ?? ''}-${ev.issue ?? ''}-${ev.id}`}
      className="min-w-0 rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
    >
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        <span>{ev.time}</span>
        <span className="rounded bg-surface px-1.5 py-0.5 font-mono">{ev.kind}</span>
        <span>
          {ev.agent}
          {ev.role ? ` · ${ev.role}` : ''}
        </span>
        {ev.member && (ev.member.name || ev.member.specialist) && (
          <span>
            成员 {[ev.member.name, ev.member.specialist].filter(Boolean).join(' · ')}
          </span>
        )}
        {scope && <span className="break-words">{scope}</span>}
        {ev.session && <span className="break-all font-mono">{ev.session}</span>}
        {ev.profile?.name && <span>档案：{ev.profile.name}</span>}
        {ev.call && <span className="break-all font-mono">调用 {ev.call}</span>}
        {ev.model && <span>模型 {ev.model}</span>}
        {ev.provider && <span>供应商 {ev.provider}</span>}
        {ev.result && <span>结果 {ev.result}</span>}
        {ev.artifact_status && <span>原件 {attachmentStatusLabel(ev.artifact_status)}</span>}
        {ev.project && ev.issue && onOpenIssue && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            onClick={() => onOpenIssue(ev.project as string, ev.issue as string)}
          >
            打开工单
          </button>
        )}
        {onLocate && (
          <button
            type="button"
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            title="用这行记录的定位参数重新过滤列表"
            onClick={() => onLocate(rowLocate(ev))}
          >
            按此行定位
          </button>
        )}
        {canExpand && (
          <button
            type="button"
            aria-expanded={expanded}
            className="rounded border border-line px-2 py-0.5 hover:text-ink"
            onClick={() => setExpanded((v) => !v)}
          >
            {expanded ? '收起原文' : '展开原文'}
          </button>
        )}
        {ev.delegation != null && (
          <span title={describeLocate(rowLocate(ev))}>派工第 {ev.delegation} 轮</span>
        )}
        {ev.candidate && (
          <span className="font-mono" title={describeLocate(rowLocate(ev))}>
            候选 {ev.candidate.slice(0, 12)}
          </span>
        )}
      </div>
      {ev.text && <p className="mt-1 whitespace-pre-wrap break-words text-sm">{ev.text}</p>}
      {ev.text_omitted && !ev.text && (
        <>
          <p className="mt-1 whitespace-pre-wrap break-words text-sm text-inkMuted">
            {ev.summary
              ? `摘要：${ev.summary}`
              : canExpand
                ? '列表未包含正文，展开后按需读取原文。'
                : '列表未包含正文，且缺少定位范围，无法展开原文。'}
          </p>
          {!canExpand && (
            <p className="mt-1 break-words text-xs text-inkMuted">
              缺少{missingScope.join('、') || '定位字段'}，无法展开原文；当前可定位范围：
              {locatable.join(' · ') || '无可用定位字段'}。
            </p>
          )}
        </>
      )}
      {ev.text_omitted && !!ev.text && (
        <p className="mt-1 text-xs text-inkMuted">列表包含摘要，展开可核对原文位置、journal 与附件。</p>
      )}
      {ev.attachments && ev.attachments.length > 0 && (
        <ul className="mt-2 space-y-1">
          {ev.attachments.map((att, attIndex) => (
            <li
              key={`${att.digest}:${attIndex}`}
              className="flex flex-wrap items-center gap-2 text-xs text-inkMuted"
            >
              <span className="font-mono">附件 {att.digest.slice(0, 12)}</span>
              {att.kind && <span>{att.kind}</span>}
              {att.path && <span className="break-all font-mono">{att.path}</span>}
              {att.status && <span>{att.status}</span>}
              {att.pinned ? (
                <span className="text-ink">已长期保留</span>
              ) : (
                onPin && (
                  <button
                    type="button"
                    className="rounded border border-line px-2 py-0.5 hover:text-ink"
                    onClick={() => void onPin(ev, att, index)}
                  >
                    置顶长期保留
                  </button>
                )
              )}
              {onLocate && (
                <button
                  type="button"
                  className="rounded border border-line px-2 py-0.5 hover:text-ink"
                  title="用这份原件的 digest 定位，不当作候选提交 SHA"
                  onClick={() => onLocate(artifactLocate(ev, att))}
                >
                  按原件定位
                </button>
              )}
            </li>
          ))}
        </ul>
      )}
      {expanded && (
        <LogOriginal
          key={`${ev.project ?? ''}\u0000${ev.issue ?? ''}\u0000${ev.id}`}
          event={ev}
          index={index}
          onPin={onPin}
        />
      )}
    </li>
  )
}
