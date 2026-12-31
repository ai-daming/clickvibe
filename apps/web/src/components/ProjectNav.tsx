import { useEffect, useState } from 'react'
import {
  Box,
  ChartNoAxesColumn,
  ChevronsUpDown,
  GitMerge,
  Inbox,
  Layers,
  LayoutDashboard,
  List,
  Search,
  SquarePen,
  SquareTerminal,
  HardDrive,
} from 'lucide-react'
import { apiGet } from '../api/client'
import type { Item, ProjectsResponse, ProjectStatusView } from '../api/types'
import { isTodoPending } from './todoModel'
import { lastProjectKey, loadLastProject } from './StartPage'
import { INITIAL_PROJECT_READ, ProjectIdentity, type ProjectReadState } from './projectIdentity'
import type { FocusIssue } from './ops/contracts'

export const pages = {
  workbench: '工作台',
  desk: '新建需求',
  conversations: '全部会话',
  todo: '待我处理',
  list: '工单列表',
  queue: '合并队列',
  config: '项目配置',
  logs: '执行日志',
  usage: '模型用量',
  storage: '存储占用',
}
export type ProjectNavPage = keyof typeof pages
export type ProjectPage = Exclude<ProjectNavPage, 'conversations'>

// Keep server-returned project facts matched by project name. For a project
// present in the latest response the repository comes from that response only:
// a repo the server removed (for example the project moved to a local
// checkout) must not keep being shown as the current repository, while the
// stable target branch may fall back to the previously known one. A project
// the response omits keeps its known identity and branch but never its
// previous delivery rules — a rule absent from the latest read must not be
// presented as still effective. Delivery approval is likewise never carried
// over from a different project or inferred when absent.
function mergeProjectInfo(prev: ProjectStatusView[], next: ProjectStatusView[]): ProjectStatusView[] {
  const known = new Map(prev.map((p) => [p.name, p]))
  const seen = new Set<string>()
  const merged = next.map((item) => {
    seen.add(item.name)
    const old = known.get(item.name)
    if (!old) return item
    return {
      ...item,
      kind: item.kind || old.kind,
      base: item.base || old.base,
      repo: item.repo,
    }
  })
  for (const old of prev) {
    if (!seen.has(old.name)) merged.push({ ...old, approval: undefined })
  }
  return merged
}

// A failed read leaves identity and branch visible but drops every stored
// delivery rule so a previously returned rule is not presented as current.
function stripStaleRules(projects: ProjectStatusView[]): ProjectStatusView[] {
  return projects.map((p) => ({ ...p, approval: undefined }))
}

function isProjectStatus(v: unknown): v is ProjectStatusView {
  if (typeof v !== 'object' || v === null || Array.isArray(v)) return false
  const name = (v as { name?: unknown }).name
  return typeof name === 'string' && name.trim() !== ''
}

export function useProjectScope(focus?: FocusIssue | null, routeProject?: string) {
  const [directory, setDirectory] = useState<ProjectsResponse>()
  const [info, setInfo] = useState<ProjectStatusView[]>([])
  const [read, setRead] = useState<ProjectReadState>(INITIAL_PROJECT_READ)
  // #1135: the route names the project (address authority); a shared
  // focus names one too; without either the last visited project (or the
  // first known) stays the landing.
  const [selection, setSelection] = useState(() => loadLastProject())
  const [error, setError] = useState('')
  const [attempt, retry] = useState(0)
  useEffect(() => {
    let current = true
    setError('')
    setRead((prev) => ({ ...prev, loading: true }))
    apiGet<ProjectsResponse>('/api/projects')
      .then((data) => {
        if (!current) return
        const projects = (data.projects ?? []).filter((p) => typeof p === 'string' && p.trim())
        setDirectory({ ...data, projects })
        if (!projects.length) setError('暂无可用项目')
      })
      .catch((err) => {
        if (current) setError('读取项目失败：' + err.message)
      })
    // Status enriches the project label and read-only configuration. It never
    // determines the target of a write and never discards known same-project
    // facts when one read fails or returns a partial list.
    apiGet<{ projects: ProjectStatusView[] }>('/api/status')
      .then((data) => {
        if (!current) return
        if (!data || !Array.isArray(data.projects)) {
          setRead((prev) => ({ ...prev, loading: false, error: '返回的项目资料格式异常' }))
          return
        }
        const valid = data.projects.filter(isProjectStatus)
        setInfo((prev) => mergeProjectInfo(prev, valid))
        setRead({
          loading: false,
          loaded: true,
          error: '',
          returned: valid.map((p) => p.name),
        })
      })
      .catch((err) => {
        if (!current) return
        setInfo(stripStaleRules)
        setRead((prev) => ({
          ...prev,
          loading: false,
          error: err instanceof Error ? err.message : '读取失败',
        }))
      })
    return () => {
      current = false
    }
  }, [attempt])
  const projects = directory?.projects ?? []
  // An explicit request (route, focus) that the directory no longer knows is
  // diagnosed and keeps its address — never silently switched (#1135). A
  // stale remembered selection is not an address: the root falls back to the
  // first current-directory project instead of reporting a missing project.
  const requested = routeProject ?? focus?.project ?? ''
  const missing = !!requested && projects.length > 0 && !projects.includes(requested)
  const project = missing
    ? ''
    : requested || (selection && projects.includes(selection) ? selection : projects[0]) || ''
  useEffect(() => {
    if (!project || !projects.includes(project)) return
    setSelection(project)
    try {
      localStorage.setItem(lastProjectKey(), project)
    } catch {
      /* memory only */
    }
  }, [project, projects])
  return {
    directory,
    info: info.find((p) => p.name === project),
    read,
    projects,
    project: projects.includes(project) ? project : '',
    error: missing ? '原项目已不可用，请重新选择项目。' : error,
    retry: () => retry((n) => n + 1),
    select: (value: string) => setSelection(value),
  }
}

export type ProjectScope = ReturnType<typeof useProjectScope>

export function ProjectPicker({ scope }: { scope: ProjectScope }) {
  return (
    <label className="cv-project">
      <span className="cv-mark">
        <Layers />
      </span>
      <span className="min-w-0">
        {scope.project ? (
          <ProjectIdentity
            project={scope.project}
            info={scope.info}
            read={scope.read}
            variant="stacked"
            testId="picker-project-identity"
          />
        ) : (
          <strong className="block truncate">选择项目</strong>
        )}
      </span>
      <ChevronsUpDown size={16} className="ml-auto shrink-0 text-inkMuted" />
      <select aria-label="选择项目" value={scope.project} onChange={(e) => scope.select(e.target.value)}>
        {!scope.project && (
          <option value="" disabled>
            选择项目
          </option>
        )}
        {scope.projects.map((p) => (
          <option key={p}>{p}</option>
        ))}
      </select>
    </label>
  )
}

// #839: the badge and the 待我处理 page share the same classification model.
export function pending(item: Item) {
  return isTodoPending(item)
}

interface Props {
  page: ProjectNavPage
  activeSession: boolean
  count: number
  go: (page: ProjectNavPage) => void
  search: () => void
  children: React.ReactNode
}

export function ProjectNav({ page, activeSession, count, go, search, children }: Props) {
  const icons = {
    workbench: LayoutDashboard,
    desk: SquarePen,
    todo: Inbox,
    list: List,
    queue: GitMerge,
    config: Box,
    logs: SquareTerminal,
    usage: ChartNoAxesColumn,
    storage: HardDrive,
  }
  const link = (key: ProjectPage) => {
    const Icon = icons[key]
    return (
      <button
        className="cv-link"
        aria-current={page === key && !(key === 'desk' && activeSession)}
        onClick={() => go(key)}
      >
        <Icon />
        {pages[key]}
        {key === 'todo' && count > 0 && <span className="cv-count">{count}</span>}
      </button>
    )
  }
  return (
    <>
      <button className="cv-link" onClick={search}>
        <Search />
        搜索项目内工单<kbd>⌘ K</kbd>
      </button>
      {link('workbench')}
      {link('desk')}
      <hr className="my-2 border-line" />
      {link('todo')}
      {link('list')}
      {link('queue')}
      <div className="cv-group cv-recent-heading">
        最近会话
        <button
          type="button"
          aria-label={pages.conversations}
          aria-current={page === 'conversations'}
          onClick={() => go('conversations')}
        >
          全部
        </button>
      </div>
      {children}
      <div className="cv-group">项目观察</div>
      {link('config')}
      {link('logs')}
      {link('usage')}
      {link('storage')}
    </>
  )
}
