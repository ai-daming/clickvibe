import { hasOpenRun, hasRunClock, runSecondsAt } from '../../lib/issueRunClock'
import { useRunClock } from '../../lib/useRunClock'
import type { TeamDetailData, TeamSurfaceScope } from './contracts'
import {
  firstStartKindLabel,
  firstStartLabel,
  formatInstant,
  gapLine,
  noticeLine,
  runSecondsLabel,
  runnerLabel,
  usageTokenText,
} from './format'

interface TeamIssueSummaryProps {
  scope: TeamSurfaceScope
  data: TeamDetailData | null
  loading?: boolean
  variant: 'rail' | 'dialog'
}

/** Issue-level scope facts shared by the rail summary and dialog overview. */
export default function TeamIssueSummary({
  scope,
  data,
  loading,
  variant,
}: TeamIssueSummaryProps) {
  const placeholder = loading && !data ? '读取中…' : '未记录'
  const runner = data ? runnerLabel(data.runner) : placeholder
  const firstStart = data ? firstStartLabel(data.firstStart, data.startMissing) : placeholder
  const firstStartKind = firstStartKindLabel(data?.firstStart)
  const clock = {
    run_seconds: data?.runSeconds,
    run_started_at: data?.runStartedAt,
    run_until: data?.runUntil,
  }
  const open = hasOpenRun(clock)
  const now = useRunClock(open)
  let run = hasRunClock(clock) ? runSecondsLabel(runSecondsAt(clock, now)) : placeholder
  if (!open && data?.snapshot?.paused === true && run !== '未记录') run = `${run} · 计时已暂停`
  const runTitle =
    data?.runStartedAt && formatInstant(data.runStartedAt) !== '时间未记录'
      ? `当前执行段自 ${formatInstant(data.runStartedAt)} 起`
      : undefined
  const usage = data ? usageTokenText(data.usage) : placeholder

  const rows: { label: string; value: string; title?: string }[] =
    variant === 'dialog'
      ? [
          { label: '项目', value: scope.project || '未记录' },
          { label: '工单', value: scope.issue ? `#${scope.issue}` : '未记录' },
          { label: 'Runner', value: runner },
          { label: '首次开始', value: firstStart, title: firstStartKind },
          { label: '累计运行', value: run, title: runTitle },
          { label: '已报总量', value: usage },
        ]
      : [
          { label: 'Runner', value: runner },
          { label: '首次开始', value: firstStart, title: firstStartKind },
          { label: '累计运行', value: run, title: runTitle },
          { label: '已报 Tokens', value: usage },
        ]

  if (data && (data.runHistoryIncomplete || (!data.groups.length && (data.runSeconds ?? 0) > 0))) {
    rows.push({ label: '旧轮次耗时', value: '未记录' })
  }

  return (
    <dl
      className={
        variant === 'dialog'
          ? 'grid grid-cols-2 gap-x-4 gap-y-1.5 rounded-lg bg-surfaceRaised p-3 text-xs ring-1 ring-line sm:grid-cols-3'
          : 'grid grid-cols-2 gap-x-3 gap-y-1 rounded-lg bg-surface p-2 text-xs ring-1 ring-line'
      }
      data-testid={variant === 'dialog' ? 'team-dialog-summary' : 'team-rail-summary'}
    >
      {rows.map((row) => (
        <div key={row.label} className="min-w-0">
          <dt className="text-inkMuted">{row.label}</dt>
          <dd className="break-words" title={row.title}>
            {row.value}
          </dd>
        </div>
      ))}
    </dl>
  )
}

/** Local failures/gaps/hints; they never replace verified facts. */
export function TeamNotices({ data }: { data: TeamDetailData | null }) {
  if (!data) return null
  const lines: { key: string; testId: string; text: string; section?: string }[] = []
  for (const [index, notice] of (data.notices ?? []).entries()) {
    lines.push({
      key: `notice-${notice.section}-${index}`,
      testId: 'team-notice',
      section: notice.section,
      text: noticeLine(notice),
    })
  }
  for (const [index, gap] of (data.gaps ?? []).entries()) {
    lines.push({
      key: `gap-${index}`,
      testId: 'team-archive-gap',
      section: 'collaboration',
      text: `归档缺口：${gapLine(gap)}`,
    })
  }
  if (data.archiveIncomplete) {
    lines.push({
      key: 'archive-incomplete',
      testId: 'team-archive-incomplete',
      section: 'collaboration',
      text: '协作记录归档不完整：未显示的记录无法证明不存在。',
    })
  }
  for (const [index, gap] of (data.usage?.gaps ?? []).entries()) {
    lines.push({
      key: `usage-gap-${index}`,
      testId: 'team-usage-gap',
      section: 'usage',
      text: `用量归档缺口：${gapLine(gap)}`,
    })
  }
  if (typeof data.unattributed === 'number' && data.unattributed > 0) {
    lines.push({
      key: 'unattributed',
      testId: 'team-unattributed',
      section: 'collaboration',
      text: `有 ${data.unattributed} 条历史事件无法归属到具体成员（缺少运行 session 记录），未按姓名合并。`,
    })
  }
  if (lines.length === 0) return null
  return (
    <div
      className="space-y-1 rounded-lg bg-accentSoft px-2.5 py-1.5 text-xs text-accent"
      data-testid="team-notices"
    >
      {lines.map((line) => (
        <p
          key={line.key}
          role="note"
          data-testid={line.testId}
          data-section={line.section}
          className="break-words"
        >
          {line.text}
        </p>
      ))}
    </div>
  )
}
