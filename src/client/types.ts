export type RoleName = 'planner' | 'executor' | 'reviewer'
export type DriverKind = 'acp' | 'dsh' | 'pi' | 'codex' | 'claude' | 'inherit'
export type AgentMode = 'default' | 'plan' | 'accept-edits' | 'auto'
export type ThoughtLevel = string

export interface DiscoveredModelOption {
  id: string
  label: string
  group?: string
  description?: string
  reasoningLevels?: string[]
}

export interface DriverModelCatalog {
  driverId: string
  source: 'live' | 'cache' | 'config' | 'fallback'
  defaultModel?: string
  models: DiscoveredModelOption[]
  thoughtLevels?: Array<{ value: string; label: string }>
  error?: string
  fetchedAt: string
}

export type WishStatus =
  | 'draft'
  | 'grilling'
  | 'awaiting_decision'
  | 'contract_locked'
  | 'executing'
  | 'reviewing'
  | 'reworking'
  | 'delivered'
  | 'blocked'
  | 'cancelled'

export type TaskStatus = 'pending' | 'running' | 'passed' | 'failed' | 'blocked'

export interface RoleBinding {
  driver: DriverKind
  preset?: string
  model?: string
  thoughtLevel?: ThoughtLevel
  mode?: AgentMode
  permission?: 'allow' | 'reject'
}

export interface DriverProbeEntry {
  id: string
  driver: Exclude<DriverKind, 'inherit'>
  preset?: string
  label: string
  available: boolean
  binaryPath?: string
  hint: string
}

export interface PackSummary {
  id: string
  name: string
  description: string
}

export interface ConfigPreset {
  id: string
  label: string
  description: string
  roles: Record<RoleName, RoleBinding>
}

export interface ConfigPayload {
  configPath: string
  config: {
    version: 2
    roles: Record<RoleName, RoleBinding>
    maxReviewRounds: number
    maxConcurrency: number
    defaultPack: string
  }
  probe: {
    probedAt: string
    drivers: DriverProbeEntry[]
  }
  packs: PackSummary[]
  presets: ConfigPreset[]
}

export interface DecisionQuestion {
  id: string
  title: string
  question: string
  options: string[]
  recommended?: string
  answer?: string
}

export interface DecisionPackage {
  revision: number
  frontierState?: string
  summary: string
  investigationNotes: string
  derivedDecisions?: string[]
  questions: DecisionQuestion[]
  createdAt: string
  answeredAt?: string
}

export interface TaskNode {
  id: string
  title: string
  description: string
  dependsOn: string[]
  acceptanceCriteria: string[]
  status: TaskStatus
  outputSummary?: string
  artifacts?: string[]
  error?: string
}

export interface Contract {
  revision: number
  fingerprint: string
  goal: string
  scope: string[]
  nonGoals: string[]
  constraints: string[]
  acceptanceCriteria: string[]
  tasks: TaskNode[]
  lockedAt: string
}

export interface ReviewFinding {
  id: string
  severity: 'CRITICAL' | 'WARNING' | 'INFORMATIONAL'
  confidence?: number
  location?: string
  contractAnchor?: string
  summary: string
  evidence?: string
  impact?: string
  minimalClosure?: string
  nonGoal?: string
}

export interface ReviewVerdict {
  round: number
  reviewMode?: 'first-review' | 're-review'
  passed: boolean
  summary: string
  decisionBrief?: string
  breakerState?: string
  scopeAudit?: string
  baseline?: string
  reportPath?: string
  findings: string[]
  structuredFindings?: ReviewFinding[]
  reviewedAt: string
}

export interface WishSource {
  channel: 'dsh-chat' | 'panel' | 'feishu' | 'github' | 'api'
  ref?: string
}

export interface WishItem {
  id: string
  title: string
  prompt: string
  workspace: string
  packId: string
  source?: WishSource
  status: WishStatus
  blockedReason?: string
  activeRunId?: string
  decisionPackage?: DecisionPackage
  contract?: Contract
  reviewVerdicts: ReviewVerdict[]
  createdAt: string
  updatedAt: string
}

export interface WorkspaceGitHubInfo {
  owner: string
  repo: string
  repoKey: string
  remoteUrl: string
  ghAvailable: boolean
}

export interface WorkspaceInfo {
  path: string
  canonicalPath: string
  name: string
  isGitRepo: boolean
  branch?: string
  github?: WorkspaceGitHubInfo
}

export interface IssueDependencyRef {
  number: number
  title: string
  state: string
}

export interface GitHubIssueSummary {
  number: number
  title: string
  url: string
  state: 'OPEN' | 'CLOSED'
  body: string
  labels: string[]
  assignees: string[]
  milestone?: { number: number; title: string }
  commentsCount: number
  createdAt: string
  updatedAt: string
  blockedBy: IssueDependencyRef[]
  blocking: IssueDependencyRef[]
  linkedWish?: WishItem
}

export interface GitHubIssueComment {
  id: number
  author: string
  body: string
  createdAt: string
  url: string
}

export interface GitHubIssueDetail extends GitHubIssueSummary {
  comments: GitHubIssueComment[]
}

export interface WorkspacePayload {
  workspace: WorkspaceInfo
  githubIssues: GitHubIssueSummary[]
  githubError?: string
  localItems: WishItem[]
}

export interface GitHubIssueDetailPayload {
  issue: GitHubIssueDetail
  linkedWish?: WishItem
  events: WishEvent[]
  runs: StageRun[]
}

export interface StageRun {
  id: string
  wishId: string
  stage: 'grill' | 'execute' | 'review' | 'rework'
  role: RoleName
  driver: Exclude<DriverKind, 'inherit'>
  model?: string
  taskId?: string
  status: 'running' | 'completed' | 'failed' | 'cancelled'
  output?: string
  error?: string
  startedAt: string
  finishedAt?: string
}

export interface WishEvent {
  seq: number
  wishId: string
  type: string
  payload: Record<string, unknown>
  createdAt: string
}

export interface WishDetailData {
  wish: WishItem
  events: WishEvent[]
  runs: StageRun[]
}

export interface LiveLogEntry {
  id: number
  kind: 'status' | 'tool' | 'thought' | 'text'
  text: string
  ts: number
}

export interface DshWorkspaceOption {
  workspaceId: string
  title: string
  path: string
  isCurrent: boolean
}

export const STATUS_META: Record<
  WishStatus,
  { label: string; tone: 'business' | 'warn' | 'success' | 'error' | 'muted' | 'review' }
> = {
  draft: { label: '草稿', tone: 'muted' },
  grilling: { label: 'Planner 调研中', tone: 'business' },
  awaiting_decision: { label: '待你拍板', tone: 'warn' },
  contract_locked: { label: '契约已锁定', tone: 'business' },
  executing: { label: '无人执行中', tone: 'business' },
  reviewing: { label: 'Reviewer 审查中', tone: 'review' },
  reworking: { label: '自动返工中', tone: 'warn' },
  delivered: { label: '已交付', tone: 'success' },
  blocked: { label: '已阻塞', tone: 'error' },
  cancelled: { label: '已取消', tone: 'muted' },
}

export const TASK_STATUS_LABEL: Record<TaskStatus, string> = {
  pending: '待执行',
  running: '执行中',
  passed: '已通过',
  failed: '失败',
  blocked: '阻塞',
}

export function isWishRunning(status: WishStatus): boolean {
  return status === 'grilling' || status === 'executing' || status === 'reviewing' || status === 'reworking'
}

export function workspaceBasename(wsPath: string): string {
  const cleaned = wsPath.replace(/[\\/]+$/, '')
  const idx = Math.max(cleaned.lastIndexOf('/'), cleaned.lastIndexOf('\\'))
  return idx >= 0 ? cleaned.slice(idx + 1) : cleaned || wsPath
}

export function formatRelativeTime(iso: string): string {
  const diffSec = Math.max(0, Math.floor((Date.now() - Date.parse(iso)) / 1000))
  if (Number.isNaN(diffSec) || diffSec < 15) return '刚刚'
  if (diffSec < 60) return `${diffSec} 秒前`
  const min = Math.floor(diffSec / 60)
  if (min < 60) return `${min} 分钟前`
  const hr = Math.floor(min / 60)
  if (hr < 24) return `${hr} 小时前`
  return `${Math.floor(hr / 24)} 天前`
}

export function formatDuration(startedAt: string, finishedAt?: string): string {
  const start = Date.parse(startedAt)
  const end = finishedAt ? Date.parse(finishedAt) : Date.now()
  if (Number.isNaN(start) || Number.isNaN(end)) return ''
  const sec = Math.max(0, Math.floor((end - start) / 1000))
  if (sec < 60) return `${sec}s`
  const m = Math.floor(sec / 60)
  const s = sec % 60
  return `${m}m${s}s`
}
