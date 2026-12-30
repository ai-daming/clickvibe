import type { Item } from '../../api/types'
import { rowStatusLabel, runCellText } from '../ops/projectListModel'
import type { RuntimeStatus } from '../ops/runtimeModel'
import { teamActivityLines, upstreamKeys } from './workbenchModel'

// Issue #1084: the right-side live detail of the workbench issue views.
// The accumulated clock uses the shared issueRunClock facts carried by the
// item (#1070); the live activity lines come from the runtime snapshot's
// team members (#1068); dependencies come from the open list's blocked_by.
// Opening the full ticket detail stays with the existing issue contract.

interface Props {
  item: Item | null
  now: number
  status: RuntimeStatus | null
  onOpenIssue: (project: string, issue: string) => void
}

export default function LiveIssueDetail({ item, now, status, onOpenIssue }: Props) {
  if (!item) {
    return (
      <aside aria-label="实时详情" data-testid="workbench-live-detail" className="min-w-0 text-xs text-inkMuted">
        请选择一张工单
      </aside>
    )
  }
  const activity = teamActivityLines(status, item.project, item.issue.id)
  const deps = upstreamKeys(item)
  return (
    <aside aria-label="实时详情" data-testid="workbench-live-detail" className="min-w-0 space-y-3 text-xs">
      <div className="border-b border-line pb-2">
        <div className="text-inkMuted">{item.project} · #{item.issue.id}</div>
        <h3 className="mt-0.5 text-sm font-semibold break-words text-ink">{item.issue.title}</h3>
      </div>
      <div className="grid grid-cols-2 gap-2">
        <div className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
          <div className="text-inkMuted">状态</div>
          <div className="mt-0.5 font-medium text-ink" data-testid="workbench-detail-status">{rowStatusLabel(item)}</div>
        </div>
        <div className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line">
          <div className="text-inkMuted">累计运行</div>
          <div className="mt-0.5 font-mono font-medium tabular-nums text-ink" data-testid="workbench-detail-clock">
            {runCellText(item, now)}
          </div>
        </div>
      </div>
      <div className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line" data-testid="workbench-detail-activity">
        <div className="text-inkMuted">实时活动</div>
        {activity.length ? (
          <ul className="mt-1 space-y-0.5">
            {activity.map((line, i) => (
              <li key={i} className="break-words text-ink">{line}</li>
            ))}
          </ul>
        ) : (
          <p className="mt-1 text-inkMuted">当前没有上报的成员实时活动。</p>
        )}
      </div>
      <div className="rounded-lg bg-surfaceRaised p-2 ring-1 ring-line" data-testid="workbench-detail-deps">
        <div className="text-inkMuted">依赖关系</div>
        {deps.length ? (
          <p className="mt-1 break-words text-ink">前置依赖：{deps.join('、')}</p>
        ) : (
          <p className="mt-1 text-inkMuted">无前置阻塞依赖。</p>
        )}
      </div>
      <button
        type="button"
        data-testid="workbench-detail-open"
        className="cv-button w-full"
        onClick={() => onOpenIssue(item.project, item.issue.id)}
      >
        打开工单详情
      </button>
    </aside>
  )
}
