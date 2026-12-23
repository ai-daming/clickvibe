import type { QueueEntryView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { RuntimeProjectCard } from './ProjectQueue'
import { Badge } from './RuntimePresentation'
import { STAGE_NAMES, WAIT_KIND_NAMES, formatTime, isValidTeamSnapshot, knownName, type RuntimeTeam } from './runtimeModel'

export default function RuntimeProjects({ status, project, onOpenIssue }: RuntimeViewProps) {
  const projects = project ? status.projects.filter((entry) => entry.name === project) : status.projects
  return (
    <section aria-label="项目与合并队列" className="space-y-2">
      <h3 className="text-sm font-semibold">项目与合并队列</h3>
      {!projects.length ? (
        <p className="text-sm text-inkMuted">
          {status.incompleteLists?.projects ? '项目列表不完整，无法确认当前范围的项目状态。' : '暂无项目。'}
        </p>
      ) : (
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,16rem),1fr))] items-start gap-3">
          {projects.map((entry) => (
            <RuntimeProjectCard
              key={entry.name}
              project={entry}
              workload={
                <ProjectWorkload
                  teams={status.teams.filter((team) => team.project === entry.name)}
                  incomplete={status.incompleteLists?.teams}
                  onOpenIssue={onOpenIssue}
                />
              }
            >
              <QueueRows entries={entry.queue} source={{ project: entry.name, onOpenIssue }} />
            </RuntimeProjectCard>
          ))}
        </div>
      )}
    </section>
  )
}

type IssueSource = Pick<RuntimeViewProps, 'project' | 'onOpenIssue'>

function SourceIssue({ project, issue, title, onOpenIssue, queue }: IssueSource & { issue: string; title?: string; queue?: boolean }) {
  const label = [project, issue.trim() ? `#${issue}` : '工单号未记录', title].filter(Boolean).join(' · ')
  if (!project.trim() || !issue.trim()) return <span className="break-words">{label}</span>
  const actionLabel = queue ? `打开工单 ${project} #${issue}` : undefined
  return (
    <button
      type="button"
      className="min-w-0 max-w-full break-words rounded text-left font-medium text-accent underline underline-offset-2"
      aria-label={actionLabel}
      title={actionLabel}
      data-testid={queue ? `queue-open-issue-${issue}` : undefined}
      onClick={() => onOpenIssue(project, issue)}
    >
      {label}
    </button>
  )
}

function ProjectWorkload({ teams, incomplete, onOpenIssue }: {
  teams: RuntimeTeam[]
  incomplete?: boolean
  onOpenIssue: IssueSource['onOpenIssue']
}) {
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
        <h5 className="font-medium">工作负载</h5>
        {!!teams.length && <span className="text-inkMuted">{incomplete && '已知 '}{teams.length} 个活跃 Team</span>}
      </div>
      {teams.length ? (
        <ul className="space-y-2">
          {teams.map((team, index) => {
            const title = typeof team.title === 'string' ? team.title.trim() : ''
            const runner = [team.runner_name, team.runner_id].find((name) => typeof name === 'string' && name.trim())
            const stage = typeof team.stage === 'string' ? team.stage.trim() : ''
            return (
              <li key={`${team.issue}-${index}`} className="space-y-1 rounded-md bg-surface p-2 text-xs">
                <SourceIssue project={team.project} issue={team.issue} title={title} onOpenIssue={onOpenIssue} />
                <div className="flex flex-wrap items-center gap-1.5">
                  {team.started === true && <Badge tone="ok">已启动</Badge>}
                  {team.started === false && <Badge>未启动</Badge>}
                  {team.waiting && <Badge tone="warn">等待答复</Badge>}
                  {stage && !(team.waiting && stage === '等待答复') && <Badge>{stage}</Badge>}
                </div>
                <p className="break-words text-inkMuted">Runner · {runner || '未记录'}</p>
                {team.snapshot == null ? (
                  <p className="text-inkMuted">未上报成员快照</p>
                ) : !isValidTeamSnapshot(team.snapshot) && (
                  <p className="text-danger">成员快照内容异常</p>
                )}
              </li>
            )
          })}
        </ul>
      ) : (
        <p className="text-xs text-inkMuted">
          {incomplete ? '活跃 Team 信息不完整。' : '暂无已关联的活跃 Team。'}
        </p>
      )}
    </div>
  )
}

export function QueueRows({ entries, source }: { entries: QueueEntryView[]; source?: IssueSource }) {
  return entries.map((entry, index) => (
    <QueueRow key={`${entry.issue}-${index}`} entry={entry} source={source} />
  ))
}

function QueueRow({ entry, source }: {
  entry: QueueEntryView
  source?: IssueSource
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
      data-project={source?.project}
      data-issue={entry.issue}
      className="min-w-0 rounded-md bg-surface p-2 text-xs"
    >
      <div className="flex flex-wrap items-center gap-1.5">
        {entry.position !== undefined && (
          <span className="shrink-0 text-inkMuted">第 {entry.position} 位</span>
        )}
        {source
          ? <SourceIssue {...source} issue={entry.issue} queue />
          : <code className="break-all">#{entry.issue}</code>}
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
