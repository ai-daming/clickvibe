import { useCallback, useEffect, useRef, useState, type ComponentType } from 'react'
import { apiGet } from '../../api/client'
import type { ProjectsResponse } from '../../api/types'
import type { LogLocate, UsageLocate } from './locate'
import {
  OPS_SUBVIEWS,
  type OpsLocateTarget,
  type OpsSubview,
  type OpsViewProps,
} from './contracts'
import OpsLogs from './OpsLogs'
import OpsOverview from './OpsOverview'
import OpsPosts from './OpsPosts'
import OpsRuntime from './OpsRuntime'
import OpsStorage from './OpsStorage'
import OpsUsage from './OpsUsage'

// OpsArea is the shell of the 运维与观察 half of the console. It owns the
// sub-tab navigation and the shared project filter, fetches the project
// list once for all subviews, and renders the designated subview
// component. Issue #646 adds the cross-entry locate wiring: onLocate
// resolves an OpsLocateTarget here — switching the subview and handing
// the locate to the target view — so the global logs, single-issue
// collab and usage entries stay mutually locatable without any of them
// importing or nesting another. Props contract (OpsViewProps) and the
// workspace jump (onOpenIssue) are fixed here.

const VIEWS: Record<OpsSubview, ComponentType<OpsViewProps>> = {
  overview: OpsOverview,
  runtime: OpsRuntime,
  posts: OpsPosts,
  logs: OpsLogs,
  storage: OpsStorage,
  usage: OpsUsage,
}

export default function OpsArea({
  onOpenIssue,
}: {
  onOpenIssue: (project: string, issue: string) => void
}) {
  const [subview, setSubview] = useState<OpsSubview>('overview')
  const [projects, setProjects] = useState<string[]>([])
  const [project, setProject] = useState('')
  const [locate, setLocate] = useState<LogLocate | UsageLocate | null>(null)
  const [error, setError] = useState<string | null>(null)
  const gen = useRef(0)

  useEffect(() => {
    const mine = ++gen.current
    apiGet<ProjectsResponse>('/api/projects')
      .then((d) => {
        if (mine !== gen.current) return
        setProjects(d.projects ?? [])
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

  const onProjectChange = useCallback((p: string) => setProject(p), [])

  // Single resolver of cross-entry locates: a collab target reuses the
  // existing 协作复盘 entry (CollabView stays the single replay view), a
  // logs or usage target switches the subview and delivers the locate.
  // Views never import each other; recursion is structurally impossible.
  const onLocate = useCallback((target: OpsLocateTarget) => {
    if (target.view === 'collab') return // CollabView is opened inline by OpsLogs today
    setLocate(target.locate)
    setSubview(target.view)
  }, [])

  const props: OpsViewProps = {
    projects,
    project,
    onProjectChange,
    onOpenIssue,
    onLocate,
    initialLocate: locate,
  }
  const View = VIEWS[subview]

  return (
    <section aria-label="运维与观察" className="flex-1 overflow-y-auto px-4 py-6">
      <div role="tablist" aria-label="运维子视图" className="flex flex-wrap gap-1">
        {OPS_SUBVIEWS.map((t) => (
          <button
            key={t.id}
            role="tab"
            type="button"
            aria-selected={subview === t.id}
            onClick={() => setSubview(t.id)}
            className={
              subview === t.id
                ? 'rounded-md bg-accent px-3 py-1 text-sm text-white'
                : 'rounded-md px-3 py-1 text-sm text-inkMuted hover:text-ink'
            }
          >
            {t.label}
          </button>
        ))}
      </div>
      {error && (
        <div role="alert" className="mt-3 rounded-lg bg-danger/10 px-3 py-2 text-sm text-danger">
          {error}
        </div>
      )}
      <div className="mt-4">
        <View key={locate ? JSON.stringify(locate) : 'no-locate'} {...props} />
      </div>
    </section>
  )
}
