import {
  CheckCircle2,
  CircleDashed,
  CircleHelp,
  CirclePause,
  MessageCircle,
  ShieldCheck,
  TriangleAlert,
} from 'lucide-react'
import type { Item } from '../api/types'
import type { TurnPhase } from '../lib/derive'

const icons = {
  discussing: MessageCircle,
  intake_unavailable: CirclePause,
  waiting_you: CircleHelp,
  approving: ShieldCheck,
  developing: CircleDashed,
  delivered: CheckCircle2,
  stalled: TriangleAlert,
  inactive: CirclePause,
}

export function displayPhase(phase: TurnPhase, item?: Item) {
  // #843: an evidence-backed terminal outcome overrides the derived phase —
  // delivered reads positive, closed/cancelled read inactive.
  if (item?.outcome === 'delivered') return 'delivered'
  if (item?.outcome) return 'inactive'
  if (item?.status === 'cancelled' || item?.status === 'paused') return 'inactive'
  if (phase === 'developing' && item?.progress?.stage === '独立审查中') return 'approving'
  return phase
}

export default function TurnIcon({ phase }: { phase: keyof typeof icons }) {
  const Icon = icons[phase]
  return <Icon aria-hidden="true" size={14} className={'tone-' + phase} />
}
