import type { QueueEntryView } from '../../api/types'
import type { RuntimeViewProps } from './contracts'
import { RuntimeProjectCard } from './ProjectQueue'
import { Badge } from './RuntimePresentation'
import { STAGE_NAMES, WAIT_KIND_NAMES, formatTime, knownName } from './runtimeModel'

export default function RuntimeProjects({ status, project }: RuntimeViewProps) {
  const projects = project ? status.projects.filter((entry) => entry.name === project) : status.projects
  return (
    <section aria-label="项目与合并队列" className="space-y-2">
      <h3 className="text-sm font-semibold">项目与合并队列</h3>
      {!projects.length ? (
        <p className="text-sm text-inkMuted">暂无项目。</p>
      ) : (
        <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,16rem),1fr))] items-start gap-3">
          {projects.map((project) => (
            <RuntimeProjectCard key={project.name} project={project}>
              <QueueRows entries={project.queue} />
            </RuntimeProjectCard>
          ))}
        </div>
      )}
    </section>
  )
}

export function QueueRows({ entries }: { entries: QueueEntryView[] }) {
  return entries.map((entry, index) => (
    <QueueRow key={`${entry.issue}-${index}`} entry={entry} position={index + 1} />
  ))
}

function QueueRow({ entry, position }: { entry: QueueEntryView; position: number }) {
  const wait = entry.wait
  const ciWait = !!wait && wait.kind === 'checks' && !wait.fault
  const stage = ciWait ? 'checks' : entry.stage
  let waitDetail = ''
  if (wait) {
    waitDetail = ciWait
      ? `等待 CI 完成：已查询 ${wait.count} 次 · 下次查询：${formatTime(wait.next)}`
      : `外部故障自动重试（步骤：${knownName(WAIT_KIND_NAMES, wait.kind)}）· 第 ${
          wait.count
        } 次重试 · 下次重试：${formatTime(wait.next)}`
    if (wait.reason) waitDetail += ` · 原因：${wait.reason}`
  }
  return (
    <div data-testid="runtime-queue-row" className="rounded-md bg-surface p-2 text-xs">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="text-inkMuted">第 {position} 位</span>
        <code className="break-all">#{entry.issue}</code>
        <Badge>{knownName(STAGE_NAMES, stage)}</Badge>
        <span className="text-inkMuted">连续失败 {entry.drifts} 次</span>
        {entry.note && <span className="break-words">说明：{entry.note}</span>}
      </div>
      {waitDetail && (
        <div className={ciWait ? 'mt-1 text-inkMuted' : 'mt-1 text-danger'}>{waitDetail}</div>
      )}
    </div>
  )
}
