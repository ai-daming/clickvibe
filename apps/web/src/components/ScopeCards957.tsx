import type { ActiveScopeView, ScopeItemOutcomeView, StartGroupView } from '../api/types'
import { groupCountsText, groupPhaseLabel, itemStateLabel, scopeItemCount } from './scopeGroups957'

// Issue #957: Web presentation of the conversation's active multi-item
// scope and its persisted per-start receipts. Both panels render only
// server facts; the start action reuses the existing start-round flow, and
// each start group stays distinct — a later start never replaces an
// earlier group's recorded numbers.

function depsLabel(item: { depends_on?: string[] }) {
  if (!item.depends_on?.length) return undefined
  return `依赖 ${item.depends_on.join('、')}`
}

function itemLineLabel(item: ScopeItemOutcomeView) {
  const parts = [item.issue_id ? `#${item.issue_id}` : item.local_id, itemStateLabel(item.state)]
  if (item.withdrawn) parts.push('已撤回，不参与放行')
  const deps = depsLabel(item)
  if (deps) parts.push(deps)
  return parts.join(' · ')
}

// The current scope panel: exact item count, per-item titles, dependencies
// and reuse choices, and exactly one start entry bound to the round token.
export function ActiveScopeCard({ active, disabled, onStart }: {
  active: ActiveScopeView
  disabled?: boolean
  onStart: () => void
}) {
  const undecided = active.scope.items.filter((item) =>
    item.decision !== 'new' && !(item.decision === 'reuse' && item.reuse) &&
    (item.duplicates?.length ?? 0) > 0)
  return (
    <div className="space-y-2 rounded-xl bg-accentSoft px-3 py-2 text-sm" data-testid="active-scope">
      <p className="font-medium">本次范围共 {scopeItemCount(active)} 项工单。</p>
      <ul className="space-y-1" data-testid="active-scope-items">
        {active.scope.items.map((item) => {
          const deps = depsLabel(item)
          const reuse = item.decision === 'reuse' && item.reuse ? `沿用 #${item.reuse}` : undefined
          const dup = item.decision !== 'reuse' && (item.duplicates?.length ?? 0) > 0
            ? `待选择：相似工单 ${item.duplicates!.map((d) => `#${d.id}`).join('、')}`
            : undefined
          return (
            <li key={item.local_id} className="break-words">
              <span className="font-medium">{item.title}</span>
              {deps && <span className="text-inkMuted">（{deps}）</span>}
              {reuse && <span className="text-inkMuted">（{reuse}）</span>}
              {dup && <span className="text-inkMuted">（{dup}）</span>}
            </li>
          )
        })}
      </ul>
      {active.paused ? (
        <p role="status" data-testid="scope-paused">已按你的要求暂缓，本范围暂不能开工；需要继续时可再确认。</p>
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
// recorded; each keeps its own counts, reason and resume hint even after a
// later start or an interruption.
export function StartGroupCard({ group, resumable, onResume }: {
  group: StartGroupView
  resumable?: boolean
  onResume?: () => void
}) {
  return (
    <div className="space-y-1 rounded-xl bg-surfaceRaised px-3 py-2 text-sm ring-1 ring-line" data-testid="start-group">
      <p className="font-medium">
        开工组 {group.id} · {groupPhaseLabel(group.phase)} · {groupCountsText(group)}
      </p>
      <ul className="space-y-0.5">
        {group.items.map((item) => (
          <li key={item.local_id} className="break-words text-inkMuted">{itemLineLabel(item)}</li>
        ))}
      </ul>
      {group.phase === 'failed' && group.reason && (
        <p role="alert" className="text-danger" data-testid="start-group-reason">中断原因：{group.reason}</p>
      )}
      {group.phase === 'failed' && resumable && onResume && (
        <button type="button" data-testid="start-group-resume" onClick={onResume}
          className="rounded-md border border-line px-2 py-0.5 text-xs text-ink hover:bg-surface">
          继续完成剩余项
        </button>
      )}
    </div>
  )
}
