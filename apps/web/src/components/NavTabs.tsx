export type View = 'workspace' | 'ops'

interface NavTabsProps {
  view: View
  onChange: (view: View) => void
}

// The top navigation switches between the two console halves described in
// docs/design/standalone.md: the requirement workspace and operations
// & observation. Tabs follow the aria-current tab pattern.
export default function NavTabs({ view, onChange }: NavTabsProps) {
  const tabs: { id: View; label: string }[] = [
    { id: 'workspace', label: '需求工作台' },
    { id: 'ops', label: '运维与观察' },
  ]
  return (
    <div role="tablist" className="flex gap-1 rounded-lg bg-surfaceRaised p-1 ring-1 ring-line">
      {tabs.map((t) => (
        <button
          key={t.id}
          role="tab"
          type="button"
          aria-selected={view === t.id}
          onClick={() => onChange(t.id)}
          className={
            view === t.id
              ? 'rounded-md bg-accent px-3 py-1 text-sm text-white'
              : 'rounded-md px-3 py-1 text-sm text-inkMuted hover:text-ink'
          }
        >
          {t.label}
        </button>
      ))}
    </div>
  )
}
