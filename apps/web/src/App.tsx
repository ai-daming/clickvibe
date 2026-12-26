import { useCallback, useEffect, useRef, useState } from 'react'
import { Menu, PanelLeftClose, PanelLeftOpen } from 'lucide-react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import OpsArea from './components/ops/OpsArea'
import { DEFAULT_BOARD_SCOPE, type FocusIssue, type OpsLocateTarget, type OpsSubview } from './components/ops/contracts'
import { readConfigReturn, stripConfigReturnState } from './workbenchNav'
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

// Issue #946: the workbench address carries the selected project and the
// displayed issue as same-domain query parameters on the existing root
// path (/?project=X, /?project=X&issue=Y). A shared link opens that exact
// resource, a refresh re-lands on it, and back/forward follow the browser
// history. The shell owns the address bar: the workspace reports its
// settled selection (project + displayed issue, or no issue for the desk
// landing and unbound conversations) and the shell rewrites the query with
// history.pushState; a popstate is read back into focusIssue (project+
// issue) or the workspace project selection (project only). Transient UI
// state (sidebar collapse, drawer, ops area, project observation pages)
// never enters the URL, so it neither pollutes shared links nor history.
export interface WorkbenchLinkSelection {
  project: string
  issue: string | null
}

function readWorkbenchLink(): WorkbenchLinkSelection {
  try {
    const params = new URLSearchParams(window.location.search)
    const project = (params.get('project') ?? '').trim()
    const issue = (params.get('issue') ?? '').trim()
    return { project, issue: issue || null }
  } catch {
    return { project: '', issue: null }
  }
}

function workbenchLinkQuery(sel: WorkbenchLinkSelection): string {
  if (!sel.project) return ''
  const params = new URLSearchParams({ project: sel.project })
  if (sel.issue) params.set('issue', sel.issue)
  return `?${params.toString()}`
}

export default function App() {
  const [view, setView] = useState<View>('workspace')
  // A shared project+issue link is the initial focus request; the existing
  // focus contract (useProjectScope requested project + ProjectDesk focus
  // effect) resolves it once the project list and conversations load. A
  // failed or restricted target surfaces through that contract's own
  // diagnosable errors — the link itself is never silently rewritten to
  // another project or issue.
  // #946/#847 F1: the first focus nonce is the initial entry load — a
  // shared link or a reload of its address. The counter starts at 1 and
  // the initial request consumes 1, so every later in-app or history
  // navigation gets 2, 3, …: no later request can be mistaken for the
  // initial one.
  const focusNonce = useRef(1)
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(() => {
    const link = readWorkbenchLink()
    return link.project && link.issue ? { project: link.project, issue: link.issue, nonce: focusNonce.current++ } : null
  })
  // Project-only deep links (initial load or popstate) select the project
  // without naming an issue. The nonce makes each popstate a one-shot
  // request: the workspace applies it once and later project changes by the
  // user are never fought over.
  const [deepLink, setDeepLink] = useState<{ project: string; nonce: number; hold?: boolean }>(() => {
    const link = readWorkbenchLink()
    return link.issue || !link.project ? { project: '', nonce: 0 } : { project: link.project, nonce: 1 }
  })
  // The address state the workbench selection last matched. It starts at
  // the loaded URL so a shared link is recognised instead of being pushed
  // twice; the sync only ever writes when the settled selection differs.
  const linkSync = useRef(workbenchLinkQuery(readWorkbenchLink()))
  const initialProject = useRef(readWorkbenchLink().project).current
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
  const [opsEntry, setOpsEntry] = useState<{ target: OpsLocateTarget; nonce: number } | null>(null)
  const opsNonce = useRef(0)

  const openIssue = useCallback((project: string, issue: string, viaHistory = false) => {
    // #946/#847 F1: a popstate back onto the very entry the rules page was
    // opened from restores the rules page; any other focus request lands
    // on the issue. The initial request keeps nonce 1; history and in-app
    // navigations both consume fresh nonces from here on.
    const origin = viaHistory ? readConfigReturn() : null
    setFocusIssue({
      project,
      issue,
      nonce: ++focusNonce.current,
      ...(origin && origin.project === project && origin.issue === issue ? { restoreConfig: origin } : {}),
    })
    // A popstate re-enters an existing entry: its project-only request, if
    // any, is already applied or superseded by this focus. Resetting the
    // deep link here would fire a fresh project-only request and strip the
    // entry's rules origin, so it is left untouched. In-app jumps keep the
    // reset so no stale project selection fights the new focus.
    if (!viaHistory) setDeepLink((current) => (current.project ? { project: '', nonce: current.nonce + 1 } : current))
    setView('workspace')
  }, [])

  // The workspace's settled selection is mirrored into the address bar. A
  // selection that matches the known address state (including a just-popped
  // one) writes nothing; a real navigation pushes a new history entry so
  // back/forward can revisit previous projects and issues.
  const onWorkbenchLink = useCallback((sel: WorkbenchLinkSelection) => {
    const query = workbenchLinkQuery(sel)
    if (query === linkSync.current) return
    linkSync.current = query
    // #946/#847 F1: a new entry never carries the rules-page origin —
    // pushState clones the current entry's state, so it is stripped here.
    // The origin stays on the entry it was bound to and can be restored
    // only by a reload of, or a history return to, that entry.
    window.history.pushState(stripConfigReturnState(), '', query || window.location.pathname)
  }, [])

  // Back/forward: the popped address names the target again. A project+
  // issue link reuses the ops jump contract; a project-only link selects
  // the project through the workspace. The ops area keeps its own state —
  // a workbench link always returns to the workbench view.
  useEffect(() => {
    const onPop = () => {
      const link = readWorkbenchLink()
      linkSync.current = workbenchLinkQuery(link)
      if (link.project && link.issue) openIssue(link.project, link.issue, true)
      else {
        setFocusIssue(null)
        // A popstate back to the original root entry holds the workspace's
        // address sync: the desk must not push a project-only address over
        // the popped / — that would drop the forward history.
        setDeepLink((current) => ({ project: link.project, nonce: current.nonce + 1, hold: !link.project }))
        setView('workspace')
      }
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [openIssue])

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
          initialProject={initialProject}
          deepLink={deepLink}
          onWorkbenchLink={onWorkbenchLink}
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
