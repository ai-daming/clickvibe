import type { ProjectStatusView } from '../api/types'

// Shared, read-only project identity for every workbench entry (#834).
// Only values the server actually returned are shown: a missing remote
// repository name is never reconstructed from the project name or a local
// path. `returned` keeps the last successful /api/status project names so a
// partial response can keep the previously known identity while still
// telling the person which read range lacked the current project.
export interface ProjectReadState {
  loading: boolean
  loaded: boolean
  error: string
  returned: string[]
}

export const INITIAL_PROJECT_READ: ProjectReadState = {
  loading: true,
  loaded: false,
  error: '',
  returned: [],
}

function text(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

export function projectName(project: string, info?: ProjectStatusView): string {
  return text(info?.name) || text(project) || '选择项目'
}

export function projectRepoLabel(info?: ProjectStatusView): string {
  const repo = text(info?.repo)
  if (repo) return repo
  if (info && info.kind === 'local') return '本地仓库'
  return ''
}

export function projectBaseLabel(info?: ProjectStatusView): string {
  return text(info?.base)
}

export interface ProjectIdentityValues {
  name: string
  repo: string
  branch: string
}

export function projectIdentityValues(
  project: string,
  info?: ProjectStatusView,
  read?: ProjectReadState,
): ProjectIdentityValues {
  const name = projectName(project, info)
  if (info) {
    return {
      name,
      repo: projectRepoLabel(info) || '未上报',
      branch: projectBaseLabel(info) || '未上报',
    }
  }
  const state = !read
    ? '未读取'
    : read.loading
      ? '读取中…'
      : read.error
        ? '读取失败'
        : read.loaded
          ? '未返回'
          : '未读取'
  return { name, repo: state, branch: state }
}

export function ProjectIdentity({
  project,
  info,
  read,
  variant = 'inline',
  testId,
}: {
  project: string
  info?: ProjectStatusView
  read?: ProjectReadState
  variant?: 'inline' | 'stacked' | 'start'
  testId?: string
}) {
  const values = projectIdentityValues(project, info, read)
  const start = variant === 'start'
  if (variant === 'stacked') {
    return (
      <span data-testid={testId} className="block min-w-0">
        <strong className="block truncate">{values.name}</strong>
        <span className="block truncate text-xs text-inkMuted" title={`仓库：${values.repo}`}>
          仓库 · {values.repo}
        </span>
        <span className="block truncate text-xs text-inkMuted" title={`目标分支：${values.branch}`}>
          分支 · {values.branch}
        </span>
      </span>
    )
  }
  return (
    <div
      data-testid={testId}
      className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-inkMuted"
    >
      <span className={start ? 'sr-only' : 'min-w-0'}>
        项目 <b className="break-all font-medium text-ink">{values.name}</b>
      </span>
      <span className="min-w-0 break-all">仓库 {values.repo}</span>
      <span className="min-w-0 break-all">目标分支 {values.branch}</span>
    </div>
  )
}

// Each notice names the read range and the concrete reason. Identity notices
// are enough for the new-requirement entry; the config page also reports
// missing or incomplete delivery rules. Nothing here infers a rule.
export function projectReadNotices(
  project: string,
  info: ProjectStatusView | undefined,
  read: ProjectReadState | undefined,
  scope: 'identity' | 'config',
): string[] {
  if (!read) return []
  const name = projectName(project, info)
  const notices: string[] = []
  if (read.error) {
    notices.push(
      info
        ? `读取项目资料失败（读取范围：/api/status · 项目 ${name}）：${read.error}。已保留上次已知的项目、仓库与目标分支；上次返回的交付规则不再作为当前规则显示，实际生效规则需重新读取核实。`
        : `读取项目资料失败（读取范围：/api/status · 项目 ${name}）：${read.error}。已保留已知项目“${name}”，仓库、目标分支与交付规则暂不可见。`,
    )
    return notices
  }
  if (read.loaded && !read.returned.includes(project)) {
    notices.push(
      info
        ? `本次项目资料未返回“${name}”（读取范围：/api/status 项目列表）。已保留上次已知的项目、仓库与目标分支；上次返回的交付规则不再作为当前规则显示，实际生效规则需重新读取核实。`
        : `项目资料未返回“${name}”（读取范围：/api/status 项目列表）。已保留已知项目“${name}”，仓库、目标分支与交付规则暂不可见。`,
    )
  }
  if (!info) return notices
  if (!projectBaseLabel(info)) {
    notices.push(`目标分支未返回（读取范围：/api/status · 项目 ${name} 的目标分支）；不推测目标分支。`)
  }
  if (!projectRepoLabel(info) && info.kind !== 'local') {
    notices.push(`仓库名未返回（读取范围：/api/status · 项目 ${name} 的仓库）；不根据项目名拼接远端路径。`)
  }
  if (scope === 'config') {
    if (!info.approval) {
      notices.push(
        `交付规则资料未返回（读取范围：/api/status · 项目 ${name} 的交付规则）；实际生效规则未知，不推断自动合并。`,
      )
    } else if (typeof info.approval.error === 'string' && info.approval.error.trim()) {
      notices.push(
        `交付规则资料不完整（读取范围：/api/status · 项目 ${name} 的交付规则）：${info.approval.error.trim()}；仅显示已返回内容，不推断未返回规则。`,
      )
    }
  }
  return notices
}
