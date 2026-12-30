import type { RuntimeViewProps } from './contracts'
import ProjectTaskOverview from './ProjectTaskOverview'
import { Badge, Kv } from './RuntimePresentation'
import RuntimeSnapshot from './RuntimeSnapshot'
import RunnerCapabilitiesPanel from './RunnerCapabilitiesPanel'
import { formatTime, type RuntimeRunner, type RuntimeTeam } from './runtimeModel'
import {
  CAPABILITY_REASON_NAMES,
  listProbeHealth,
} from './runnerCapabilities'
import type { RunnerCapabilitiesView } from '../../api/types'

function groupTeamsByRunner(teams: RuntimeTeam[]): Map<string, RuntimeTeam[]> {
  const byRunner = new Map<string, RuntimeTeam[]>()
  for (const tm of teams) {
    const id = typeof tm.runner_id === 'string' ? tm.runner_id : ''
    const group = byRunner.get(id)
    if (group) group.push(tm)
    else byRunner.set(id, [tm])
  }
  return byRunner
}

type OpenIssue = RuntimeViewProps['onOpenIssue']

export default function RunnerTeamSection({ status, onOpenIssue, onEntryRequest }: RuntimeViewProps) {
  const { runners, teams } = status
  const teamsIncomplete = !!status.incompleteLists?.teams
  const byRunner = groupTeamsByRunner(teams)
  const runnerCards = runners.map((r, i) => {
    const group = byRunner.get(r.id) ?? []
    byRunner.delete(r.id)
    return <RunnerCard key={`${r.id}-${i}`} runner={r} teams={group} teamsIncomplete={teamsIncomplete} onOpenIssue={onOpenIssue} />
  })
  const remainingGroups = Array.from(byRunner.entries())

  return (
    <>
      {/* Issue #982: per-project running/queued counts above the runner details. */}
      <ProjectTaskOverview
        rows={status.project_tasks}
        incomplete={!!status.incompleteLists?.project_tasks}
      />
      <section aria-label="Runner 与活跃 Team" className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="min-w-0">
            <h3 className="text-sm font-semibold">Runner 与活跃 Team</h3>
            {/* Issue #1084/#1088: the entry is a pure read-only live view;
                the shortcut below only navigates to the dedicated Runner
                探针与路径配置 management subview under 系统与管理. */}
            <p className="text-xs text-inkMuted">
              纯只读实时状态：每台 Runner 正在跑哪张单、成员实时活动与探针健康。
            </p>
          </div>
          {onEntryRequest && (
            <button
              type="button"
              data-testid="runner-config-shortcut"
              onClick={() => onEntryRequest('system', 'runner-config')}
              className="flex cursor-pointer items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
            >
              前往系统与管理 →
            </button>
          )}
        </div>
      {!runners.length && !teams.length && !status.incompleteLists?.runners && !teamsIncomplete ? (
        <p className="text-sm text-inkMuted">暂无 Runner 上报，当前没有活跃 Team。</p>
      ) : (
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,23rem),1fr))] items-start gap-3">
          {runnerCards}
          {remainingGroups.map(([id, group]) => (
            <RunnerGroupCard
              key={`group-${id}`}
              id={id}
              teams={group}
              runnersIncomplete={!!status.incompleteLists?.runners}
              onOpenIssue={onOpenIssue}
            />
          ))}
        </div>
      )}
      </section>
    </>
  )
}

function ProbeHealthRow({ capabilities, online }: {
  capabilities?: RunnerCapabilitiesView; online?: boolean
}) {
  // Issue #1084 follow-up: compact per-probe health chips from the #1064
  // capability observations. An online report is live; an offline or
  // contact-unknown carrier shows the same chips flagged as last-reported
  // history, and a missing report stays explicitly unknown.
  const historical = online !== true
  const chips = listProbeHealth(capabilities)
  return (
    <div data-testid="runtime-runner-probes" className="flex flex-wrap items-center gap-1.5 text-xs">
      <span className="font-medium text-inkMuted">探针健康</span>
      {historical && capabilities && (
        <Badge tone="warn">最近上报 · 历史，不代表当前可用</Badge>
      )}
      {chips.length === 0 ? (
        <Badge>
          {online === false
            ? '离线 · 探针状态未知'
            : historical
              ? '探针状态未知'
              : capabilities
                ? '本次上报未包含探针状态'
                : '探针状态未上报'}
        </Badge>
      ) : (
        chips.map((chip, i) => (
          <Badge
            key={`${chip.label}-${i}`}
            tone={chip.state === 'ready' ? 'ok' : chip.state === 'unavailable' ? 'off' : undefined}
          >
            {chip.state === 'ready'
              ? `${chip.label} 可用`
              : chip.state === 'unavailable'
                ? `${chip.label} 不可用`
                : `${chip.label} 未知（${chip.reason ? CAPABILITY_REASON_NAMES[chip.reason] : '原因未记录'}）`}
          </Badge>
        ))
      )}
    </div>
  )
}

function RunnerCard({ runner: r, teams, teamsIncomplete, onOpenIssue }: {
  runner: RuntimeRunner; teams: RuntimeTeam[]; teamsIncomplete: boolean; onOpenIssue: OpenIssue
}) {
  const contact = r.online === undefined ? '联系状态未上报' : r.online ? '在线' : '失联'
  return (
    <article
      data-testid="runtime-runner"
      className={`min-w-0 space-y-2 rounded-lg p-3 ring-1 ${
        r.online === false ? 'bg-surface ring-danger/30' : 'bg-surfaceRaised ring-line'
      }`}
    >
      <div className="flex flex-wrap items-center gap-2">
        {r.name ? (
          <h4 className="text-sm font-semibold break-all">{r.name}</h4>
        ) : (
          <h4 className="font-mono text-sm font-semibold break-all">{r.id}</h4>
        )}
        <Badge tone={r.online === undefined ? undefined : r.online ? 'ok' : 'off'}>{contact}</Badge>
      </div>
      {r.name && <div className="text-xs text-inkMuted break-all">{r.id}</div>}
      <ProbeHealthRow capabilities={r.capabilities} online={r.online} />
      <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,9rem),1fr))] gap-x-3 gap-y-1 rounded-md bg-surface p-2">
        <div className="col-span-full text-xs font-medium text-inkMuted">
          整机共享槽位{r.online === false && ' · 最近一次上报'}
        </div>
        <Kv label="活跃 / 容量" value={`${r.active ?? '未上报'} / ${r.capacity ?? '未上报'}`} />
        {r.online && r.active !== undefined && r.capacity !== undefined && (
          <Kv label="剩余容量" value={String(Math.max(0, r.capacity - r.active))} />
        )}
        <Kv label="版本" value={r.version || '未上报'} />
        <Kv label="启动时间" value={r.started_at ? formatTime(r.started_at) : '未上报'} />
        <Kv label="最近上报" value={r.last_seen ? formatTime(r.last_seen) : '未上报'} />
      </div>
      {r.online === false && <div className="text-xs text-danger">超过失联阈值未上报。</div>}
      <RunnerCapabilitiesPanel capabilities={r.capabilities} online={r.online} />
      <TeamList teams={teams} incomplete={teamsIncomplete} onOpenIssue={onOpenIssue} />
    </article>
  )
}

function RunnerGroupCard({ id, teams, runnersIncomplete, onOpenIssue }: {
  id: string; teams: RuntimeTeam[]; runnersIncomplete: boolean; onOpenIssue: OpenIssue
}) {
  const named = id ? teams.find(tm => tm.runner_name)?.runner_name : undefined
  const label = named || id || '未记录 Runner'
  const contact = runnersIncomplete ? '心跳状态不可用' : '暂无心跳'
  return (
    <article
      data-testid="runtime-runner"
      className="min-w-0 rounded-lg bg-surface p-3 ring-1 ring-line"
    >
      <div className="mb-1 flex flex-wrap items-center gap-2">
        <h4 className="text-sm font-semibold break-all">{label}</h4>
        <Badge>{id ? contact : '未归属'}</Badge>
      </div>
      {named && id && <div className="mb-1 text-xs text-inkMuted break-all">{id}</div>}
      {id && <p className="text-xs text-inkMuted">暂无可查看的整机容量、版本和最近联系信息。</p>}
      <TeamList teams={teams} onOpenIssue={onOpenIssue} />
    </article>
  )
}

function TeamList({ teams, incomplete, onOpenIssue }: { teams: RuntimeTeam[]; incomplete?: boolean; onOpenIssue: OpenIssue }) {
  return (
    <div className="mt-2 grid gap-2 border-t border-line pt-2">
      {!teams.length ? (
        <p className="text-xs text-inkMuted">{incomplete ? '活跃 Team 信息不完整。' : '当前没有活跃 Team。'}</p>
      ) : (
        teams.map((tm, i) => <TeamCard key={`${tm.project}-${tm.issue}-${i}`} team={tm} onOpenIssue={onOpenIssue} />)
      )}
    </div>
  )
}

export function TeamIssueSource({ team, onOpenIssue }: { team: RuntimeTeam; onOpenIssue: OpenIssue }) {
  return (
    <button
      type="button"
      onClick={() => onOpenIssue(team.project, team.issue)}
      className="min-w-0 rounded text-left text-sm font-medium text-accent hover:underline focus-visible:outline focus-visible:outline-2 [overflow-wrap:anywhere]"
    >
      {team.project} · #{team.issue}{team.title ? ` · ${team.title}` : ''}
    </button>
  )
}

function TeamCard({ team: tm, onOpenIssue }: { team: RuntimeTeam; onOpenIssue: OpenIssue }) {
  const stage =
    typeof tm.stage === 'string' && tm.stage && !(tm.waiting && tm.stage === '等待答复')
      ? tm.stage
      : ''
  return (
    <div
      data-testid="runtime-team"
      className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
    >
      <TeamIssueSource team={tm} onOpenIssue={onOpenIssue} />
      <div className="my-1 flex flex-wrap items-center gap-2">
        <Badge tone={tm.started ? 'ok' : undefined}>
          {tm.started === undefined ? '启动状态未上报' : tm.started ? '已启动' : '未启动'}
        </Badge>
        {tm.waiting && <Badge tone="warn">等待答复</Badge>}
        {stage && <Badge>{stage}</Badge>}
      </div>
      <Kv label="租约心跳" value={tm.ttl_seconds === undefined ? '未上报' : `剩余 ${tm.ttl_seconds} 秒（续期即刷新）`} />
      {tm.snapshot === undefined || tm.snapshot === null ? (
        <div className="mt-2 text-xs text-inkMuted">
          当前运行尚未上报运行状态。
        </div>
      ) : (
        <RuntimeSnapshot snapshot={tm.snapshot} />
      )}
    </div>
  )
}
