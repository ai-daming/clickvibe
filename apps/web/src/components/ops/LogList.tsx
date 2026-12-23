import type { LogAttachmentView, LogEventView } from '../../api/types'
import { describeLocate, type LogLocate } from './locate'

// LogList is the ONE reusable log list of the console (issue #646 wave 1).
// It is purely presentational: no fetching, no filter state, no export.
// Owners (OpsLogs today, later the per-issue and usage drill-down views)
// pass events plus callbacks. Cross-entry locate is emitted through
// `onLocate`; the shell re-renders this single top-level list with new
// parameters. Nesting another LogList inside a row is forbidden by
// design — that is what keeps drill-down (attempt / 原件) recursion-free.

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
          key={ev.id || `${ev.time}-${i}`}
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

function rowLocate(ev: LogEventView): LogLocate {
  return {
    project: ev.project,
    issue: ev.issue,
    attempt: ev.delegation,
    candidate: ev.candidate,
    session: ev.session,
    kind: ev.kind,
    agent: ev.agent,
  }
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
  const scope = [ev.project, ev.issue].filter(Boolean).join(' #')
  return (
    <li className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line">
      <div className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
        <span>{ev.time}</span>
        <span className="rounded bg-surface px-1.5 py-0.5 font-mono">{ev.kind}</span>
        <span>
          {ev.agent}
          {ev.role ? ` · ${ev.role}` : ''}
        </span>
        {scope && <span>{scope}</span>}
        {ev.session && <span className="font-mono">{ev.session}</span>}
        {ev.profile?.name && <span>档案：{ev.profile.name}</span>}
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
        {ev.delegation != null && (
          <span title={describeLocate(rowLocate(ev))}>尝试 {ev.delegation}</span>
        )}
        {ev.candidate && (
          <span className="font-mono" title={describeLocate(rowLocate(ev))}>
            候选 {ev.candidate.slice(0, 12)}
          </span>
        )}
      </div>
      <p className="mt-1 whitespace-pre-wrap break-words text-sm">{ev.text}</p>
      {ev.text_omitted && (
        <p className="mt-1 text-xs text-inkMuted">正文过长已截断，完整内容请导出后查看。</p>
      )}
      {ev.attachments && ev.attachments.length > 0 && (
        <ul className="mt-2 space-y-1">
          {ev.attachments.map((att) => (
            <li key={att.digest} className="flex flex-wrap items-center gap-2 text-xs text-inkMuted">
              <span className="font-mono">附件 {att.digest.slice(0, 12)}</span>
              {att.kind && <span>{att.kind}</span>}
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
                  title="用这份原件的定位参数重新过滤列表"
                  onClick={() => onLocate({ ...rowLocate(ev), candidate: att.digest })}
                >
                  按原件定位
                </button>
              )}
            </li>
          ))}
        </ul>
      )}
    </li>
  )
}
