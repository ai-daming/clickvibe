import { useCallback, useEffect, useRef, useState } from 'react'
import { RefreshCw } from 'lucide-react'
import { apiGet } from '../../api/client'
import type { ProjectStatusView } from '../../api/types'
import ProjectRules from '../ProjectRules'
import { ProjectIdentity, projectReadNotices, type ProjectReadState } from '../projectIdentity'
import type { OpsViewProps } from './contracts'
import { normalizeStatus } from './runtimeModel'

// Issue #1081 follow-up: the project rules view was reachable only through
// the workbench project configuration page; this subview surfaces the SAME
// view (the runtime-owned ProjectRules component, the same /api/status
// data) under 系统与管理. It adds no rule derivation of its own — every
// effective rule, fallback display and warning comes from ProjectRules and
// the shared project-read notices, so both entries always tell the same
// story. A failed or project-less read never keeps a previous rule
// conclusion on display (read range: GET /api/status).
export default function OpsRules({ projects, project, onProjectChange }: OpsViewProps) {
  // The whole successful /api/status response is kept project-keyed and the
  // selected project's entry is derived at render time (the same shape the
  // workbench useProjectScope reader uses). A pending, failed or out-of-order
  // read therefore never shows one project the other project's rules or
  // fallback identity — OpsArea keeps this view mounted across selections.
  const [infos, setInfos] = useState<ProjectStatusView[]>([])
  const [read, setRead] = useState<ProjectReadState>({ loading: true, loaded: false, error: '', returned: [] })
  const gen = useRef(0)

  const load = useCallback(() => {
    const mine = ++gen.current
    // A fresh read starts with an empty range: the previous response's
    // project names must not mark a project as already returned while this
    // read is still pending.
    setRead({ loading: true, loaded: false, error: '', returned: [] })
    apiGet<unknown>('/api/status')
      .then((raw) => {
        if (mine !== gen.current) return
        const status = normalizeStatus(raw)
        if (!status) {
          setRead({ loading: false, loaded: true, error: 'GET /api/status 项目资料数据异常', returned: [] })
          return
        }
        setInfos(status.projects)
        setRead({ loading: false, loaded: true, error: '', returned: status.projects.map((p) => p.name) })
      })
      .catch((err) => {
        if (mine !== gen.current) return
        setRead({ loading: false, loaded: true, error: err instanceof Error ? err.message : '读取项目失败', returned: [] })
      })
  }, [project])

  useEffect(() => {
    void load()
    return () => {
      gen.current++
    }
  }, [load])

  const info = infos.find((p) => p.name === project)

  const notices = projectReadNotices(project, info, read, 'config')
  const historicalOnly = Boolean(read.error) || (read.loaded && !read.returned.includes(project))
  return (
    <section aria-label="项目规则" data-testid="ops-rules" className="space-y-4">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-base font-semibold">项目规则</h2>
        <label className="flex min-w-0 max-w-full items-center gap-1 text-xs text-inkMuted">
          <span className="shrink-0">项目</span>
          <select
            aria-label="系统项目筛选"
            value={project}
            onChange={(event) => onProjectChange(event.target.value)}
            className="min-w-0 rounded-lg border border-line bg-surfaceRaised px-2 py-1 text-sm text-ink"
          >
            <option value="">全部项目</option>
            {projects.map((name) => <option key={name} value={name}>{name}</option>)}
          </select>
        </label>
        <button
          type="button"
          onClick={() => void load()}
          aria-busy={read.loading}
          aria-label="刷新项目规则"
          className="ml-auto flex cursor-pointer items-center gap-1.5 rounded-lg border border-line px-3 py-1.5 text-sm hover:bg-surface"
        >
          <RefreshCw size={14} /> {read.loading ? '读取中…' : '刷新'}
        </button>
      </div>
      {!project && (
        <p className="text-sm text-inkMuted">请先在上方选择一个项目，再查看其生效交付规则。</p>
      )}
      {project && read.loading && !read.loaded && !info && (
        <p role="status" className="text-sm text-inkMuted">正在读取项目资料（/api/status）…</p>
      )}
      {project && notices.length > 0 && (
        <div
          role="alert"
          data-testid="ops-rules-notice"
          className="space-y-1 rounded-lg border border-line bg-surfaceRaised px-3 py-2 text-sm"
        >
          {notices.map((notice) => (
            <p key={notice}>{notice}</p>
          ))}
        </div>
      )}
      {project && info && !historicalOnly && <ProjectRules project={info} />}
      {project && historicalOnly && (
        <div data-testid="ops-rules-known" className="rounded-xl border border-line bg-surfaceRaised p-4">
          <h3 className="mb-2 text-base font-semibold">已知项目信息</h3>
          <ProjectIdentity project={project} info={info} read={read} variant="inline" testId="ops-rules-identity" />
          <p className="mt-3 text-xs text-inkMuted">
            已核实范围：项目列表来自 /api/projects；已知仓库与目标分支来自 /api/status
            的成功返回。交付规则仅按本次成功返回的资料展示，未返回或读取失败时不沿用上次结论，也不做推测。
          </p>
        </div>
      )}
    </section>
  )
}
