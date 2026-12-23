import type { RuntimeViewProps } from './contracts'
import AuditPreservationSection from './AuditPreservationSection'
import RunnerTeamSection from './RunnerTeamSection'
import RuntimeChannels from './RuntimeChannels'
import RuntimeProjects from './RuntimeProjects'
import { summaryLine } from './runtimeModel'

export default function RuntimeOverview(props: RuntimeViewProps) {
  const { status } = props
  return (
    <div className="space-y-5" data-testid="runtime-data">
      <p className="text-sm font-medium" data-testid="runtime-summary">
        {summaryLine(status.runners)}
      </p>
      <RunnerTeamSection {...props} />
      <RuntimeProjects {...props} project="" />
      <RuntimeChannels {...props} />
      <AuditPreservationSection {...props} />
    </div>
  )
}
