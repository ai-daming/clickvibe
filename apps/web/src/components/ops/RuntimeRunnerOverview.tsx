import { executionAttempts, executionKey, locatableAttempts, memberExecutions } from './runtimeUsageEvidence'
import { attributionReason, credentialText, ExecutionFacts } from './RuntimeSelection'
import type {
  CredentialSelectionView, UsageRuntimeExecutionView, UsageRuntimeMemberView,
  UsageRuntimeReportView, UsageRuntimeRunnerView, UsageRuntimeTeamView,
} from './usageRuntimeContract'

export interface RuntimeTeamTarget {
  project: string
  issue: string
  member?: { session: string; id: string }
}

export interface RuntimeActions {
  onOpenIssue: (project: string, issue: string) => void
  onOpenTeam: (target: RuntimeTeamTarget) => void
  onEvidence: (attempts: CredentialSelectionView[]) => void
}

const tiers: Record<string, string> = {
  identity: '身份覆盖',
  project: '项目覆盖',
  runner: 'Runner 默认',
  device: '设备默认',
  global: '全局默认',
}
const memberStates: Record<string, string> = {
  queued: '排队中', starting: '启动中', running: '运行中', idle: '空闲', stopped: '已停止',
}

export function RuntimeIssueLinks({
  project, issue, member, actions,
}: RuntimeTeamTarget & { actions: RuntimeActions }) {
  const plainIssue = issue.replace(/^#/, '')
  if (!project || !plainIssue) return null
  return (
    <div className="flex flex-wrap gap-2">
      <button type="button" className="cv-btn" onClick={() => actions.onOpenIssue(project, plainIssue)}>打开工单</button>
      <button type="button" className="cv-btn" onClick={() => actions.onOpenTeam({ project, issue: plainIssue, member })}>
        {member ? '查看成员详情' : '查看团队'}
      </button>
    </div>
  )
}

export function RequestEvidenceLink({
  attempts, onEvidence,
}: Pick<RuntimeActions, 'onEvidence'> & { attempts: CredentialSelectionView[] }) {
  const locatable = locatableAttempts(attempts)
  if (!locatable.length) return <span className="text-xs text-inkMuted">暂无可定位的请求证据</span>
  return <button type="button" className="cv-btn" onClick={() => onEvidence(locatable)}>定位请求用量</button>
}

function Member({
  member, team, history, actions,
}: { member: UsageRuntimeMemberView; team: UsageRuntimeTeamView; history: UsageRuntimeExecutionView[]; actions: RuntimeActions }) {
  const executions = memberExecutions(history, team, member.id)
  const starting = !team.started || team.waiting || member.state === 'queued' || member.state === 'starting'
  const reason = attributionReason(member.credential_reason)
  const differs = member.model && member.default && member.model !== member.default
  return (
    <li className="space-y-2 rounded border border-line p-3">
      <h4 className="font-medium">{member.id} · {memberStates[member.state] ?? (member.state || '状态未知')}</h4>
      <p>成员快照 · CLI {member.cli ?? '未知'} · 模型 {member.model ?? '未知'} · Provider {member.provider ?? '未知'}</p>
      <p>
        实时归属 · 凭据 {member.credential_state === 'known' && member.credential_id ? member.credential_id : `未知${reason ? `（${reason}）` : ''}`}
        {' · 套餐 '}{member.plan_name || member.plan_id || '未知'}
      </p>
      <p>
        当前配置 · {member.default ?? '未知'} · {tiers[member.default_tier ?? ''] ?? '生效层级未知'}
        {differs && ' · 实际模型与当前配置不同'}
      </p>
      {starting && <p className="text-inkMuted">等待或启动中，用量尚未确认。</p>}
      {team.snapshot?.session && (
        <RuntimeIssueLinks
          project={team.project} issue={team.issue} actions={actions}
          member={{ session: team.snapshot.session, id: member.id }}
        />
      )}
      {executions.length ? (
        <details className="space-y-2">
          <summary className="cursor-pointer font-medium">本轮成员归档 · {executions.length} 次执行</summary>
          {executions.map((execution) => (
            <div key={executionKey(execution)} className="space-y-2 border-t border-line pt-2">
              <ExecutionFacts execution={execution} />
              <RequestEvidenceLink attempts={executionAttempts(execution)} onEvidence={actions.onEvidence} />
            </div>
          ))}
        </details>
      ) : <p className="text-inkMuted">本轮暂无可关联的近期归档。</p>}
    </li>
  )
}

function RunnerRoles({
  runner, teams, history, project, actions,
}: { runner?: UsageRuntimeRunnerView; teams: UsageRuntimeTeamView[]; history: UsageRuntimeExecutionView[]; project: string; actions: RuntimeActions }) {
  const defaults = (runner?.defaults ?? []).filter((entry) => !project || !entry.project || entry.project === project)
  const roles = [...new Set([
    ...defaults.map((entry) => entry.role),
    ...teams.flatMap((team) => team.members.map((member) => member.role)),
  ])]
  if (!roles.length && !teams.length) return <p className="text-xs text-inkMuted">本范围暂无候选或成员记录。</p>
  return (
    <div className="space-y-2 text-sm">
      {roles.map((role) => (
        <details key={role} className="space-y-2 border-t border-line pt-2">
          <summary className="cursor-pointer font-medium">{role || '角色未知'}</summary>
          {defaults.filter((entry) => entry.role === role).map((entry, index) => (
            <div key={index} className="space-y-1 rounded border border-line p-2">
              <p className="font-medium">
                {runner?.online === false ? '最后上报候选' : '当前候选'} · {tiers[entry.tier || entry.scope] ?? '配置来源未知'}
                {entry.project && ` · 项目 ${entry.project}`}{entry.identity && ` · 身份 ${entry.identity}`}
              </p>
              {entry.candidates?.length ? (
                <ol className="space-y-1">
                  {entry.candidates.map((candidate) => (
                    <li key={candidate.position} className="break-words text-xs">
                      {candidate.position === 0 ? '主用' : `备用 ${candidate.position}`}
                      {' · CLI '}{candidate.cli ?? '未知'} · 模型 {candidate.model ?? '未知'} · Provider {candidate.provider ?? '未知'}
                      {' · 凭据 '}{credentialText(candidate.credential)} · 套餐 {candidate.plan_name || candidate.plan_id || '未知'}
                    </li>
                  ))}
                </ol>
              ) : <p className="text-inkMuted">该范围未报告候选。</p>}
            </div>
          ))}
          {teams.filter((team) => team.members.some((member) => member.role === role)).map((team) => (
            <details key={JSON.stringify([team.project, team.issue])} className="space-y-2">
              <summary className="cursor-pointer">
                {team.project} · #{team.issue.replace(/^#/, '')}{team.title && ` · ${team.title}`}
              </summary>
              <p className="text-xs text-inkMuted">成员状态上报于 {team.reported_at ?? '未知'}</p>
              <RuntimeIssueLinks project={team.project} issue={team.issue} actions={actions} />
              <ul className="space-y-2">
                {team.members.filter((member) => member.role === role).map((member) => (
                  <Member key={member.id} member={member} team={team} history={history} actions={actions} />
                ))}
              </ul>
            </details>
          ))}
        </details>
      ))}
      {teams.filter((team) => !team.members.length).map((team) => (
        <div key={JSON.stringify([team.project, team.issue])} className="space-y-2 border-t border-line pt-2">
          <p>{team.project} · #{team.issue.replace(/^#/, '')} · {team.waiting ? '等待 Runner' : '暂无成员观测'}</p>
          <RuntimeIssueLinks project={team.project} issue={team.issue} actions={actions} />
        </div>
      ))}
    </div>
  )
}

export default function RuntimeRunnerOverview({
  report, history, project, actions,
}: { report: UsageRuntimeReportView; history: UsageRuntimeExecutionView[]; project: string; actions: RuntimeActions }) {
  const teams = report.teams.filter((team) => !project || team.project === project)
  const runnerIds = [...new Set([
    ...report.runners.map((runner) => runner.id),
    ...teams.flatMap((team) => team.runner_id ? [team.runner_id] : []),
  ])]
  const unassigned = teams.filter((team) => !team.runner_id)
  if (!runnerIds.length && !unassigned.length) return <p className="text-sm text-inkMuted">此范围暂无 Runner 或 Team 观测。</p>
  return (
    <div className="space-y-2">
      {runnerIds.map((id) => {
        const runner = report.runners.find((node) => node.id === id)
        const runnerTeams = teams.filter((team) => team.runner_id === id)
        return (
          <details key={id} className="space-y-2 rounded-lg border border-line p-3">
            <summary className="cursor-pointer font-medium">
              {runner?.name || runnerTeams[0]?.runner_name || id} · {runner ? (runner.online ? '在线' : '离线') : '状态未知'}
              {' · '}{runnerTeams.length} 个团队
            </summary>
            <p className="break-words text-xs text-inkMuted">
              Runner {id} · 最后心跳 {runner?.last_seen ?? '未知'} · 候选上报 {runner?.defaults_reported_at ?? '未知'}
            </p>
            <RunnerRoles runner={runner} teams={runnerTeams} history={history} project={project} actions={actions} />
          </details>
        )
      })}
      {!!unassigned.length && (
        <details className="space-y-2 rounded-lg border border-line p-3">
          <summary className="cursor-pointer font-medium">Runner 未分配或未记录 · {unassigned.length} 个团队</summary>
          <RunnerRoles teams={unassigned} history={history} project={project} actions={actions} />
        </details>
      )}
    </div>
  )
}
