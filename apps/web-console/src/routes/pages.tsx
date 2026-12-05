import { BarChart3, Settings2 } from 'lucide-react'
import { Placeholder } from '@/components/app-shell'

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
