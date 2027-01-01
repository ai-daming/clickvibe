import type { ActiveScopeView, ScopeItemOutcomeView, StartGroupView } from '../api/types'
import { chatIssueStatus } from './chatIssueState'
import {
  groupCountsText, groupItemTitle, groupPhaseLabel, itemIdentity, itemStateLabel,
  scopeItemCount, unresolvedDuplicate, type ItemLookup,
} from './scopeGroups957'

// Issue #957: Web presentation of the conversation's active multi-item
// scope and its persisted per-start receipts. Both panels render only
// server facts; the start action reuses the existing start-round flow, and
// each start group stays distinct — a later start never replaces an
// earlier group's recorded numbers.

function depsLabel(item: { depends_on?: string[] }) {
  if (!item.depends_on?.length) return undefined
  return `依赖 ${item.depends_on.join('、')}`
}

function itemLineLabel(item: ScopeItemOutcomeView, title?: string) {
  const parts = [itemIdentity(item, title), itemStateLabel(item.state)]
  if (item.kept_ignored) parts.push('已按要求保留忽略')
  if (item.withdrawn) parts.push('已撤回（不放行）')
  const deps = depsLabel(item)
  if (deps) parts.push(deps)
  return parts.join(' · ')
}

// The current scope panel: exact item count, per-item titles, dependencies
// and reuse choices, and exactly one start entry bound to the authorized
// round token. `resuming` marks that this round's recoverable retry lives on
// the incomplete start group's card: that retry is the round's single
// action entry, so this panel offers no second one. Without a live
// authorized round token (consumed/expired/paused) no start entry renders.
export function ActiveScopeCard({ active, authorized, disabled, resuming, onStart }: {
  active: ActiveScopeView
  authorized: boolean
  disabled?: boolean
  resuming?: boolean
  onStart: () => void
}) {
  // Text, render and start gate share one unresolved-duplicate predicate:
  // a decision the user already made (new, or reuse with a target) never
  // reads as 「待选择」 and never blocks the start.
  const undecided = active.scope.items.filter(unresolvedDuplicate)
  return (
    <div className="space-y-2 rounded-xl bg-accentSoft px-3 py-2 text-sm" data-testid="active-scope">
      <p className="font-medium">本次范围共 {scopeItemCount(active)} 项工单。</p>
      <ul className="space-y-1" data-testid="active-scope-items">
        {active.scope.items.map((item) => {
          const deps = depsLabel(item)
          const reuse = item.decision === 'reuse' && item.reuse ? `沿用 #${item.reuse}` : undefined
          const dup = unresolvedDuplicate(item)
            ? `待选择：相似工单 ${item.duplicates!.map((d) => `#${d.id}`).join('、')}`
            : undefined
          return (
            <li key={item.local_id} className="break-words">
              <span className="font-medium">{item.title}</span>
              {item.keep_ignored && <span className="text-inkMuted">（建单后保留忽略）</span>}
              {deps && <span className="text-inkMuted">（{deps}）</span>}
              {reuse && <span className="text-inkMuted">（{reuse}）</span>}
              {dup && <span className="text-inkMuted">（{dup}）</span>}
            </li>
          )
        })}
      </ul>
      {active.paused ? (
        <p role="status" data-testid="scope-paused">已按你的要求暂缓，本范围暂不能开工；需要继续时可再确认。</p>
      ) : resuming ? (
        <p role="status" data-testid="scope-resuming">上次开工尚未完成；可在下方对应开工组继续处理剩余项。</p>
      ) : !authorized ? (
        <p role="status" data-testid="scope-not-authorized">当前范围没有有效的开工授权；继续发送消息讨论后可重新获得开工入口。</p>
      ) : (
        <button type="button" data-testid="start-scope-development" disabled={disabled || undecided.length > 0}
          onClick={onStart}
          className="rounded-lg bg-accent px-3 py-1 text-sm text-white disabled:opacity-50">
          按当前范围开工
        </button>
      )}
    </div>
  )
}

// One persisted receipt per start. Groups render in the order the server
// recorded; each keeps its own counts, reason and retry hint even after a
// later start or an interruption. Titles come from the group's own durable
// facts or the existing issue snapshot by actual issue ID — never by
// joining a previous group's local IDs against the current active scope.
// The live per-issue status is a separate, clearly labelled Workspace
// snapshot fact; the group's own running/created states describe only the
// opening receipt and never stand in for live issue status.
export function StartGroupCard({ group, project, itemFor, resumable, disabled, onResume, onOpenIssue }: {
  group: StartGroupView
  project: string
  itemFor?: ItemLookup
  resumable?: boolean
  disabled?: boolean
  onResume?: () => void
  onOpenIssue?: (project: string, issue: string) => void
}) {
  const rows = group.items.map((item) => {
    const title = groupItemTitle(item, project, itemFor)
    // Only a confirmed actual issue ID has live status. Missing snapshot
    // facts stay guarded as the shared 「状态待确认」 wording; an item that
    // has no issue yet never shows a live ticket status.
    const liveStatus = item.issue_id && itemFor
      ? chatIssueStatus(itemFor(project, item.issue_id))
      : undefined
    return { item, title, liveStatus }
  })
  const resolvedTitles = rows.map((row) => row.title).filter(Boolean) as string[]
  const label = resolvedTitles.length > 0
    ? `开工组（${resolvedTitles[0]}${group.items.length > 1 ? ` 等 ${group.items.length} 项` : ''}）`
    : `开工组 ${group.id}`
  return (
    <div className="space-y-1 rounded-xl bg-surfaceRaised px-3 py-2 text-sm ring-1 ring-line" data-testid="start-group">
      <p className="font-medium">
        {label} · {groupPhaseLabel(group.phase)} · {groupCountsText(group)}
      </p>
      <ul className="space-y-0.5">
        {rows.map(({ item, title, liveStatus }, index) => (
          <li key={`${item.local_id}\u0000${item.key ?? ''}\u0000${index}`} className="break-words text-inkMuted">
            <span>{itemLineLabel(item, title)}</span>
            {liveStatus && (
              <span data-testid="start-group-item-status" className="text-inkMuted"> · 工单状态：{liveStatus}</span>
            )}
            {item.issue_id && onOpenIssue && (
              <button
                type="button"
                data-testid="start-group-open-issue"
                aria-label={`查看工单 #${item.issue_id}`}
                onClick={() => onOpenIssue(project, item.issue_id!)}
                className="ml-2 text-accent underline hover:text-ink"
              >
                查看工单 #{item.issue_id}
              </button>
            )}
          </li>
        ))}
      </ul>
      {group.phase !== 'done' && group.reason && (
        <p role="alert" className="text-danger" data-testid="start-group-reason">中断原因：{group.reason}</p>
      )}
      {group.phase !== 'done' && resumable && onResume && (
        <button type="button" data-testid="start-group-resume" onClick={onResume} disabled={disabled}
          className="rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface disabled:opacity-50">
          继续完成剩余项
        </button>
      )}
    </div>
  )
}
