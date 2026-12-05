import { BarChart3, BellRing, ListTodo, Settings2 } from 'lucide-react'
import { Placeholder } from '@/components/app-shell'
import { NodeStatusCard } from '@/components/node-status-card'

export function TasksPage() {
  return (
    <Placeholder
      icon={ListTodo}
      title="Tasks"
      description="Task queue, live run trees and HITL requests arrive in the next milestone."
      testId="placeholder-tasks"
    >
      <NodeStatusCard />
    </Placeholder>
  )
}

export function AttentionPage() {
  return (
    <Placeholder
      icon={BellRing}
      title="Attention"
      description="Items that need a human decision — feedback requests, merge approvals and reconciliation — arrive in the next milestone."
      testId="placeholder-attention"
    />
  )
}

export function SettingsPage() {
  return (
    <Placeholder
      icon={Settings2}
      title="Settings"
      description="Node capacity, drain controls and repository configuration arrive in the next milestone."
      testId="placeholder-settings"
    />
  )
}

export function StatsPage() {
  return (
    <Placeholder
      icon={BarChart3}
      title="Stats"
      description="Throughput and outcome statistics arrive in the next milestone."
      testId="placeholder-stats"
    />
  )
}
