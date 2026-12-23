import { useCallback, useRef, useState } from 'react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import OpsArea from './components/ops/OpsArea'
import type { FocusIssue, OpsLocateTarget } from './components/ops/contracts'
import Workspace from './components/Workspace'

// App is the two-half shell from #626: the requirement workspace (#627)
// and the operations & observation area (#628). Issue #646 wires the
// cross-entry navigation between the two halves: an ops jump (onOpenIssue)
// focuses the workspace on one project+issue; a locate fired from the
// workbench replay (CollabView through Canvas) switches to the ops area
// with an entry the shell resolves — a collab target opens the specified
// issue's replay, a logs/usage target lands on that subview with the
// locate. App owns only the view switch; OpsArea is the single resolver.
// An entry is consumed exactly once (OpsArea reports back through
// onEntryConsumed, mirroring focusIssue): after leaving the ops half the
// stale entry is gone, so a manual re-entry cannot replay an old target
// or re-fire its query — only a fresh locate (new nonce) ever re-fires.
export default function App() {
  const [view, setView] = useState<View>('workspace')
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(null)
  const focusNonce = useRef(0)
  const [opsEntry, setOpsEntry] = useState<{ target: OpsLocateTarget; nonce: number } | null>(null)
  const opsNonce = useRef(0)

  const openIssue = useCallback((project: string, issue: string) => {
    setFocusIssue({ project, issue, nonce: ++focusNonce.current })
    setView('workspace')
  }, [])

  const focusConsumed = useCallback(() => setFocusIssue(null), [])
  const entryConsumed = useCallback(() => setOpsEntry(null), [])

  // From the workbench replay back into the ops area. A collab target from
  // the workspace means "open that issue's replay" — the workspace itself
  // is the replay host, so it resolves through the existing jump contract.
  const onLocate = useCallback(
    (target: OpsLocateTarget) => {
      if (target.view === 'collab') {
        openIssue(target.project, target.issue)
        return
      }
      setOpsEntry({ target, nonce: ++opsNonce.current })
      setView('ops')
    },
    [openIssue],
  )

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
          <Workspace focusIssue={focusIssue} onFocusConsumed={focusConsumed} onLocate={onLocate} />
        ) : (
          <OpsArea onOpenIssue={openIssue} entry={opsEntry} onEntryConsumed={entryConsumed} />
        )}
      </main>
    </div>
  )
}
