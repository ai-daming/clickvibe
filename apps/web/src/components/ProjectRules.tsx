import { FileText, GitBranch, Layers, ShieldCheck, TriangleAlert } from 'lucide-react'
import type { ProjectStatusView } from '../api/types'

// ProjectRules is the read-only view of a project's configured identity and
// the delivery rules that actually apply to it (issue #834). It renders the
// already-verified project status fields only: it never invents a repository
// path, never treats a missing policy as automatic delivery, and never exposes
// a write switch. The workbench project configuration page imports this
// component directly; the ops merge queue and runtime cards reuse the same
// rule derivation so all entries tell the same story.

export type ApprovalMode = 'manual' | 'branch' | 'paths' | 'auto' | 'unknown'

const APPROVAL_MODES: readonly ApprovalMode[] = [
  'manual',
  'branch',
  'paths',
  'auto',
  'unknown',
]

export interface ProjectRuleSummary {
  mode: ApprovalMode
  /** True only when the complete rule payload was present and valid. */
  complete: boolean
  /** True when the legacy global manual switch confirms whole-change approval. */
  manualKnown: boolean
  repo?: string
  repoText: string
  ruleTitle: string
  approvalSummary: string
  scopeSummary: string
  protectedBranches: string[]
  protectedPaths: string[]
  branchesKnown: boolean
  pathsKnown: boolean
  branchText: string
  pathText: string
  issues: string[]
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

function readString(v: unknown): string | undefined {
  if (typeof v !== 'string') return undefined
  const s = v.trim()
  return s || undefined
}

// Go encodes a nil []string as JSON null; null means an empty list. Missing or
// malformed values are not silently treated as empty because an incomplete
// rule list must never be presented as an automatic-delivery decision.
function readList(v: unknown): string[] | null {
  if (v === null) return []
  if (!Array.isArray(v)) return null
  if (!v.every((item) => typeof item === 'string')) return null
  return v as string[]
}

export function describeProjectRules(project: ProjectStatusView): ProjectRuleSummary {
  const raw = project as unknown as Record<string, unknown>
  const repo = readString(raw.repo)
  const kind = typeof project.kind === 'string' ? project.kind : ''
  const issues: string[] = []

  const rawApproval = raw.approval
  const hasApproval = isRecord(rawApproval)
  let mode: ApprovalMode = 'unknown'
  let modeValid = false
  let error = false
  let protectedBranches: string[] = []
  let protectedPaths: string[] = []
  let branchesKnown = false
  let pathsKnown = false

  if (!hasApproval) {
    issues.push(
      rawApproval === undefined || rawApproval === null
        ? '交付规则资料未返回（读取范围：GET /api/status 项目规则），无法确认实际生效规则。'
        : '交付规则资料格式异常（读取范围：GET /api/status 项目规则），无法确认实际生效规则。',
    )
  } else {
    const a = rawApproval as Record<string, unknown>
    modeValid = typeof a.mode === 'string' && APPROVAL_MODES.includes(a.mode as ApprovalMode)
    if (modeValid) mode = a.mode as ApprovalMode
    else issues.push('交付规则模式缺失或无法识别（读取范围：项目交付规则），无法确认实际生效规则。')
    if (modeValid && mode === 'unknown') {
      issues.push('服务未确认实际生效规则（模式：unknown），不推断为自动合并。')
    }

    const branches = readList(a.protected_branches)
    if (branches === null) {
      issues.push('保护分支清单缺失或格式异常（读取范围：项目交付规则）。')
    } else {
      protectedBranches = branches
      branchesKnown = true
    }
    const paths = readList(a.protected_paths)
    if (paths === null) {
      issues.push('受保护路径清单缺失或格式异常（读取范围：项目交付规则）。')
    } else {
      protectedPaths = paths
      pathsKnown = true
    }

    if (a.error !== undefined && a.error !== null) {
      error = true
      const reason = readString(a.error)
      if (reason) issues.push(`规则读取异常（读取范围：项目交付规则）：${reason}`)
      else issues.push('规则读取异常信息缺失或格式异常（读取范围：项目交付规则）。')
    }
  }

  if (kind === 'github' && !repo) {
    issues.push('仓库标识未返回（读取范围：项目资料），未按项目名拼接远端路径。')
  }

  const complete =
    hasApproval && modeValid && mode !== 'unknown' && branchesKnown && pathsKnown && !error
  const manualKnown = project.manual === true || (hasApproval && mode === 'manual')
  const effective: ApprovalMode = complete ? mode : manualKnown ? 'manual' : 'unknown'

  let ruleTitle: string
  let approvalSummary: string
  let scopeSummary: string
  switch (effective) {
    case 'manual':
      ruleTitle = complete ? '全部人工：所有交付需人工审批' : '全部人工（规则资料不完整）'
      approvalSummary = complete
        ? '所有交付都需要人工审批。'
        : '已知项目启用全局人工审批；完整规则资料不完整，仍需按保护规则核对。'
      scopeSummary = complete
        ? '实际生效范围：整份业务改动（全局人工审批）。'
        : '实际生效范围：整份业务改动；其余保护规则未能完整确认。'
      break
    case 'branch':
      ruleTitle = '按保护规则：目标分支受保护'
      approvalSummary = `目标分支 ${project.base || '未知'} 受保护，所有交付都需要人工审批。`
      scopeSummary = `实际生效范围：整份业务改动（目标分支 ${project.base || '未知'} 命中保护分支）。`
      break
    case 'paths':
      ruleTitle = '按保护规则：受保护路径'
      approvalSummary = '仅当候选改动命中受保护路径时需要人工审批；未命中不触发人工门禁。'
      scopeSummary = '实际生效范围：仅受保护路径上的改动；批准只覆盖已核对的保护变更。'
      break
    case 'auto':
      ruleTitle = '自动交付：当前无需人工审批'
      approvalSummary =
        '当前目标分支未命中保护分支，且未配置受保护路径；无需人工审批，但仍受独立评审、托管检查与合入条件约束。'
      scopeSummary = '实际生效范围：未设置触发人工审批的项目规则；自动交付不等于跳过检查。'
      break
    default:
      ruleTitle = manualKnown ? '全部人工（规则资料不完整）' : '规则未完整确认'
      approvalSummary =
        '规则资料不完整，无法确认是否需要人工审批，不推断为自动合并。'
      scopeSummary = '实际生效范围未知；请以服务返回的完整项目规则为准，并在交付前重新核对。'
  }

  const repoText = repo
    ? repo
    : kind === 'local'
      ? '本地仓库（无远端标识）'
      : kind === 'github'
        ? '未返回仓库标识'
        : '未返回仓库标识'

  const listText = (items: string[], known: boolean) => {
    if (!known) return '未知（规则资料缺失或异常）'
    if (items.length) return items.join('、')
    return complete ? '未设置' : '未返回有效条目（规则资料不完整）'
  }

  return {
    mode: effective,
    complete,
    manualKnown,
    repo,
    repoText,
    ruleTitle,
    approvalSummary,
    scopeSummary,
    protectedBranches,
    protectedPaths,
    branchesKnown,
    pathsKnown,
    branchText: listText(protectedBranches, branchesKnown),
    pathText: listText(protectedPaths, pathsKnown),
    issues,
  }
}

export default function ProjectRules({
  project,
  hideIdentity = false,
}: {
  project: ProjectStatusView
  /** Caller already shows project, repo and target branch (runtime card / queue header). */
  hideIdentity?: boolean
}) {
  const rules = describeProjectRules(project)
  const issues = rules.issues
  const rows: [string, string][] = []
  if (!hideIdentity) {
    rows.push(['项目', project.name || '未知'])
    rows.push(['仓库', rules.repoText])
    rows.push(['目标分支', project.base || '未知'])
  }
  rows.push(['实施说明', project.require_spec === true ? '需要提供' : project.require_spec === false ? '无需提供' : '未确认'])

  return (
    <section
      aria-label={`项目规则：${project.name || '未知'}`}
      data-testid="project-rules"
      className="space-y-3 text-xs"
    >
      <div className="rounded-lg border border-line bg-surface px-3 py-3">
        <div className="flex flex-wrap items-center gap-1.5 text-sm font-medium">
          <ShieldCheck size={15} aria-hidden="true" className="text-accent" />
          <span>生效规则</span>
          <span data-testid="project-rules-mode" className="break-words">
            {rules.ruleTitle}
          </span>
        </div>
        <p data-testid="project-rules-approval" className="mt-1.5 break-words leading-5 text-ink">
          {rules.approvalSummary}
        </p>
        <p data-testid="project-rules-scope" className="mt-1 break-words leading-5 text-inkMuted">
          {rules.scopeSummary}
        </p>
      </div>
      <dl className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        {rows.map(([label, value]) => (
          <div key={label} className="min-w-0">
            <dt className="text-inkMuted">{label}</dt>
            <dd className="mt-1 break-all font-medium">{value}</dd>
          </div>
        ))}
        <div className="min-w-0">
          <dt className="flex items-center gap-1.5 text-inkMuted">
            <GitBranch size={13} aria-hidden="true" /> 保护分支
          </dt>
          <dd data-testid="project-rules-branches" className="mt-1 break-all font-medium">
            {rules.branchText}
          </dd>
        </div>
        <div className="min-w-0">
          <dt className="flex items-center gap-1.5 text-inkMuted">
            <FileText size={13} aria-hidden="true" /> 受保护路径
          </dt>
          <dd data-testid="project-rules-paths" className="mt-1 break-all font-medium">
            {rules.pathText}
          </dd>
        </div>
      </dl>
      <p data-testid="project-rules-note" className="flex items-start gap-1.5 break-words text-inkMuted">
        <Layers size={13} aria-hidden="true" className="mt-0.5 shrink-0" />
        <span>
          项目规则只决定是否需要人工审批；单个候选的审批原因按当前变更与规则匹配后单独展示。任何交付都仍需独立评审、托管检查与合入条件约束。
        </span>
      </p>
      <p className="text-inkMuted">
        项目检查可关联本次计划与测试结果。{' '}
        <a
          href="https://github.com/ai-daming/clickvibe/blob/dev/docs/project-check-evidence.md"
          className="text-accent underline underline-offset-2"
          target="_blank"
          rel="noreferrer"
        >
          测试证据接入指南
        </a>
      </p>
      {issues.length > 0 && (
        <div
          data-testid="project-rules-warning"
          role="status"
          className="flex items-start gap-2 rounded-lg bg-danger/10 px-3 py-2 text-danger"
        >
          <TriangleAlert size={15} aria-hidden="true" className="mt-0.5 shrink-0" />
          <div className="min-w-0 space-y-1">
            <div className="font-medium">
              {rules.complete ? '项目资料读取不完整' : '规则资料不完整，不推断为自动合并'}
            </div>
            {issues.map((issue) => (
              <p key={issue} className="break-words leading-5">
                {issue}
              </p>
            ))}
          </div>
        </div>
      )}
    </section>
  )
}
