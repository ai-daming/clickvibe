import { useState } from 'react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import Workspace from './components/Workspace'

// App is the shell from #626. The requirement workspace (issue #627) is
// fully implemented; the operations views remain with the legacy console at
// / until their own follow-up issue lands.
export default function App() {
  const [view, setView] = useState<View>('workspace')
  return (
    <div className="flex h-screen flex-col">
      <header className="flex items-center gap-3 border-b border-line px-4 py-3">
        <Logo className="h-8 w-8" />
        <div className="flex flex-col">
          <span className="text-sm font-semibold">ClickVibe</span>
          <span className="text-xs text-inkMuted">需求工作台</span>
        </div>
        <nav aria-label="主导航" className="ml-auto">
          <NavTabs view={view} onChange={setView} />
        </nav>
      </header>
      <main className="flex min-h-0 flex-1 flex-col">
        {view === 'workspace' ? (
          <Workspace />
        ) : (
          <section aria-label="运维与观察" className="flex-1 px-4 py-6">
            <p className="text-inkMuted">运维与观察正在建设中，当前版本请使用旧版控制台。</p>
          </section>
        )}
      </main>
    </div>
  )
}
