import { useState } from 'react'
import TeamDialog from '../team/TeamDialog'
import { useTeamDetail } from '../team/useTeamDetail'
import type { OpsViewProps } from './contracts'
import RuntimeRunnerOverview, { RequestEvidenceLink, RuntimeIssueLinks, type RuntimeActions, type RuntimeTeamTarget } from './RuntimeRunnerOverview'
import { ExecutionFacts, executionOutcome } from './RuntimeSelection'
import { executionAttempts, executionKey } from './runtimeUsageEvidence'
import type { UsageRuntimeExecutionView } from './usageRuntimeContract'
import { useRuntimeUsage } from './useRuntimeUsage'

const sourceNames: Record<string, string> = {
  runners: 'Runner 心跳', teams: 'Team 快照', defaults: '当前候选',
  executions: '近期执行归档', intake: 'Intake 归档',
}
const sourceStates: Record<string, string> = {
  ok: '可读取', stale: '数据滞后', offline: '离线', error: '读取失败', unprojected: '暂无来源数据',
}

function RuntimeSourceStatus({
  read, title, denied, archive = false,
}: { read: ReturnType<typeof useRuntimeUsage>; title: string; denied: boolean; archive?: boolean }) {
  const report = denied ? undefined : read.report
  const sources = report?.sources.filter(({ name }) => {
    const live = name === 'runners' || name === 'teams' || name === 'defaults'
    return archive ? !live : live
  })
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-semibold">{title}</h3>
        <button type="button" className="cv-btn" disabled={read.loading} onClick={() => void read.refresh()}>
          刷新{title}
        </button>
      </div>
      {read.loading && <p role="status" className="text-sm text-inkMuted">正在读取{title}…</p>}
      {read.error && <p role="alert" className="text-sm text-danger">{title}：{read.error}{report && '。仍显示上次读取结果。'}</p>}
      <p className="text-xs text-inkMuted">最近取得响应 {report?.generated ?? '未知'}</p>
      {sources?.map((source) => (
        <p key={source.name} className="break-words text-xs text-inkMuted">
          {sourceNames[source.name] ?? source.name} · {sourceStates[source.state] ?? '状态未知'}
          {' · 来源更新时间 '}{source.updated_at ?? '未知'}{source.detail && ` · ${source.detail}`}
        </p>
      ))}
      {!!report?.gaps?.length && (
        <ul role="alert" className="space-y-1 text-xs text-danger">
          {report.gaps.map((gap, index) => (
            <li key={index} className="break-words">读取缺口 {gap.scope} · {gap.reason}{(gap.from || gap.to) && ` · ${gap.from || '未知'} 至 ${gap.to || '未知'}`}</li>
          ))}
        </ul>
      )}
    </>
  )
}

function RecentExecutions({ executions, actions }: { executions: UsageRuntimeExecutionView[]; actions: RuntimeActions }) {
  const intake = executions.filter(({ selection }) => selection.source === 'intake')
  const exceptions = executions.filter((execution) => execution.selection.source === 'team' &&
    (execution.failure_class || executionAttempts(execution).some((attempt) =>
      attempt.outcome === 'failed' || attempt.kind === 'failure-switch' || attempt.skipped?.length)))
  function renderExecution(execution: UsageRuntimeExecutionView) {
    const { selection } = execution
    const { project } = selection
    const issue = selection.issue?.replace(/^#/, '')
    return (
      <details key={executionKey(execution)} className="space-y-2 rounded-lg border border-line p-3">
        <summary className="cursor-pointer break-words text-sm font-medium">
          {selection.source === 'intake' ? 'Intake' : `Runner ${selection.device ?? '未知'}`}
          {selection.project && ` · ${selection.project}`}{issue && ` · #${issue}`}
          {selection.launch.member && ` · ${selection.launch.member}`}
          {' · '}{selection.occurred_at ?? '时间未知'} · {executionOutcome(execution)}
        </summary>
        <ExecutionFacts execution={execution} />
        {project && issue && (selection.source === 'team' ? (
          <RuntimeIssueLinks
            project={project} issue={issue} actions={actions}
            member={selection.launch.session && selection.launch.member
              ? { session: selection.launch.session, id: selection.launch.member } : undefined}
          />
        ) : (
          <button type="button" className="cv-btn" onClick={() => actions.onOpenIssue(project, issue)}>打开工单</button>
        ))}
        <RequestEvidenceLink attempts={executionAttempts(execution)} onEvidence={actions.onEvidence} />
      </details>
    )
  }
  return (
    <>
      {exceptions.length ? exceptions.map(renderExecution) : (
        <p className="text-sm text-inkMuted">此范围暂无可显示的近期 Team 异常证据。</p>
      )}
      {!!intake.length && (
        <section aria-label="Intake 归档" className="space-y-2">
          <h4 className="font-medium">Intake 归档</h4>
          {intake.map(renderExecution)}
        </section>
      )}
    </>
  )
}

function RuntimeTeamDialog({
  target, close, onOpenIssue, onLocate,
}: { target: RuntimeTeamTarget; close: () => void } & Pick<OpsViewProps, 'onOpenIssue' | 'onLocate'>) {
  const detail = useTeamDetail(target)
  return <TeamDialog {...detail} {...target} initialMember={target.member} onClose={close} onOpenIssue={onOpenIssue} onLocate={onLocate} />
}

export default function OpsRuntimeUsage({
  projects, project, lockedProject, onProjectChange, onOpenIssue, onLocate, onEvidence,
}: OpsViewProps & Pick<RuntimeActions, 'onEvidence'>) {
  const live = useRuntimeUsage(false)
  const archive = useRuntimeUsage(true)
  const denied = Boolean(live.denied || archive.denied)
  const executions = denied ? [] : (archive.report?.executions ?? []).filter(({ selection }) => !project || selection.project === project)
  const [team, setTeam] = useState<RuntimeTeamTarget | null>(null)
  const actions: RuntimeActions = { onEvidence, onOpenTeam: setTeam, onOpenIssue }
  return (
    <div className="space-y-4">
      <label className="text-sm">
        运行与归档范围{' '}
        <select
          className="rounded border border-line bg-surface px-2 py-1"
          value={project} disabled={lockedProject}
          onChange={(event) => { setTeam(null); onProjectChange(event.target.value) }}
        >
          {!lockedProject && <option value="">全部项目</option>}
          {project && !projects.includes(project) && <option value={project}>{project}</option>}
          {projects.map((name) => <option key={name} value={name}>{name}</option>)}
        </select>
      </label>
      <section className="space-y-2 rounded-lg border border-line p-3" aria-label="实时运行">
        <RuntimeSourceStatus read={live} title="实时运行" denied={denied} />
        {!denied && live.report && <RuntimeRunnerOverview report={live.report} history={executions} project={project} actions={actions} />}
      </section>
      <section className="space-y-2 rounded-lg border border-line p-3" aria-label="最近异常">
        <RuntimeSourceStatus read={archive} title="最近异常" denied={denied} archive />
        {!denied && archive.report && <RecentExecutions executions={executions} actions={actions} />}
      </section>
      {!denied && team && (!project || team.project === project) && (
        <RuntimeTeamDialog target={team} close={() => setTeam(null)} onOpenIssue={onOpenIssue} onLocate={onLocate} />
      )}
    </div>
  )
}
