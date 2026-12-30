import { Layers, PlugZap, MessagesSquare, Users, Server } from 'lucide-react'
import type { LucideIcon } from 'lucide-react'
import { OPS_ENTRY_LABELS } from './ops/contracts'

// Issue #1081: the console top bar collapses the previous two halves into
// five first-class entries — three daily (工作台 · Runner 与 Team · 留言板),
// a divider, then two configuration entries (团队与规范 · 系统与管理).
// The information architecture follows Phase 3 of
// docs/design/team-identities-and-capabilities.zh-CN.md.
export type View = 'workbench' | 'runners' | 'board' | 'team' | 'system'

const ENTRIES: { id: View; label: string; icon: LucideIcon }[] = [
  { id: 'workbench', label: '工作台', icon: Layers },
  { id: 'runners', label: OPS_ENTRY_LABELS.runners, icon: PlugZap },
  { id: 'board', label: OPS_ENTRY_LABELS.board, icon: MessagesSquare },
  { id: 'team', label: '团队与规范', icon: Users },
  { id: 'system', label: OPS_ENTRY_LABELS.system, icon: Server },
]

export default function NavTabs({ view, onChange, rpg = false }: { view: View; onChange: (view: View) => void; rpg?: boolean }) {
  return (
    <div role="tablist" aria-label="主导航" className="cv-spaces">
      {ENTRIES.flatMap((entry, index) => {
        const Icon = entry.icon
        // Issue #1089: the pixel RPG theme renames only the board entry's
        // display label to「酒馆留言板」; the entry id, selection behaviour
        // and classic-theme label are unchanged.
        const label = entry.id === 'board' && rpg ? '酒馆留言板' : entry.label
        const tab = (
          <button key={entry.id} role="tab" aria-selected={view === entry.id} onClick={() => onChange(entry.id)}>
            <Icon size={14} /> {label}
          </button>
        )
        return index === 3 ? [<span key={`${entry.id}-divider`} className="cv-nav-divider" aria-hidden="true" />, tab] : [tab]
      })}
    </div>
  )
}
