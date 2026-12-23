import type { RuntimeViewProps } from './contracts'
import AuditPreservationSection from './AuditPreservationSection'
import RunnerTeamSection, { TeamIssueSource } from './RunnerTeamSection'
import RuntimeChannels from './RuntimeChannels'
import RuntimeProjects from './RuntimeProjects'
import { isValidTeamSnapshot, summaryLine } from './runtimeModel'

export default function RuntimeOverview(props: RuntimeViewProps) {
  const { status } = props
  return (
    <div className="space-y-5" data-testid="runtime-data">
      <section aria-label="整机共享资源" className="space-y-1 rounded-lg border border-line bg-surfaceRaised p-3">
        <h3 className="text-xs font-semibold text-inkMuted">整机共享资源</h3>
        <p className="text-sm font-medium" data-testid="runtime-summary">
          {summaryLine(status.runners, status.incompleteLists?.runners)}
        </p>
      </section>
      <RuntimeExceptions {...props} />
      <RunnerTeamSection {...props} />
      <RuntimeProjects {...props} project="" />
      <RuntimeChannels {...props} />
      <AuditPreservationSection {...props} />
    </div>
  )
}

function RuntimeExceptions({ status, onOpenIssue }: RuntimeViewProps) {
  const { runners, teams, projects, channels, audit_preservation: audit } = status
  const runnerIDs = new Set(runners.map(runner => runner.id))
  const machineIssues = runners.flatMap(runner => {
    const name = runner.name ? `${runner.name} · ${runner.id}` : runner.id
    if (runner.online === false) return [`${name} 失联`]
    if (runner.online === undefined) return [`${name} 联系状态未上报`]
    if (runner.active === undefined || runner.capacity === undefined) return [`${name} 槽位数据未完整上报`]
    if (runner.active >= runner.capacity) return [`${name} 槽位已用满（${runner.active} / ${runner.capacity}）`]
    return []
  })
  const teamIssues = teams.flatMap(team => {
    const notes: string[] = []
    if (!team.runner_id) notes.push('未归属 Runner')
    else if (!runnerIDs.has(team.runner_id)) {
      const reason = status.incompleteLists?.runners ? '心跳状态不可用' : '暂无心跳'
      notes.push(`Runner ${team.runner_id} ${reason}`)
    }
    if (team.snapshot == null) notes.push('快照未上报')
    else if (!isValidTeamSnapshot(team.snapshot)) notes.push('快照部分数据异常')
    return notes.length ? [{ team, notes }] : []
  })
  const otherIssues: string[] = []
  if (channels.feishu?.state === 'disconnected') otherIssues.push('飞书长连接已断开')
  if (channels.intake?.state === 'error') otherIssues.push('Intake 讨论服务异常')
  for (const project of projects) {
    if (project.queue_error) otherIssues.push(`${project.name} 合并队列暂不可用`)
  }
  if (audit?.pending) otherIssues.push(`审计保全暂存 ${audit.pending} 条`)
  if (audit?.unpreserved) otherIssues.push(`审计无法保全 ${audit.unpreserved} 条`)
  else if (audit?.last_unpreserved) otherIssues.push('存在审计无法保全记录')
  if (audit?.diagnostic) otherIssues.push('审计留证有异常诊断')

  const issues = [...machineIssues, ...otherIssues]
  if (!issues.length && !teamIssues.length) return null

  return (
    <section aria-label="需关注" className="space-y-2 rounded-lg border border-danger/30 bg-danger/5 p-3">
      <h3 className="text-sm font-semibold">需关注</h3>
      <ul className="grid gap-2 text-sm [overflow-wrap:anywhere] sm:grid-cols-2">
        {issues.map((issue, index) => <li key={index}>{issue}</li>)}
        {teamIssues.map(({ team, notes }, index) => (
          <li key={`team-${index}`} className="flex min-w-0 flex-wrap items-baseline gap-x-2">
            <TeamIssueSource team={team} onOpenIssue={onOpenIssue} />
            <span className="text-inkMuted">{notes.join(' · ')}</span>
          </li>
        ))}
      </ul>
    </section>
  )
}
