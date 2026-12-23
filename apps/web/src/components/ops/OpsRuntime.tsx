import { RefreshCw } from 'lucide-react'
import ProjectQueue, { RuntimeProjectCard } from './ProjectQueue'
import { useCallback, useEffect, useRef, useState } from 'react'
import { apiGet } from '../../api/client'
import type {
  AuditGapView,
  AuditPreservationView,
  ChannelStatusView,
  ProjectStatusView,
  QueueEntryView,
  RunnerStatusView,
  StatusResponse,
  TeamStatusView,
} from '../../api/types'
import type { OpsViewProps } from './contracts'
import RuntimeSnapshot from './RuntimeSnapshot'
import {
  FEISHU_NAMES,
  INTAKE_NAMES,
  STAGE_NAMES,
  WAIT_KIND_NAMES,
  formatTime,
  isValidTeamSnapshot,
  knownName,
  normalizeStatus,
  summaryLine,
} from './runtimeModel'

// 运行态: the read-only system overview backed by GET /api/status. Every
// read goes through apiGet (cache: 'no-store') and its redacted error
// contract; failures clear the old snapshot and show a local error with a
// retry entry instead of leaking the server body. Polling runs every 10s
// while the view is mounted and the document is visible, pauses when hidden,
// and refreshes immediately on becoming visible again. A generation ticket
// makes late responses from an earlier request or unmount inert.

const REFRESH_MS = 10_000

export default function OpsRuntime({ lockedProject, project, onOpenIssue }: OpsViewProps) {
  const title = lockedProject ? '合并队列' : '运行态'
  const [status, setStatus] = useState<StatusResponse | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [meta, setMeta] = useState('运行态每 10 秒自动刷新。')
  const gen = useRef(0)
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)

  const clearTimer = useCallback(() => {
    if (timer.current) {
      clearTimeout(timer.current)
      timer.current = null
    }
  }, [])

  const load = useCallback(async () => {
    clearTimer()
    const mine = ++gen.current
    try {
      const raw = await apiGet<unknown>('/api/status')
      if (mine !== gen.current || document.hidden) return
      const next = normalizeStatus(raw)
      if (!next) {
        setStatus(null)
        setError('运行态数据异常，已清除旧数据。')
        setMeta('未显示运行态数据。')
      } else {
        setStatus(next)
        setError(null)
        setMeta(`更新于 ${new Date().toLocaleTimeString()}，每 10 秒自动刷新。`)
      }
    } catch (err) {
      if (mine !== gen.current || document.hidden) return
      setStatus(null)
      setError(err instanceof Error ? `运行态读取失败：${err.message}` : '运行态读取失败')
      setMeta('未显示运行态数据。')
    } finally {
      if (mine === gen.current && !document.hidden) {
        timer.current = setTimeout(() => {
          timer.current = null
          void load()
        }, REFRESH_MS)
      }
    }
  }, [clearTimer])

  useEffect(() => {
    const onVisibility = () => {
      if (document.hidden) {
        gen.current++
        clearTimer()
        return
      }
      void load()
    }
    document.addEventListener('visibilitychange', onVisibility)
    void load()
    return () => {
      document.removeEventListener('visibilitychange', onVisibility)
      gen.current++
      clearTimer()
    }
  }, [load, clearTimer])

  const selected = lockedProject ? status?.projects.find(p => p.name === project) : undefined
  return (
    <section aria-label={title} className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">{title}</h2>
        {selected && !selected.queue_error && (
          <span className="rounded-md bg-surface px-2 py-0.5 text-sm font-medium tabular-nums text-inkMuted">
            {selected.queue.length}
          </span>
        )}
        {!lockedProject && <span className="text-xs text-inkMuted" data-testid="runtime-meta">{meta}</span>}
        <button
          type="button"
          onClick={() => void load()}
          aria-label={lockedProject ? '刷新合并队列' : '手动刷新运行态'}
          className="ml-auto flex items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
        >
          {lockedProject && <RefreshCw size={14} />}
          刷新
        </button>
      </div>
      {error && (
        <div
          role="alert"
          data-testid="runtime-error"
          className="flex flex-wrap items-center gap-2 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger"
        >
          <span>{error}</span>
          {lockedProject && (
            <span data-testid="runtime-queue-error-scope" className="break-words text-xs">
              项目 {project || '未指定'} 的合并队列读取范围：GET /api/status 项目列表（合并队列）。
            </span>
          )}
          <button
            type="button"
            onClick={() => void load()}
            className="rounded-md border border-danger/40 px-2 py-0.5 text-xs"
          >
            重试
          </button>
        </div>
      )}
      {!status && !error && <p className="text-sm text-inkMuted">正在加载运行态…</p>}
      {!status && error && <p className="text-sm text-inkMuted">未显示运行态数据，可点击重试。</p>}
      {status && (lockedProject ? (
        <>
          <ProjectQueue project={selected} projectName={project}>
            {selected && (
              <QueueRows
                projectName={selected.name}
                entries={selected.queue}
                onOpenIssue={onOpenIssue}
              />
            )}
          </ProjectQueue>
          <p className="text-xs text-inkMuted" data-testid="runtime-meta">{meta}</p>
          <p className="text-xs text-inkMuted" data-testid="runtime-queue-note">
            队列只表示当前合并顺序；进入工单后点“协作记录”核对交付（已批准、等待合并、实际合入和平台回执），队列中没有记录不等于已合入。
          </p>
        </>
      ) : <RuntimeData status={status} onOpenIssue={onOpenIssue} />)}
    </section>
  )
}

function Kv({ label, value }: { label: string; value: string }) {
  return (
    <div className="text-sm">
      <span className="text-inkMuted">{label}：</span>
      <span className="break-words">{value}</span>
    </div>
  )
}

function Badge({ children, tone }: { children: string; tone?: 'ok' | 'off' | 'warn' }) {
  const cls =
    tone === 'ok'
      ? 'bg-ok/10 text-ok'
      : tone === 'off'
        ? 'bg-danger/10 text-danger'
        : tone === 'warn'
          ? 'bg-accentSoft text-accent'
          : 'bg-surface text-inkMuted ring-1 ring-line'
  return <span className={`rounded-full px-2 py-0.5 text-xs ${cls}`}>{children}</span>
}

function RuntimeData({
  status,
  onOpenIssue,
}: {
  status: StatusResponse
  onOpenIssue: OpsViewProps['onOpenIssue']
}) {
  return (
    <div className="space-y-5" data-testid="runtime-data">
      <p className="text-sm font-medium" data-testid="runtime-summary">
        {summaryLine(status.runners)}
      </p>
      <RunnerTeamSection runners={status.runners} teams={status.teams} />
      <ProjectSection projects={status.projects} onOpenIssue={onOpenIssue} />
      <ChannelSection channels={status.channels} />
      <AuditPreservationSection audit={status.audit_preservation} />
    </div>
  )
}

// 审计留证 (#706 ported): redacted facts only, rendered as React text, never
// raw HTML. Absent on a legacy server means no section at all. Warn lines
// distinguish facts held for supplement (recovered automatically, no external
// action redone) from unpreserved facts that a restart cannot rebuild.
function auditGapRow(g: AuditGapView, key: number) {
  const at = g.preserved_at || g.at
  const atText = at
    ? `${g.preserved_at ? '保全时间' : '时间'}：${formatTime(at)}`
    : ''
  return (
    <div key={key} data-testid="runtime-audit-gap" className="rounded-md bg-surface px-2 py-1 text-xs">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="text-inkMuted">{g.scope === '*' ? '未路由（*）' : g.scope}</span>
        {g.event_id && <code className="break-all">{g.event_id}</code>}
      </div>
      {atText && <div className="text-inkMuted">{atText}</div>}
      <div className="break-words">原因：{g.reason}</div>
    </div>
  )
}

export function AuditPreservationSection({ audit }: { audit?: AuditPreservationView }) {
  if (audit === undefined) return null
  const pending = audit.pending || 0
  const unpreserved = audit.unpreserved || 0
  const diag = typeof audit.diagnostic === 'string' ? audit.diagnostic : ''
  const gaps = Array.isArray(audit.gaps) ? audit.gaps : []
  return (
    <section
      aria-label="审计留证"
      data-testid="runtime-audit"
      className="space-y-2 rounded-lg bg-surface p-3 ring-1 ring-line"
    >
      <h3 className="text-sm font-semibold">审计留证</h3>
      {audit.complete && pending === 0 && unpreserved === 0 && !diag ? (
        <p className="text-sm text-inkMuted">审计留证完整：没有待补或无法保全的事实。</p>
      ) : (
        <div className="space-y-2">
          {pending > 0 && (
            <div
              data-testid="runtime-audit-pending"
              className="rounded-md bg-accentSoft px-2 py-1 text-sm text-accent"
            >
              审计待补 {pending} 条：事实已保全，归档恢复后自动补齐，不重做外部动作。
            </div>
          )}
          {pending > 0 && gaps.map((g, i) => auditGapRow(g, i))}
          {pending > 0 && audit.truncated && (
            <div className="text-xs text-inkMuted" data-testid="runtime-audit-truncated">
              待补记录超过显示上限，仅列出前 {gaps.length} 条。
            </div>
          )}
          {(unpreserved > 0 || audit.last_unpreserved) && (
            <>
              <div
                data-testid="runtime-audit-unpreserved"
                className="rounded-md bg-danger/10 px-2 py-1 text-sm text-danger"
              >
                审计无法保全 {`${unpreserved > 0 ? unpreserved : 1} 条：事实未落盘，进程重启后无法重建，请查看诊断。`}
              </div>
              {audit.last_unpreserved && auditGapRow(audit.last_unpreserved, -1)}
            </>
          )}
          {diag && (
            <div data-testid="runtime-audit-diagnostic" className="rounded-md bg-danger/10 px-2 py-1 text-sm text-danger">
              审计保全状态异常：{diag}
            </div>
          )}
          {pending === 0 && unpreserved === 0 && !diag && !audit.complete && (
            <div className="rounded-md bg-accentSoft px-2 py-1 text-sm text-accent">
              审计留证状态未完整确认。
            </div>
          )}
        </div>
      )}
    </section>
  )
}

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

function RunnerTeamSection({
  runners,
  teams,
}: {
  runners: RunnerStatusView[]
  teams: TeamStatusView[]
}) {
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

function ProjectSection({
  projects,
  onOpenIssue,
}: {
  projects: ProjectStatusView[]
  onOpenIssue: OpsViewProps['onOpenIssue']
}) {
  return (
    <section aria-label="项目与合并队列" className="space-y-2">
      <h3 className="text-sm font-semibold">项目与合并队列</h3>
      {!projects.length ? (
        <p className="text-sm text-inkMuted">暂无项目。</p>
      ) : (
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,16rem),1fr))] items-start gap-3">
          {projects.map((project) => (
            <RuntimeProjectCard key={project.name} project={project}>
              <QueueRows
                projectName={project.name}
                entries={project.queue}
                onOpenIssue={onOpenIssue}
              />
            </RuntimeProjectCard>
          ))}
        </div>
      )}
    </section>
  )
}

function QueueRows({
  projectName,
  entries,
  onOpenIssue,
}: {
  projectName: string
  entries: QueueEntryView[]
  onOpenIssue: OpsViewProps['onOpenIssue']
}) {
  return entries.map((entry, index) => (
    <QueueRow
      key={`${entry.issue}-${index}`}
      projectName={projectName}
      entry={entry}
      position={index + 1}
      onOpenIssue={onOpenIssue}
    />
  ))
}

function QueueRow({
  projectName,
  entry,
  position,
  onOpenIssue,
}: {
  projectName: string
  entry: QueueEntryView
  position: number
  onOpenIssue: OpsViewProps['onOpenIssue']
}) {
  const wait = entry.wait
  const ciWait = !!wait && wait.kind === 'checks' && !wait.fault
  const stage = ciWait ? 'checks' : entry.stage
  let waitDetail = ''
  if (wait) {
    if (ciWait) {
      waitDetail = `等待 CI 完成：已查询 ${wait.count} 次（仅查询托管 CI 检查结果，不会重新执行检查）· 下次查询：${formatTime(wait.next)}`
    } else if (wait.kind === 'checks') {
      waitDetail = `外部故障退避：仅查询托管 CI 检查结果，不会重新执行检查 · 第 ${wait.count} 次重试 · 下次重试：${formatTime(wait.next)}`
    } else {
      waitDetail = `外部故障自动重试（步骤：${knownName(WAIT_KIND_NAMES, wait.kind)}）· 第 ${
        wait.count
      } 次重试 · 下次重试：${formatTime(wait.next)}`
    }
    if (wait.reason) waitDetail += ` · 原因：${wait.reason}`
  }
  return (
    <div
      data-testid="runtime-queue-row"
      data-project={projectName}
      data-issue={entry.issue}
      className="min-w-0 rounded-md bg-surface p-2 text-xs"
    >
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="shrink-0 text-inkMuted">第 {position} 位</span>
        <button
          type="button"
          onClick={() => onOpenIssue(projectName, entry.issue)}
          aria-label={`打开工单 ${projectName} #${entry.issue}`}
          title={`打开工单 ${projectName} #${entry.issue}`}
          data-testid={`queue-open-issue-${entry.issue}`}
          className="inline-flex shrink-0 items-center rounded-md border border-line px-2 py-0.5 font-mono text-xs text-accent hover:bg-accentSoft focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
        >
          #{entry.issue}
        </button>
        <Badge>{knownName(STAGE_NAMES, stage)}</Badge>
        <span className="shrink-0 text-inkMuted">连续失败 {entry.drifts} 次</span>
        {entry.note && <span className="min-w-0 break-words">说明：{entry.note}</span>}
      </div>
      {waitDetail && (
        <div
          data-testid="runtime-queue-wait"
          className={`mt-1 min-w-0 break-words ${ciWait ? 'text-inkMuted' : 'text-danger'}`}
        >
          {waitDetail}
        </div>
      )}
    </div>
  )
}

function ChannelSection({
  channels,
}: {
  channels: { intake: ChannelStatusView; feishu: ChannelStatusView }
}) {
  return (
    <section aria-label="渠道健康" className="space-y-2">
      <h3 className="text-sm font-semibold">渠道健康</h3>
      <div className="space-y-2">
        <ChannelRow
          label="Intake 讨论服务"
          channel={channels.intake}
          names={INTAKE_NAMES}
          atLabel="最近调用"
        />
        <ChannelRow
          label="飞书"
          channel={channels.feishu}
          names={FEISHU_NAMES}
          atLabel="最近状态时间"
        />
      </div>
    </section>
  )
}

function ChannelRow({
  label,
  channel,
  names,
  atLabel,
}: {
  label: string
  channel: ChannelStatusView
  names: Record<string, string>
  atLabel: string
}) {
  const stateName = knownName(names, channel.state)
  const tone =
    channel.state === 'ok' || channel.state === 'connected' || channel.state === 'webhook'
      ? 'ok'
      : channel.state === 'error' || channel.state === 'disconnected'
        ? 'off'
        : undefined
  return (
    <div
      data-testid="runtime-channel"
      className="flex flex-wrap items-center gap-2 rounded-lg bg-surfaceRaised px-3 py-2 ring-1 ring-line"
    >
      <span className="text-sm">{label}</span>
      <Badge tone={tone}>{stateName}</Badge>
      {channel.at && <Kv label={atLabel} value={formatTime(channel.at)} />}
    </div>
  )
}
