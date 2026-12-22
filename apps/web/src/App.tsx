import { useCallback, useRef, useState } from 'react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import OpsArea from './components/ops/OpsArea'
import type { FocusIssue } from './components/ops/contracts'
import Workspace from './components/Workspace'

// App is the two-half shell from #626: the requirement workspace (#627)
// and the operations & observation area (#628). The ops area is the
// placeholder shell in this wave; its five subviews are wired downstream.
// An ops jump (onOpenIssue) focuses the workspace on one project+issue,
// including when no related session exists yet.
export default function App() {
  const [view, setView] = useState<View>('workspace')
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(null)
  const focusNonce = useRef(0)

  const openIssue = useCallback((project: string, issue: string) => {
    setFocusIssue({ project, issue, nonce: ++focusNonce.current })
    setView('workspace')
  }, [])

  const focusConsumed = useCallback(() => setFocusIssue(null), [])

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
          <Workspace focusIssue={focusIssue} onFocusConsumed={focusConsumed} />
        ) : (
          <OpsArea onOpenIssue={openIssue} />
        )}
      </main>
    </div>
  )
}
