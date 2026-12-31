import { useCallback, useEffect, useRef, useState } from 'react'
import { Menu, PanelLeftClose, PanelLeftOpen } from 'lucide-react'
import Logo from './components/Logo'
import NavTabs, { type View } from './components/NavTabs'
import TeamArea from './components/TeamArea'
import OpsArea from './components/ops/OpsArea'
import { DEFAULT_BOARD_SCOPE, OPS_ENTRY_LABELS, entryForPage, entryPages, normalizeEntryPage, type FocusIssue, type OpsEntry, type OpsLocateTarget, type OpsSubview } from './components/ops/contracts'
import { buildConsoleRoute, parseConsoleRoute, sameSystemRoute, type ConsoleDestination, type ConsoleRoute, type ProjectRoute } from './consoleRoute'
import { applyTheme, useTheme, type Theme } from './theme'
import Workspace from './components/Workspace'

// App is the two-half shell from #626: the requirement workspace (#627)
// and the operations & observation area (#628). Issue #646 wires the
// cross-entry navigation between the two halves: an ops jump (onOpenIssue)
// focuses the workspace on one project+issue; a locate fired from the
// workbench replay (CollabView through Canvas) switches to the ops area
// with an entry the shell resolves — a collab target opens the specified
// issue's replay, a logs/usage target lands on that subview with the
// locate. An entry is consumed exactly once (OpsArea reports back through
// onEntryConsumed, mirroring focusIssue): after leaving the ops half the
// stale entry is gone, so a manual re-entry cannot replay an old target
// or re-fire its query — only a fresh locate (new nonce) ever re-fires.

// Issue #1135: the address bar is the single authority for the console's
// position. The shell parses location.pathname/search through
// parseConsoleRoute into the shell route state; every in-app navigation
// goes through the history API first (pushState for real movements,
// replaceState only for the two default entries / and /system) and then
// re-reads the URL, so a refresh and a popstate restore the same page
// through exactly the same code path. The workbench reports its settled
// position through onProjectNavigate (App pushes it) and resolves the root
// landing through onResolveRoot (App replaces only while the URL is still
// /). Unknown or stale addresses are never rewritten silently: an invalid
// route renders an in-page diagnostic and keeps its URL. Transient shell
// state (sidebar collapse, drawer, theme, the reserved 团队与规范 entry)
// never enters the URL.

// Issue #1081: the top bar carries five first-class entries. The
// workbench entry hosts the Workspace; the three ops entries mount the
// same OpsArea with the entry's own subview set; 团队与规范 is a reserved
// shell without its own address. The ops entry shown is derived from the
// URL's /system/<page> via entry ownership; each entry remembers its last
// subview so switching entries lands on that entry's own view.
const isOpsEntry = (view: View): view is OpsEntry =>
  view === 'runners' || view === 'board' || view === 'system'

const DEFAULT_ENTRY_PAGES: Record<OpsEntry, OpsSubview> = { runners: 'runtime', board: 'posts', system: 'overview' }

export default function App() {
  // The route parsed from the current history entry. Every history write
  // and every popstate re-reads the URL through this state — never the
  // other way around.
  const [route, setRoute] = useState<ConsoleRoute>(() =>
    parseConsoleRoute(window.location.pathname, window.location.search),
  )
  // Issue #1089: the presentation-only theme switch lives in the top bar.
  const [theme, setThemeState] = useTheme()
  useEffect(() => {
    applyTheme(theme)
  }, [theme])
  const setTheme = useCallback((next: Theme) => setThemeState(next), [setThemeState])
  const toggleTheme = useCallback(() => {
    setTheme(theme === 'rpg' ? 'classic' : 'rpg')
  }, [theme, setTheme])
  const [collapsed, setCollapsed] = useState(false)
  const [drawer, setDrawer] = useState(false)
  const menu = useRef<HTMLButtonElement>(null)
  const collapseButton = useRef<HTMLButtonElement>(null)
  const closeDrawer = useCallback(() => {
    setDrawer(false)
    menu.current?.focus()
  }, [])
  // The reserved 团队与规范 entry is shell state without an address: the
  // URL keeps naming the last console position and switching back restores
  // it from the URL alone.
  const [teamOpen, setTeamOpen] = useState(false)
  // Per-entry ops subview memory (issue #1081): each ops entry remembers
  // its own last view, so switching entries never loses it. The shared
  // project filter and the last visited project live alongside — all are
  // shell conveniences re-derived from URL routes, never authority.
  const entryPageMemory = useRef<Record<OpsEntry, OpsSubview>>({ ...DEFAULT_ENTRY_PAGES })
  const systemProject = useRef('')
  // Issue #1081/#1135: the workbench top-bar entry returns to the last
  // visited project address — the full ProjectRoute the URL names, not a
  // reconstructed home page — so switching away and back keeps the exact
  // conversation/issue/filter the user left. Navigating to the address
  // already shown is dropped by `navigate`, so a return without a move
  // never pushes a duplicate history entry.
  const lastProjectRoute = useRef<ProjectRoute | null>(null)
  const [fromEntry, setFromEntry] = useState<OpsEntry | null>(null)
  const [boardScope, setBoardScope] = useState(DEFAULT_BOARD_SCOPE)
  const [opsEntry, setOpsEntry] = useState<{ target: OpsLocateTarget; nonce: number } | null>(null)
  const opsNonce = useRef(0)
  // The first focus nonce is the initial entry load (#946/#847 F1): every
  // later in-app jump gets 2, 3, … so no request can be mistaken for the
  // initial one.
  const focusNonce = useRef(1)
  const [focusIssue, setFocusIssue] = useState<FocusIssue | null>(null)

  // Which top-bar entry the URL names. A /system/<page> route maps through
  // entry ownership; the reserved 团队与规范 entry is pure shell state.
  const systemEntry: OpsEntry | null =
    !teamOpen && route.kind === 'system' ? entryForPage(route.page) : null
  const currentView: View = teamOpen ? 'team' : systemEntry ?? 'workbench'
  const workbenchActive = !teamOpen && !systemEntry && (route.kind === 'project' || route.kind === 'root')

  // /system names no page: the default system entry normalizes in place
  // (replaceState) so the back stack is not polluted by a landing.
  const normalizeRoute = useCallback((parsed: ConsoleRoute): ConsoleRoute => {
    if (parsed.kind !== 'system-root') return parsed
    const dest: ConsoleDestination = {
      kind: 'system',
      page: 'overview',
      ...(parsed.project ? { project: parsed.project } : {}),
    }
    window.history.replaceState({}, '', buildConsoleRoute(dest))
    return dest
  }, [])

  // A cold mount never fires popstate: the initial parse alone would leave
  // /system (names no page) stuck without an owning entry. The same
  // normalization navigate and popstate apply runs once on mount, replacing
  // the landing in place (no back-stack pollution).
  useEffect(() => {
    setRoute(normalizeRoute(parseConsoleRoute(window.location.pathname, window.location.search)))
  }, [normalizeRoute])

  // One navigation primitive: write the history entry (push by default,
  // replace only for default landings), then re-read the URL. A navigation
  // to the address already shown is dropped entirely — no duplicate or
  // meaningless history entry.
  const navigate = useCallback(
    (dest: ConsoleDestination, replace = false) => {
      const href = buildConsoleRoute(dest)
      if (window.location.pathname + window.location.search === href) return
      // #1135: a system navigation to a route the live address already
      // names (same page and project, however its query is encoded or
      // extended) is the same position — drop it so the echo of an
      // adopted landing or popstate scope never rewrites the address or
      // adds a history entry. App owns the only URL writes.
      if (dest.kind === 'system' || dest.kind === 'system-root') {
        const destPage = dest.kind === 'system' ? dest.page : undefined
        if (sameSystemRoute(parseConsoleRoute(window.location.pathname, window.location.search), destPage, dest.project)) return
      }
      if (replace) window.history.replaceState({}, '', href)
      else window.history.pushState({}, '', href)
      setRoute(normalizeRoute(parseConsoleRoute(window.location.pathname, window.location.search)))
    },
    [normalizeRoute],
  )

  useEffect(() => {
    // Back/forward re-reads the URL. /system is normalized on the popped
    // entry itself; everything else restores exactly what the URL names.
    const onPop = () => {
      setTeamOpen(false)
      setRoute(normalizeRoute(parseConsoleRoute(window.location.pathname, window.location.search)))
    }
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [normalizeRoute])

  // Shell conveniences follow manual reports and explicit requests only:
  // a locate landing (or any URL-driven route) is a position, not the
  // entry's remembered view.
  const rememberEntryPage = useCallback((page: OpsSubview, project?: string) => {
    entryPageMemory.current[entryForPage(page)] = page
    systemProject.current = project ?? ''
  }, [])
  useEffect(() => {
    if (route.kind === 'project') lastProjectRoute.current = route
    // A URL-driven system route carries the actual project filter (cold
    // open or popstate); top-bar switches must keep following it.
    if (route.kind === 'system') systemProject.current = route.project ?? ''
  }, [route])

  // The workbench settles the root landing: replace / with the resolved
  // project's address — only while the URL is still the root.
  const onResolveRoot = useCallback(
    (project: string) => {
      if (window.location.pathname !== '/' || !project) return
      navigate({ kind: 'project', project, page: 'home' }, true)
    },
    [navigate],
  )

  // The workbench's settled position is mirrored into the address bar.
  const onProjectNavigate = useCallback(
    (next: ProjectRoute) => {
      navigate(next)
    },
    [navigate],
  )

  // Cross-half jump: open one project+issue. The URL moves to the issue's
  // semantic path and the existing focus contract fires once per nonce.
  const openIssue = useCallback(
    (project: string, issue: string) => {
      navigate({ kind: 'project', project, page: 'issue', issueId: issue })
      setFocusIssue({ project, issue, nonce: ++focusNonce.current })
      setTeamOpen(false)
    },
    [navigate],
  )

  // Top-bar navigation. An ops entry navigates to its remembered subview
  // (or the requested page); the shown entry is derived from the resulting
  // URL. The workbench returns to the last project's address — the URL,
  // not shell memory, restores the exact page.
  const changeView = useCallback(
    (next: View, requestedPage?: OpsSubview) => {
      if (isOpsEntry(next)) {
        setFromEntry(null)
        setTeamOpen(false)
        const page = normalizeEntryPage(next, requestedPage ?? entryPageMemory.current[next])
        if (requestedPage) rememberEntryPage(page)
        navigate({
          kind: 'system',
          page,
          ...(systemProject.current ? { project: systemProject.current } : {}),
        })
      } else if (next === 'workbench') {
        setTeamOpen(false)
        navigate(
          lastProjectRoute.current
            ? lastProjectRoute.current
            : { kind: 'root' },
        )
      } else {
        // 团队与规范: reserved shell, no address of its own.
        setFromEntry(null)
        setTeamOpen(true)
      }
      setDrawer(false)
    },
    [navigate, rememberEntryPage],
  )

  const openSystemIssue = useCallback(
    (project: string, issue: string) => {
      setFromEntry(systemEntry ?? 'system')
      openIssue(project, issue)
    },
    [openIssue, systemEntry],
  )

  const returnToSystem = useCallback(() => {
    const target = fromEntry ?? 'system'
    navigate({
      kind: 'system',
      page: normalizeEntryPage(target, entryPageMemory.current[target]),
      ...(systemProject.current ? { project: systemProject.current } : {}),
    })
    setFromEntry(null)
    setDrawer(false)
  }, [fromEntry, navigate])

  const focusConsumed = useCallback(() => setFocusIssue(null), [])
  const entryConsumed = useCallback(() => setOpsEntry(null), [])

  // OpsArea reports manual subview/project changes; the shell mirrors them
  // into the URL. The ops entry that owns the page is derived from it.
  const changeOpsScope = useCallback(
    (s: { project: string; page: OpsSubview }) => {
      rememberEntryPage(s.page, s.project)
      navigate({ kind: 'system', page: s.page, ...(s.project ? { project: s.project } : {}) })
    },
    [navigate, rememberEntryPage],
  )

  // From the workbench replay back into the ops area. A collab target from
  // the workspace means "open that issue's replay" — the workspace itself
  // is the replay host, so it resolves through the existing jump contract.
  const onLocate = useCallback(
    (target: OpsLocateTarget) => {
      if (target.view === 'collab') {
        openIssue(target.project, target.issue)
        return
      }
      const project = target.locate.project ?? ''
      navigate({ kind: 'system', page: target.view, ...(project ? { project } : {}) })
      setOpsEntry({ target, nonce: ++opsNonce.current })
      setFromEntry(null)
      setDrawer(false)
    },
    [navigate, openIssue],
  )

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
            type="button"
            className="cv-icon"
            data-testid="theme-toggle"
            aria-pressed={theme === 'rpg'}
            aria-label={theme === 'rpg' ? '切换简洁默认主题' : '切换像素 RPG 主题'}
            title={theme === 'rpg' ? '切换简洁默认主题' : '切换像素 RPG 主题'}
            onClick={toggleTheme}
          >
            {theme === 'rpg' ? '🖥️' : '🎮'}
          </button>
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
          view={currentView}
          onChange={changeView}
          rpg={theme === 'rpg'}
        />
      </header>
      {route.kind === 'invalid' && (
        <main aria-label="页面诊断" className="cv-main">
          <div className="cv-page">
            <div role="alert" className="cv-error" data-testid="route-error">
              地址无法识别：<code>{route.pathname}</code>
              。请检查链接是否完整，或从顶部导航进入。此地址不会被自动改写。
            </div>
          </div>
        </main>
      )}
      <div hidden={!workbenchActive} className={workbenchActive ? 'contents' : undefined}>
        <Workspace
          active={workbenchActive}
          route={route.kind === 'project' ? route : undefined}
          focusIssue={focusIssue}
          onFocusConsumed={focusConsumed}
          onProjectNavigate={onProjectNavigate}
          onResolveRoot={onResolveRoot}
          onLocate={onLocate}
          onReturnToSystem={fromEntry ? returnToSystem : undefined}
          onNavigate={() => setDrawer(false)}
        />
      </div>
      {teamOpen && <TeamArea />}
      {systemEntry && route.kind === 'system' && (
        <OpsArea
          key={systemEntry}
          entryLabel={OPS_ENTRY_LABELS[systemEntry]}
          pages={entryPages(systemEntry)}
          onOpenIssue={openSystemIssue}
          entry={opsEntry}
          onEntryConsumed={entryConsumed}
          scope={{
            project: route.project ?? '',
            page: route.page,
          }}
          onScopeChange={changeOpsScope}
          boardScope={boardScope}
          onBoardScopeChange={setBoardScope}
          onNavigate={() => setDrawer(false)}
          onEntryChange={changeView}
        />
      )}
    </div>
  )
}
