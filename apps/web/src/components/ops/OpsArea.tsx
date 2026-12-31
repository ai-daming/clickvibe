import { useCallback, useEffect, useRef, useState, type ComponentType } from 'react'
import { Activity, ChartNoAxesColumn, Database, FolderKanban, List, MessagesSquare, Radio, ScrollText, Server, ShieldCheck, SquareTerminal, Wrench } from 'lucide-react'
import { apiGet } from '../../api/client'
import type { ProjectsResponse } from '../../api/types'
import type { LogLocate, UsageLocate } from './locate'
import { OPS_SUBVIEWS, RUNTIME_SUBVIEWS, type BoardScope, type OpsEntry, type OpsLocateTarget, type OpsSubview, type OpsViewProps, type RuntimeSubview } from './contracts'
import { buildConsoleRoute, parseConsoleRoute, sameSystemRoute } from '../../consoleRoute'
import OpsLogs from './OpsLogs'
import OpsOverview from './OpsOverview'
import OpsPosts from './OpsPosts'
import OpsRules from './OpsRules'
import OpsRuntime from './OpsRuntime'
import OpsStorage from './OpsStorage'
import OpsUsage from './OpsUsage'
import RunnerManagement from './RunnerManagement'

// OpsArea is the shell of the 运维与观察 half of the console. It owns the
// sub-tab navigation and the shared project filter, fetches the project
// list once for all subviews, and renders the designated subview
// component. Issue #646 adds the cross-entry locate wiring: OpsArea is
// the SINGLE resolver of OpsLocateTarget — a collab target opens the
// specified issue's replay (closed issues included) on the logs subview's
// inline CollabView, a logs/usage target switches the subview and hands
// over the locate. A manual tab or project switch clears the previous
// locate/replay so it cannot revive, and remounts consume the delivered
// target exactly once — one navigation, one query. Props contract
// (OpsViewProps) and the workspace jump (onOpenIssue) are fixed here.

const VIEWS: Record<Exclude<OpsSubview, 'posts' | 'runner-config'>, ComponentType<OpsViewProps & { page?: RuntimeSubview }>> = {
  overview: OpsOverview,
  runtime: OpsRuntime,
  'runner-team': OpsRuntime,
  'project-runtime': OpsRuntime,
  channels: OpsRuntime,
  audit: OpsRuntime,
  logs: OpsLogs,
  rules: OpsRules,
  storage: OpsStorage,
  usage: OpsUsage,
}

export default function OpsArea({
  onOpenIssue,
  entry,
  onEntryConsumed,
  scope,
  onScopeChange,
  boardScope,
  onBoardScopeChange,
  onNavigate,
  pages,
  entryLabel = '系统与管理',
  onEntryChange,
}: {
  onOpenIssue: (project: string, issue: string) => void
  /**
   * Incoming cross-half locate (issue #646), nonce-stamped by App so the
   * same target can be re-fired. Resolved exactly once per nonce.
   */
  entry?: { target: OpsLocateTarget; nonce: number } | null
  /**
   * Called once the delivered entry has been consumed, so App can drop it:
   * the entry belongs to this mount only. Without this, leaving the ops
   * half and re-entering manually would replay the old target and re-fire
   * its query.
   */
  onEntryConsumed?: () => void
  scope?: { project: string; page: OpsSubview }
  onScopeChange?: (value: { project: string; page: OpsSubview }) => void
  boardScope?: BoardScope
  onBoardScopeChange?: (scope: BoardScope) => void
  onNavigate?: () => void
  /**
   * Issue #1081: the subviews the current top-bar entry surfaces. When
   * absent (direct component use, tests) every subview stays listed.
   */
  pages?: readonly OpsSubview[]
  /** The top-bar entry owning this mounted ops shell (issue #1081). */
  entryLabel?: string
  /**
   * Issue #1084: request a top-bar entry switch (Runner 与 Team → 系统与管理
   * shortcut). The shell resolves it; optional for direct component use.
   */
  onEntryChange?: (entry: OpsEntry, page?: OpsSubview) => void
}) {
  // The first entry is folded into the initial state so the target subview
  // is the first thing ever mounted — no placeholder subview flashes or
  // fetches on the way to the requested one.
  const first = entry?.target
  const [subview, setSubview] = useState<OpsSubview>(() =>
    first ? (first.view === 'collab' ? 'logs' : first.view) : (scope?.page ?? 'overview'),
  )
  const [version, setVersion] = useState('')
  const [projects, setProjects] = useState<string[]>([])
  const [project, setProject] = useState(() =>
    first ? (first.view === 'collab' ? first.project : (first.locate.project ?? '')) : (scope?.project ?? ''),
  )
  const [locate, setLocate] = useState<LogLocate | UsageLocate | null>(() =>
    first && first.view !== 'collab' ? first.locate : null,
  )
  const [collab, setCollab] = useState<{ project: string; issue: string } | null>(() =>
    first?.view === 'collab' ? { project: first.project, issue: first.issue } : null,
  )
  const [navKey, setNavKey] = useState(first ? 1 : 0)
  const [appliedNonce, setAppliedNonce] = useState(entry?.nonce ?? 0)
  const [error, setError] = useState<string | null>(null)
  const gen = useRef(0)

  // Keep manual system navigation independent from a one-shot deep link.
  useEffect(() => {
    if (!locate && !collab) {
      reportedScope.current = { page: subview, project }
      onScopeChange?.({ page: subview, project })
    }
  }, [subview, project, locate, collab, onScopeChange])

  // Issue #1135: the URL is the location authority. When the shell delivers
  // a scope that differs from what this mount last reported, the change came
  // from the address bar (a landing or popstate): adopt it in place and drop
  // the one-shot targets it supersedes. A scope equal to the last reported
  // one is the echo of this mount's own report and must not revert it.
  const reportedScope = useRef<{ page: OpsSubview; project: string } | null>(
    scope ? { page: scope.page, project: scope.project ?? '' } : null,
  )
  useEffect(() => {
    if (!scope) return
    const next = { page: scope.page, project: scope.project ?? '' }
    const last = reportedScope.current
    if (last && last.page === next.page && last.project === next.project) return
    // #1135: the URL is the location authority. A delivery naming an
    // address other than the current history entry is the stale route
    // snapshot of a navigation still in flight — adopting it would revert
    // the mount and re-report, forever ping-ponging the scope. Only a
    // delivery whose route identity matches the live address (a landing, a
    // popstate, or the echo of this mount's own report) is adopted; the
    // raw href string is not the identity — a differently encoded project
    // query or an extra unrelated parameter names the same position.
    const live = parseConsoleRoute(window.location.pathname, window.location.search)
    if (!sameSystemRoute(live, next.page, next.project)) return
    reportedScope.current = next
    setSubview((cur) => (cur === next.page ? cur : next.page))
    setProject((cur) => (cur === next.project ? cur : next.project))
    setLocate(null)
    setCollab(null)
  }, [scope])

  // The delivered entry belongs to this mount: report it consumed so App
  // clears it and a later manual re-entry cannot replay an old target.
  useEffect(() => {
    if (entry) onEntryConsumed?.()
  }, [entry, onEntryConsumed])

  useEffect(() => {
    const mine = ++gen.current
    apiGet<ProjectsResponse>('/api/projects')
      .then((d) => {
        if (mine !== gen.current) return
        setProjects(d.projects ?? [])
        setVersion(d.version ?? '')
        setError(null)
      })
      .catch((err) => {
        if (mine !== gen.current) return
        setError(err instanceof Error ? err.message : '读取项目失败')
      })
    return () => {
      gen.current++
    }
  }, [])

  const onProjectChange = useCallback((p: string) => {
    setProject(p)
    // A shared-project change invalidates the previous locate and a replay
    // opened for another project; clearing without a navKey bump keeps the
    // subview mounted — one state flip, no refetch and no revived locate.
    setLocate(null)
    setCollab(null)
  }, [])

  // Single resolver of cross-entry locates: a collab target opens the
  // specified issue's replay through the logs subview's inline CollabView
  // (closed historical issues included), a logs or usage target switches
  // the subview and delivers the locate. Views never import each other;
  // recursion is structurally impossible.
  const applyTarget = useCallback((target: OpsLocateTarget) => {
    if (target.view === 'collab') {
      setCollab({ project: target.project, issue: target.issue })
      setLocate(null)
      setSubview('logs')
      if (target.project) setProject(target.project)
    } else {
      setCollab(null)
      setLocate(target.locate)
      setSubview(target.view)
      if (target.locate.project !== undefined) setProject(target.locate.project)
    }
    // Remount the target view so a mount-time initialLocate / initialCollab
    // is consumed exactly once — one navigation, one query, never two.
    setNavKey((k) => k + 1)
  }, [])

  // Resolve a fresh entry while already mounted (React's "adjust state"
  // pattern): the target subview replaces the current one in the same
  // render pass, so nothing else ever mounts in between.
  if (entry && entry.nonce !== appliedNonce) {
    setAppliedNonce(entry.nonce)
    applyTarget(entry.target)
  }

  // Manual tab switches clear one-shot targets. The runtime tabs share the
  // same mounted OpsRuntime and its status read.
  const selectSubview = useCallback((t: OpsSubview) => {
    setSubview((cur) => {
      if (cur !== t) {
        setLocate(null)
        setCollab(null)
      }
      return t
    })
  }, [])

  const props: OpsViewProps = {
    projects,
    project,
    onProjectChange,
    onOpenIssue,
    onLocate: applyTarget,
    initialLocate: locate,
    initialCollab: collab,
    onEntryRequest: onEntryChange,
    onSubviewChange: selectSubview,
  }
  const View = subview === 'posts' || subview === 'runner-config' ? null : VIEWS[subview]
  const runtimeSubview = RUNTIME_SUBVIEWS.find((view) => view.id === subview)

  const icons = {
    overview: List,
    'runner-config': Wrench,
    runtime: Activity,
    'runner-team': Server,
    'project-runtime': FolderKanban,
    channels: Radio,
    audit: ShieldCheck,
    posts: MessagesSquare,
    logs: SquareTerminal,
    rules: ScrollText,
    storage: Database,
    usage: ChartNoAxesColumn,
  }
  // The top-bar entry owns the sidebar: only the subviews its entry
  // surfaces are listed (issue #1081), in that entry's declared order;
  // without an entry every subview is listed exactly as before.
  const tabs = pages
    ? pages.flatMap((id) => {
        const tab = OPS_SUBVIEWS.find((t) => t.id === id)
        return tab ? [tab] : []
      })
    : OPS_SUBVIEWS
  return (
    <>
      <aside className="cv-side" aria-label="系统导航">
        <div className="cv-group">系统</div>
        <div role="tablist" aria-label="运维子视图" aria-orientation="vertical">
          {tabs.map((t) => {
            const Icon = icons[t.id]
            return (
              <button
                key={t.id}
                role="tab"
                className="cv-link"
                aria-selected={subview === t.id}
                onClick={() => {
                  selectSubview(t.id)
                  onNavigate?.()
                }}
              >
                <Icon />
                {t.label}
              </button>
            )
          })}
        </div>
        {version && <div className="cv-version">ClickVibe · {version}</div>}
      </aside>
      <main aria-label="运维与观察" className="cv-main">
        <div className="cv-bar">
          <Server size={17} /> {entryLabel} <span>/</span>
          <b>{OPS_SUBVIEWS.find((t) => t.id === subview)?.label}</b>
        </div>
        <div className="cv-page">
          {error && (
            <div role="alert" className="cv-error">
              {error}
            </div>
          )}
          {subview === 'runner-config'
            ? <RunnerManagement key={navKey} />
            : View
              ? <View key={navKey} {...props} page={runtimeSubview} />
              : <OpsPosts key={navKey} {...props} scope={boardScope} onScopeChange={onBoardScopeChange} />}
        </div>
      </main>
    </>
  )
}
