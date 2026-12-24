import { useCallback, useEffect, useRef, useState } from 'react'
import { Menu, PanelLeftClose, PanelLeftOpen } from 'lucide-react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import OpsArea from './components/ops/OpsArea'
import { DEFAULT_BOARD_SCOPE, type FocusIssue, type OpsLocateTarget, type OpsSubview } from './components/ops/contracts'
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
  const [collapsed, setCollapsed] = useState(false)
  const [drawer, setDrawer] = useState(false)
  const [systemScope, setSystemScope] = useState({ project: '', page: 'overview' as OpsSubview })
  const [fromSystem, setFromSystem] = useState(false)
  const [boardScope, setBoardScope] = useState(DEFAULT_BOARD_SCOPE)
  const menu = useRef<HTMLButtonElement>(null)
  const collapseButton = useRef<HTMLButtonElement>(null)
  const closeDrawer = useCallback(() => {
    setDrawer(false)
    menu.current?.focus()
  }, [])
  useEffect(() => {
    if (!drawer) return
    const body = menu.current?.parentElement?.querySelectorAll<HTMLElement>('main')
    body?.forEach((pane) => {
      pane.inert = true
    })
    collapseButton.current?.focus()
    const wide = window.matchMedia('(min-width: 781px)')
    const resize = () => {
      if (wide.matches) setDrawer(false)
    }
    wide.addEventListener('change', resize)
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') closeDrawer()
    }
    document.addEventListener('keydown', escape)
    return () => {
      body?.forEach((pane) => {
        pane.inert = false
      })
      wide.removeEventListener('change', resize)
      document.removeEventListener('keydown', escape)
    }
  }, [drawer, closeDrawer])
  const focusNonce = useRef(0)
  const [opsEntry, setOpsEntry] = useState<{ target: OpsLocateTarget; nonce: number } | null>(null)
  const opsNonce = useRef(0)

  const openIssue = useCallback((project: string, issue: string) => {
    setFocusIssue({ project, issue, nonce: ++focusNonce.current })
    setView('workspace')
  }, [])

  const openSystemIssue = useCallback((project: string, issue: string) => {
    setFromSystem(true)
    openIssue(project, issue)
  }, [openIssue])

  const returnToSystem = useCallback(() => {
    setFromSystem(false)
    setDrawer(false)
    setView('ops')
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
      returnToSystem()
    },
    [openIssue, returnToSystem],
  )

  const system = view === 'ops'
  return (
    <div className={`cv-app${collapsed ? ' compact' : ''}${drawer ? ' show-menu' : ''}`}>
      <button
        className="cv-icon cv-menu"
        ref={menu}
        aria-label="打开导航"
        aria-expanded={drawer}
        onClick={() => {
          if (window.matchMedia('(max-width: 780px)').matches) setDrawer(true)
          else setCollapsed(false)
        }}
      >
        <Menu />
      </button>
      {drawer && <button aria-label="关闭导航" className="cv-backdrop" onClick={closeDrawer} />}
      <header className="cv-brand">
        <div className="flex items-center gap-2">
          <Logo className="h-7 w-7" />
          <strong>ClickVibe</strong>
          <button
            ref={collapseButton}
            className="cv-icon ml-auto"
            aria-label={drawer ? '收起导航' : collapsed ? '展开侧栏' : '收起侧栏'}
            onClick={() => {
              if (drawer) closeDrawer()
              else setCollapsed((v) => !v)
            }}
          >
            {collapsed ? <PanelLeftOpen /> : <PanelLeftClose />}
          </button>
        </div>
        <NavTabs
          view={view}
          onChange={(v) => {
            if (v === 'ops') returnToSystem()
            else {
              setView(v)
              setDrawer(false)
            }
          }}
        />
      </header>
      <div hidden={system} className={system ? undefined : 'contents'}>
        <Workspace
          focusIssue={focusIssue}
          onFocusConsumed={focusConsumed}
          onLocate={onLocate}
          onOpenIssue={openIssue}
          active={!system}
          onNavigate={() => setDrawer(false)}
          onReturnToSystem={fromSystem ? returnToSystem : undefined}
        />
      </div>
      {system && (
        <OpsArea
          onOpenIssue={openSystemIssue}
          entry={opsEntry}
          onEntryConsumed={entryConsumed}
          scope={systemScope}
          onScopeChange={setSystemScope}
          boardScope={boardScope}
          onBoardScopeChange={setBoardScope}
          onNavigate={() => setDrawer(false)}
        />
      )}
    </div>
  )
}
