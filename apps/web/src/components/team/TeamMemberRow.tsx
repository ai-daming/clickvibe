import { memberDisplayName } from './memberDetailModel'
import type { OpsLocateTarget } from '../ops/contracts'
import { logTarget, usageTarget } from '../replay/locateTargets'
import type { TeamMemberSummary, TeamSurfaceScope } from './contracts'
import {
  actionContent,
  actionKindLabel,
  actionRoundLabel,
  formatActionTime,
  memberActions,
  memberActionsEmptyText,
  memberActivityLine,
  memberDurationText,
  memberHeading,
  memberIdentityLine,
  memberModelDisplay,
  memberUsageText,
  usageCountsText,
} from './format'

export interface TeamMemberRowProps {
  scope: TeamSurfaceScope
  member: TeamMemberSummary
  variant: 'rail' | 'dialog'
  /** True when some source for this member is known incomplete/failed. */
  incomplete: boolean
  onSelect?: () => void
  onLocate?: (target: OpsLocateTarget) => void
}

function ActiveBadge() {
  return (
    <span className="rounded-full bg-ok/10 px-1.5 py-0.5 text-[11px] text-ok">在岗</span>
  )
}

export default function TeamMemberRow({
  scope,
  member,
  variant,
  incomplete,
  onSelect,
  onLocate,
}: TeamMemberRowProps) {
  const heading = memberHeading(member)
  const identity = memberIdentityLine(member)
  const activity = memberActivityLine(member)
  const model = memberModelDisplay(member)
  const duration = memberDurationText(member, incomplete)
  const usageText = memberUsageText(member, incomplete)
  const usageCounts = usageCountsText(member.usage)
  const limit = variant === 'rail' ? 1 : 3
  const actions = memberActions(member, limit)
  const actionsEmpty = memberActionsEmptyText(member, incomplete)
  const session = (member.session ?? '').trim()
  const agent = (member.id ?? '').trim()

  const main = (
    <div className="min-w-0 space-y-1">
      <div className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-1.5">
          <span className="break-words text-sm font-medium" data-testid="team-member-heading">
            {heading}
          </span>
          {member.active && <ActiveBadge />}
        </div>
        {variant === 'dialog' && <span className="shrink-0 text-inkMuted" aria-hidden="true">›</span>}
      </div>
      {member.goal && (
        <p className="line-clamp-2 break-words text-xs" title={member.goal}>
          <span className="text-inkMuted">目标：</span>
          <span>{member.goal}</span>
        </p>
      )}
      <p className="break-words text-xs text-inkMuted" data-testid="team-member-identity">
        {identity}
      </p>
      <div className="space-y-0.5 text-xs" data-testid="team-member-facts">
        <p className="break-words">
          <span className="text-inkMuted">当前状态：</span>
          <span data-testid="team-member-state">{activity}</span>
        </p>
        <div
          className={
            variant === 'dialog'
              ? 'grid grid-cols-1 gap-x-3 gap-y-0.5 sm:grid-cols-3'
              : 'space-y-0.5'
          }
        >
          <p className="break-words" data-testid="team-member-model">
            <span className="text-inkMuted">{model.label}：</span>
            <span title={model.title}>{model.value}</span>
          </p>
          <p className="break-words" data-testid="team-member-duration">
            <span className="text-inkMuted">工作时长：</span>
            <span>{duration}</span>
          </p>
          <p className="break-words" data-testid="team-member-usage">
            <span className="text-inkMuted">已报 Tokens：</span>
            <span>{usageText}</span>
          </p>
        </div>
        {usageCounts && (
          <p className="break-words text-[11px] text-inkMuted" data-testid="team-member-usage-counts">
            {usageCounts}
          </p>
        )}
      </div>
      <div className="border-t border-line pt-1.5" data-testid="team-member-actions">
        <div className="mb-0.5 text-[11px] font-medium text-inkMuted">
          {variant === 'rail' ? '最新动作' : '最近动作 · 最新在前'}
        </div>
        {actions.length > 0 ? (
          <ol className="space-y-1" aria-label="最近动作，最新在前">
            {actions.map((a, index) => {
              const round = actionRoundLabel(a)
              const content = actionContent(a)
              return (
                <li
                  key={a.id ? `${a.id}-${index}` : `${a.time}-${a.kind}-${index}`}
                  className="flex flex-wrap items-baseline gap-x-1.5 gap-y-0.5 text-xs"
                  data-testid="team-action"
                >
                  <time className="shrink-0 text-inkMuted" dateTime={a.time}>
                    {formatActionTime(a.time)}
                  </time>
                  <span className="shrink-0 font-medium" data-testid="team-action-kind">
                    {actionKindLabel(a.kind)}
                  </span>
                  {round && <span className="shrink-0 text-[11px] text-inkMuted">{round}</span>}
                  <span className="line-clamp-2 min-w-0 break-words" title={content}>
                    {content}
                  </span>
                </li>
              )
            })}
          </ol>
        ) : (
          <p className="text-xs text-inkMuted" data-testid="team-member-actions-empty">
            {actionsEmpty}
          </p>
        )}
      </div>
    </div>
  )

  const locateFooter =
    onLocate && agent ? (
      <div className="mt-1.5 flex flex-wrap items-center gap-2 border-t border-line pt-1.5 text-[11px]">
        {session !== '' && (
          <button
            type="button"
            className="rounded border border-line px-1.5 py-0.5 hover:text-ink"
            onClick={() =>
              onLocate(logTarget(scope.project, scope.issue, { session, agent }))
            }
          >
            定位成员日志
          </button>
        )}
        <button
          type="button"
          className="rounded border border-line px-1.5 py-0.5 hover:text-ink"
          onClick={() => onLocate(usageTarget(scope.project, scope.issue, { agent }))}
        >
          查看成员用量
        </button>
      </div>
    ) : null

  return (
    <li
      className="min-w-0 rounded-lg bg-surfaceRaised p-2.5 ring-1 ring-line"
      data-testid="team-member"
      data-member-session={member.session}
      data-member-id={member.id}
    >
      {onSelect ? (
        <button
          type="button"
          className="block w-full rounded text-left focus:outline-none focus-visible:ring-2 focus-visible:ring-accent"
          onClick={onSelect}
          aria-label={`查看成员详情：${memberDisplayName(member)}`}
        >
          {main}
        </button>
      ) : (
        main
      )}
      {locateFooter}
    </li>
  )
}
