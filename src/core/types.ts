export type RoleName = 'planner' | 'executor' | 'reviewer'

export type DriverKind = 'acp' | 'dsh' | 'pi' | 'codex' | 'claude' | 'inherit'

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

export type StageName = 'grill' | 'execute' | 'review' | 'rework'

export type FrontierState = 'continue' | 'investigate' | 'boundary_decision' | 'complete'

export type FindingSeverity = 'CRITICAL' | 'WARNING' | 'INFORMATIONAL'

export type BreakerState = 'NORMAL' | 'DESIGN_TRIPPED' | 'EVIDENCE_TRIPPED' | 'RELEASED'

export type ScopeAuditState = 'NOT_REQUIRED' | 'INCOMPLETE' | 'COMPLETE'

export interface WishSource {
  channel: 'dsh-chat' | 'panel' | 'feishu' | 'github' | 'api'
  ref?: string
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
  frontierState?: FrontierState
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
  severity: FindingSeverity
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
  breakerState?: BreakerState
  scopeAudit?: ScopeAuditState
  baseline?: string
  reportPath?: string
  findings: string[]
  structuredFindings?: ReviewFinding[]
  reviewedAt: string
}

export interface Wish {
  id: string
  title: string
  prompt: string
  workspace: string
  packId: string
  source: WishSource
  status: WishStatus
  decisionPackage?: DecisionPackage
  contract?: Contract
  reviewVerdicts: ReviewVerdict[]
  plannerSessionId?: string
  activeRunId?: string
  blockedReason?: string
  createdAt: string
  updatedAt: string
}

export interface StageRun {
  id: string
  wishId: string
  stage: StageName
  role: RoleName
  driver: Exclude<DriverKind, 'inherit'>
  model?: string
  taskId?: string
  remoteSessionId?: string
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

export type NextAction =
  | { kind: 'grill'; reason: string }
  | { kind: 'wait_human_decision'; reason: string }
  | { kind: 'lock_contract'; reason: string }
  | { kind: 'execute'; taskIds: string[]; reason: string }
  | { kind: 'review'; round: number; reason: string }
  | { kind: 'rework'; round: number; reason: string }
  | { kind: 'none'; reason: string }
