import { useEffect, useState } from 'react'
import {
  ChartNoAxesColumn,
  ChevronsUpDown,
  GitMerge,
  Inbox,
  Layers,
  List,
  Search,
  SquarePen,
  SquareTerminal,
  HardDrive,
} from 'lucide-react'
import { apiGet } from '../api/client'
import type { Item, ProjectsResponse, ProjectStatusView } from '../api/types'
import { needsUserTurn } from '../lib/derive'
import { lastProjectKey, loadLastProject } from './StartPage'
import type { FocusIssue } from './ops/contracts'

export const pages = {
  desk: '新建需求',
  todo: '待我处理',
  list: '工单列表',
  queue: '合并队列',
  logs: '执行日志',
  usage: '模型用量',
  storage: '存储占用',
}
export type ProjectPage = keyof typeof pages

export function useProjectScope(focus?: FocusIssue | null) {
  const [directory, setDirectory] = useState<ProjectsResponse>()
  const [info, setInfo] = useState<ProjectStatusView[]>([])
  const [selection, setSelection] = useState(loadLastProject)
  const [error, setError] = useState('')
  const [attempt, retry] = useState(0)
  useEffect(() => {
    let current = true
    setError('')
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
    // Status enriches the project label. It never determines the target of a write.
    apiGet<{ projects: ProjectStatusView[] }>('/api/status')
      .then((data) => {
        if (current && Array.isArray(data.projects)) setInfo(data.projects)
      })
      .catch(() => {
        if (current) setInfo([])
      })
    return () => {
      current = false
    }
  }, [attempt])
  const projects = directory?.projects ?? []
  const requested = focus?.project ?? selection
  const missing = requested && projects.length && !projects.includes(requested)
  const project = missing ? '' : requested || projects[0] || ''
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
        <strong className="block truncate">{scope.project || '选择项目'}</strong>
        {scope.info?.base && (
          <span className="block truncate text-xs text-inkMuted">分支 · {scope.info.base}</span>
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

export function pending(item: Item) {
  return needsUserTurn(item) || !!item.proposal
}

interface Props {
  page: ProjectPage
  activeSession: boolean
  count: number
  go: (page: ProjectPage) => void
  search: () => void
  children: React.ReactNode
}

export function ProjectNav({ page, activeSession, count, go, search, children }: Props) {
  const icons = {
    desk: SquarePen,
    todo: Inbox,
    list: List,
    queue: GitMerge,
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
      {link('desk')}
      <hr className="my-2 border-line" />
      {link('todo')}
      {link('list')}
      {link('queue')}
      <div className="cv-group">最近会话</div>
      {children}
      <div className="cv-group">项目观察</div>
      {link('logs')}
      {link('usage')}
      {link('storage')}
    </>
  )
}
