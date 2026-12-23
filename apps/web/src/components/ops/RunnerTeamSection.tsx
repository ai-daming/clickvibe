import type { RunnerStatusView, TeamStatusView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { Badge, Kv } from './RuntimePresentation'
import RuntimeSnapshot from './RuntimeSnapshot'
import { formatTime, isValidTeamSnapshot } from './runtimeModel'

function groupTeamsByRunner(teams: TeamStatusView[]): Map<string, TeamStatusView[]> {
  const byRunner = new Map<string, TeamStatusView[]>()
  for (const tm of teams) {
    const id = typeof tm.runner_id === 'string' ? tm.runner_id : ''
    const group = byRunner.get(id)
    if (group) group.push(tm)
    else byRunner.set(id, [tm])
  }
  return byRunner
}

export default function RunnerTeamSection({ status }: RuntimeViewProps) {
  const { runners, teams } = status
  const byRunner = groupTeamsByRunner(teams)
  const runnerCards = runners.map((r, i) => {
    const group = byRunner.get(r.id) ?? []
    byRunner.delete(r.id)
    return <RunnerCard key={`${r.id}-${i}`} runner={r} teams={group} />
  })
  const remainingGroups = Array.from(byRunner.entries())

  return (
    <section aria-label="Runner 与活跃 Team" className="space-y-2">
      <h3 className="text-sm font-semibold">Runner 与活跃 Team</h3>
      {!runners.length && !teams.length ? (
        <p className="text-sm text-inkMuted">暂无 Runner 上报，当前没有活跃 Team。</p>
      ) : (
        <div className="grid items-start gap-2 sm:grid-cols-2 lg:grid-cols-3">
          {runnerCards}
          {remainingGroups.map(([id, group]) => (
            <RunnerGroupCard key={`group-${id}`} id={id} teams={group} />
          ))}
        </div>
      )}
    </section>
  )
}

function RunnerCard({ runner: r, teams }: { runner: RunnerStatusView; teams: TeamStatusView[] }) {
  const name = typeof r.name === 'string' && r.name ? r.name : ''
  return (
    <div
      data-testid="runtime-runner"
      className={`rounded-lg p-3 ring-1 ${
        r.online ? 'bg-surfaceRaised ring-line' : 'bg-surface ring-danger/30'
      }`}
    >
      <div className="mb-1 flex flex-wrap items-center gap-2">
        {name ? (
          <span className="text-sm font-medium break-all">{name}</span>
        ) : (
          <code className="text-sm break-all">{r.id}</code>
        )}
        <Badge tone={r.online ? 'ok' : 'off'}>{r.online ? '在线' : '失联'}</Badge>
      </div>
      {name && <div className="mb-1 text-xs text-inkMuted break-all">{r.id}</div>}
      <Kv label="活跃 / 容量" value={`${r.active} / ${r.capacity}`} />
      <Kv label="版本" value={r.version || '—'} />
      {r.online && <Kv label="剩余容量" value={String(Math.max(0, r.capacity - r.active))} />}
      <Kv label="启动时间" value={formatTime(r.started_at)} />
      <Kv label="最近上报" value={formatTime(r.last_seen)} />
      {!r.online && <div className="mt-1 text-xs text-danger">超过失联阈值未上报。</div>}
      <TeamList teams={teams} />
    </div>
  )
}

function RunnerGroupCard({ id, teams }: { id: string; teams: TeamStatusView[] }) {
  const namedTeam = teams.find(
    (tm) => typeof tm.runner_name === 'string' && tm.runner_name,
  )
  const named = namedTeam && typeof namedTeam.runner_name === 'string' ? namedTeam.runner_name : ''
  const label = named || id || '未记录 Runner'
  return (
    <div
      data-testid="runtime-runner"
      className="rounded-lg bg-surface p-3 ring-1 ring-line"
    >
      <div className="mb-1 flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium break-all">{label}</span>
        {id && <Badge>暂无心跳</Badge>}
      </div>
      {named && id && <div className="mb-1 text-xs text-inkMuted break-all">{id}</div>}
      <TeamList teams={teams} />
    </div>
  )
}

function TeamList({ teams }: { teams: TeamStatusView[] }) {
  return (
    <div className="mt-2 grid gap-2 border-t border-line pt-2">
      {!teams.length ? (
        <p className="text-xs text-inkMuted">当前没有活跃 Team。</p>
      ) : (
        teams.map((tm, i) => <TeamCard key={`${tm.project}-${tm.issue}-${i}`} team={tm} />)
      )}
    </div>
  )
}

function TeamCard({ team: tm }: { team: TeamStatusView }) {
  const stage =
    typeof tm.stage === 'string' && tm.stage && !(tm.waiting && tm.stage === '等待答复')
      ? tm.stage
      : ''
  return (
    <div
      data-testid="runtime-team"
      className="rounded-lg bg-surfaceRaised p-3 ring-1 ring-line"
    >
      <div className="mb-1 flex flex-wrap items-center gap-2">
        <span className="text-sm font-medium">
          {tm.project} · #{tm.issue}
        </span>
        <Badge tone={tm.started ? 'ok' : undefined}>{tm.started ? '已启动' : '未启动'}</Badge>
        {tm.waiting && <Badge tone="warn">等待答复</Badge>}
        {stage && <Badge>{stage}</Badge>}
      </div>
      {typeof tm.title === 'string' && tm.title && (
        <div className="text-xs text-inkMuted break-words">{tm.title}</div>
      )}
      <Kv label="租约心跳" value={`剩余 ${tm.ttl_seconds} 秒（续期即刷新）`} />
      {tm.snapshot === undefined || tm.snapshot === null ? (
        <div className="mt-2 text-xs text-inkMuted">
          当前运行尚未上报运行状态（刚启动或旧版进程运行中）。
        </div>
      ) : isValidTeamSnapshot(tm.snapshot) ? (
        <RuntimeSnapshot snapshot={tm.snapshot} />
      ) : (
        <div className="mt-2 text-xs text-danger">运行状态内容异常，已拒绝展示。</div>
      )}
    </div>
  )
}
