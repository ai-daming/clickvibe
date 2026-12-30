import TurnIcon, { displayPhase } from '../TurnIcon'
import { turnOf } from '../../lib/derive'
import type { Item } from '../../api/types'
import type { MemberCapsule } from './overviewModel'
import {
  outcomeBadgeClass,
  outcomeBadgePhase,
  outcomeLabel,
} from './historyModel'
import {
  blockedKind,
  firstStartCellText,
  progressCellText,
  rowStatusLabel,
  runnerCellText,
  runCellText,
  teamCellText,
  teamEntryMembers,
  teamEntryOverflow,
  tokensCellText,
  upstreamCountOf,
  updatedCellText,
} from './projectListModel'
import { memberCapsuleText, memberTitle } from './overviewModel'
import PixelAvatar from '../PixelAvatar'

// One project 工单列表 row (issue #842). Wide screens align one row per
// issue across the columns 状态 / 编号·标题 / 进展或等待原因 / 团队·Runner /
// 首次开始 / 累计运行 / 已报 Tokens / 更新时间; narrow screens fold the same
// cells into two layers — status, title, progress and updated time first,
// then team/runner, first start, run clock and tokens.
//
// Click contract: the title opens the issue; the member capsules — the
// avatars — and 查看团队 open only the team dialog. The row itself is never
// a click target, so both outcomes stay distinct. A caller may pass
// onPreview to add a named 预览 button (e.g. the workbench live detail
// panel); the button stops propagation so it never triggers the row's
// open action.

function badgeClass(it: Item, phase: ReturnType<typeof displayPhase>): string {
  // #843: an evidence-backed terminal outcome wins over every derived phase —
  // a closed-without-delivery record must not read 已交付.
  if (it.outcome) return outcomeBadgeClass(it.outcome)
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

// DOM order follows the desktop columns; max-md:order-* arranges the same
// cells into the two mobile layers.
const GRID =
  'grid gap-x-3 gap-y-1 px-3 py-2 ' +
  'md:grid-cols-[7.5rem_minmax(14rem,2.2fr)_minmax(9rem,1.6fr)_9rem_9.5rem_6.5rem_10rem_9.5rem] ' +
  'max-md:grid-cols-2 max-md:items-start'

// Literal class names so Tailwind's scanner keeps every variant.
const MOBILE_ORDERS = [
  'max-md:order-1',
  'max-md:order-2',
  'max-md:order-3',
  'max-md:order-4',
  'max-md:order-5',
  'max-md:order-6',
  'max-md:order-7',
  'max-md:order-8',
]

function Cell({
  children,
  mobileOrder,
  testId,
  className = '',
}: {
  children: React.ReactNode
  mobileOrder: number
  testId?: string
  className?: string
}) {
  return (
    <div
      data-testid={testId}
      className={`min-w-0 text-xs ${MOBILE_ORDERS[mobileOrder - 1]} ${className}`}
    >
      {children}
    </div>
  )
}

/** A narrow-screen column label above one value; hidden on desktop. */
function MLabel({ text }: { text: string }) {
  return <span className="md:hidden text-inkMuted">{text}</span>
}

export default function ProjectIssueRow({
  item,
  now,
  onOpen,
  onOpenTeam,
  onPreview,
  previewing = false,
}: {
  item: Item
  now: number
  onOpen: (project: string, issue: string) => void
  onOpenTeam?: (project: string, issue: string) => void
  /** Show a named 预览 button that selects the row without leaving the caller. */
  onPreview?: (project: string, issue: string) => void
  previewing?: boolean
}) {
  const issueId = item.issue.id
  // Terminal outcome (#843): the badge shows the evidence-backed state and
  // keeps the row's existing 讨论 (title) and 团队 entrances; no execution
  // action is offered from the row itself.
  const outcome = outcomeLabel(item.outcome)
  const phase = outcome
    ? outcomeBadgePhase(item.outcome)!
    : displayPhase(turnOf({ issue_id: issueId }, item).phase, item)
  const progress = progressCellText(item)
  const members = teamEntryMembers(item)
  const overflow = teamEntryOverflow(item)
  const openTeam = onOpenTeam
    ? (event: React.MouseEvent) => {
        event.stopPropagation()
        onOpenTeam(item.project, issueId)
      }
    : undefined
  const up = upstreamCountOf(item)

  const titleButton = (
    <button
      type="button"
      data-testid="open-issue"
      className="block w-full text-left font-medium text-ink underline-offset-2 hover:underline"
      onClick={(event) => {
        event.stopPropagation()
        onOpen(item.project, issueId)
      }}
    >
      {item.issue.title}
    </button>
  )

  const previewButton = onPreview ? (
    <button
      type="button"
      data-testid={`preview-issue-${item.project}-${issueId}`}
      aria-pressed={previewing}
      className="rounded bg-surface px-1.5 py-0.5 text-xs text-accent ring-1 ring-line hover:ring-accent"
      onClick={(event) => {
        event.stopPropagation()
        onPreview(item.project, issueId)
      }}
    >
      {previewing ? '预览中' : '预览'}
    </button>
  ) : null

  const memberButtons = members.map((m: MemberCapsule, i) =>
    openTeam ? (
      <button
        key={`${m.id}-${i}`}
        type="button"
        data-testid="member-capsule"
        className="rounded-full bg-surface px-2 py-0.5 text-xs text-ink ring-1 ring-line"
        title={memberTitle(m)}
        onClick={openTeam}
      >
        <PixelAvatar name={m.id} role={m.roleLabel} />
        {memberCapsuleText(m)}
      </button>
    ) : (
      <span
        key={`${m.id}-${i}`}
        data-testid="member-capsule"
        className="rounded-full bg-surface px-2 py-0.5 text-xs text-ink ring-1 ring-line"
        title={memberTitle(m)}
      >
        <PixelAvatar name={m.id} role={m.roleLabel} />
        {memberCapsuleText(m)}
      </span>
    ),
  )

  return (
    <li>
      <div
        data-testid={`ops-item-${item.project}-${issueId}`}
        onClick={() => onOpen(item.project, issueId)}
        className={`w-full cursor-pointer rounded-xl bg-surfaceRaised text-sm ring-1 ring-line hover:ring-accent ${GRID}`}
      >
        {/* 状态 */}
        <Cell mobileOrder={1} testId={`status-cell-${item.project}-${issueId}`}>
          <span
            className={`inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-xs ${badgeClass(item, phase)}`}
            data-testid="status-badge"
          >
            <TurnIcon phase={phase} />
            {outcome ?? rowStatusLabel(item)}
          </span>
        </Cell>

        {/* 编号 / 标题 */}
        <Cell mobileOrder={2} className="max-md:col-span-2">
          <span className="flex flex-wrap items-center gap-1.5">
            <span className="flex flex-wrap items-center gap-1 text-xs text-inkMuted">
              <span className="font-medium text-ink" data-testid="issue-id">
                #{issueId}
              </span>
              <span aria-hidden="true">·</span>
              <span data-testid="issue-project">{item.project}</span>
              <span
                className="rounded bg-surface px-1.5 py-0.5 ring-1 ring-line"
                data-testid="dependency-counts"
                title={`上游依赖 ${up} 个`}
              >
                ↑{up}
              </span>
            </span>
            {previewButton}
          </span>
          {titleButton}
        </Cell>

        {/* 进展 / 等待原因 */}
        <Cell mobileOrder={3} className="max-md:col-span-2 text-inkMuted" testId="progress-cell">
          {progress}
        </Cell>

        {/* 团队 / Runner */}
        <Cell mobileOrder={5} testId="team-cell">
          <MLabel text="团队 / Runner" />
          <span className="text-inkMuted" data-testid="team-cell-text">
            {teamCellText(item)} · {runnerCellText()}
          </span>
          <span className="mt-1 flex flex-wrap items-center gap-1">
            {memberButtons}
            {overflow > 0 &&
              (openTeam ? (
                <button
                  type="button"
                  data-testid="member-overflow"
                  className="rounded-full bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
                  onClick={openTeam}
                >
                  +{overflow}
                </button>
              ) : (
                <span
                  data-testid="member-overflow"
                  className="rounded-full bg-surface px-1.5 py-0.5 text-xs text-inkMuted ring-1 ring-line"
                >
                  +{overflow}
                </span>
              ))}
            {openTeam && (
              <button
                type="button"
                data-testid="open-team"
                className="text-xs text-accent underline"
                onClick={openTeam}
              >
                查看团队
              </button>
            )}
          </span>
        </Cell>

        {/* 首次开始 */}
        <Cell mobileOrder={6} testId="first-start-cell">
          <MLabel text="首次开始" />
          <span className="text-inkMuted">{firstStartCellText(item)}</span>
        </Cell>

        {/* 累计运行 */}
        <Cell mobileOrder={7} testId="run-cell">
          <MLabel text="累计运行" />
          <span className="text-inkMuted">{runCellText(item, now)}</span>
        </Cell>

        {/* 已报 Tokens */}
        <Cell mobileOrder={8} testId="tokens-cell">
          <MLabel text="已报 Tokens" />
          <span className="text-inkMuted">{tokensCellText(item)}</span>
        </Cell>

        {/* 更新时间 */}
        <Cell mobileOrder={4} testId="updated-cell">
          <MLabel text="更新时间" />
          <span className="text-inkMuted">{updatedCellText(item)}</span>
        </Cell>
      </div>
    </li>
  )
}
