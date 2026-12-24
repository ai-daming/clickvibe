import { Layers, Server } from 'lucide-react'

export type View = 'workspace' | 'ops'

export default function NavTabs({ view, onChange }: { view: View; onChange: (view: View) => void }) {
  return (
    <div role="tablist" aria-label="工作空间" className="cv-spaces">
      <button role="tab" aria-selected={view === 'workspace'} onClick={() => onChange('workspace')}>
        <Layers size={14} /> 项目工作台
      </button>
      <button role="tab" aria-selected={view === 'ops'} onClick={() => onChange('ops')}>
        <Server size={14} /> 系统中心
      </button>
    </div>
  )
}
