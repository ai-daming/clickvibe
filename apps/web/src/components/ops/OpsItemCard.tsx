import TurnIcon, { displayPhase } from '../TurnIcon'
import { turnOf } from '../../lib/derive'
import type { Item } from '../../api/types'
import {
  ACTIVE_MEMBER_LIMIT,
  allActiveMembers,
  blockedKind,
  formatRunSeconds,
  hasRunClock,
  itemStatusLabel,
  memberCapsuleText,
  memberTitle,
  runSecondsAt,
  stageText,
  stallLine,
  upstreamCount,
} from './overviewModel'

// One 工单 card (issues #628, #677): a compact two-micro-row header so the
// issue number and dependency position lead the card, with the status
// badge, live run clock and recent activity underneath. Blocked cards show
// their display subclass, and running cards expose only the whitelisted
// ProgressSummary stage and active-member capsules. Rows read purely from
// the Item contract and fall back safely for legacy or incomplete data.
//
// Issue #841 adds an optional team entry: active member capsules and a
// generic 查看团队 action call onOpenTeam without opening the issue, while
// the card's main button and outer click keep the existing issue jump.
// OpsOverview omits the callback and keeps its legacy entry unchanged.

function badgeClass(it: Item, phase: ReturnType<typeof displayPhase>): string {
  const kind = blockedKind(it)
  if (kind === 'dependency') return 'bg-amber-100 text-amber-800'
  if (kind === 'checks' || kind === 'retry') return 'bg-accentSoft text-accent'
  if (kind === 'block') return 'bg-danger/10 text-danger'
  if (phase === 'waiting_you') return 'bg-amber-100 text-amber-800'
  if (phase === 'approving') return 'bg-violet-100 text-violet-800'
  if (it.status === 'closed') return 'bg-ok/10 text-ok'
  if (it.status === 'paused' || it.status === 'cancelled') {
    return 'bg-inkMuted/10 text-inkMuted'
  }
  return 'bg-accentSoft text-accent'
}

export default function OpsItemCard({
  item,
  downstream,
  now,
  onOpen,
  onOpenTeam,
}: {
  item: Item
  downstream: number
  now: number
  onOpen: (project: string, issue: string) => void
  /** Optional team entry (issue #841); omitted keeps the legacy card. */
  onOpenTeam?: (project: string, issue: string) => void
}) {
  const issueId = item.issue.id
  const phase = displayPhase(turnOf({ issue_id: issueId }, item).phase, item)
  const running = item.status === 'running'
  const activeAt = typeof item.progress?.active_at === 'string' ? item.progress.active_at.trim() : ''
  const reason = stallLine(item)
  const branch = typeof item.pr?.branch === 'string' ? item.pr.branch.trim() : ''
  const active = running ? allActiveMembers(item) : []
  const members = active.slice(0, ACTIVE_MEMBER_LIMIT)
  const overflow = Math.max(0, active.length - ACTIVE_MEMBER_LIMIT)
  const hidden = active.slice(ACTIVE_MEMBER_LIMIT)
  const up = upstreamCount(item)
  const down = downstream
  const openTeam = onOpenTeam
    ? (event: React.MouseEvent) => {
        event.stopPropagation()
        onOpenTeam(item.project, issueId)
      }
    : undefined

  return (
    <div
      data-testid={`ops-item-${item.project}-${issueId}`}
      onClick={() => onOpen(item.project, issueId)}
      className="w-full cursor-pointer rounded-xl bg-surfaceRaised px-3 py-2 text-left text-sm ring-1 ring-line hover:ring-accent"
    >
      <button type="button" className="block w-full text-left">
        <span className="flex items-start justify-between gap-2">
          <span className="flex min-w-0 flex-wrap items-center gap-1 text-xs text-inkMuted">
            <span className="font-medium text-ink" data-testid="issue-id">
              #{issueId}
            </span>
            <span aria-hidden="true">·</span>
            <span className="min-w-0 break-all" data-testid="issue-project">
              {item.project}
            </span>
          </span>
          <span
            className="shrink-0 whitespace-nowrap rounded bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
            data-testid="dependency-counts"
            title={`上游依赖 ${up} 个 · 下游依赖 ${down} 个`}
          >
            ↑{up} ↓{down}
          </span>
        </span>

        <span className="mt-1 flex flex-wrap items-center gap-2 text-xs">
          <span className={`inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs ${badgeClass(item, phase)}`} data-testid="status-badge">
            <TurnIcon phase={phase} />{itemStatusLabel(item)}
          </span>
          {running && hasRunClock(item) && (
            <span className="text-inkMuted" data-testid="run-time">
              累计运行 {formatRunSeconds(runSecondsAt(item, now))}
            </span>
          )}
          {activeAt && (
            <span className="text-inkMuted" data-testid="active-at">
              最近活跃 {activeAt}
            </span>
          )}
        </span>

        <span className="mt-1 block break-words font-medium text-ink">{item.issue.title}</span>

        {reason && (
          <span className="mt-1 block break-words text-xs text-inkMuted" data-testid="item-reason">
            {reason}
          </span>
        )}
      </button>

      {running && (
        <div className="mt-2 flex flex-wrap items-center gap-1" data-testid="team-progress">
          <span className="text-xs text-inkMuted" data-testid="team-stage">
            阶段：{stageText(item)}
          </span>
          {members.map((m, i) =>
            openTeam ? (
              <button
                key={`${m.id}-${i}`}
                type="button"
                className="rounded-full bg-surface px-2 py-0.5 text-xs text-ink ring-1 ring-line"
                data-testid="member-capsule"
                title={memberTitle(m)}
                onClick={openTeam}
              >
                {memberCapsuleText(m)}
              </button>
            ) : (
              <span
                key={`${m.id}-${i}`}
                className="rounded-full bg-surface px-2 py-0.5 text-xs text-ink ring-1 ring-line"
                data-testid="member-capsule"
                title={memberTitle(m)}
              >
                {memberCapsuleText(m)}
              </span>
            ),
          )}
          {overflow > 0 &&
            (openTeam ? (
              <button
                type="button"
                className="rounded-full bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
                data-testid="member-overflow"
                title={hidden.map(memberTitle).join('\n')}
                onClick={openTeam}
              >
                +{overflow}
              </button>
            ) : (
              <span
                className="rounded-full bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
                data-testid="member-overflow"
                title={hidden.map(memberTitle).join('\n')}
              >
                +{overflow}
              </span>
            ))}
          {members.length === 0 && (
            <span className="text-xs text-inkMuted" data-testid="team-empty">
              暂无活跃成员
            </span>
          )}
        </div>
      )}

      {branch && (
        <span className="mt-1 block break-all text-xs text-inkMuted" data-testid="pr-branch">
          PR 分支：{branch}
        </span>
      )}

      {openTeam && (
        <div className="mt-1">
          <button
            type="button"
            data-testid="open-team"
            className="text-xs text-accent underline"
            onClick={openTeam}
          >
            查看团队
          </button>
        </div>
      )}
    </div>
  )
}
