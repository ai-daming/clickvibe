import { createLockedContract } from '../core/contract.ts'
import type {
  BreakerState,
  Contract,
  DecisionPackage,
  DecisionQuestion,
  FindingSeverity,
  FrontierState,
  ReviewFinding,
  ReviewVerdict,
  ScopeAuditState,
  TaskNode,
} from '../core/types.ts'

export function deriveWishTitle(title: string | undefined, prompt: string): string {
  const rawTitle = (title ?? '').trim()
  if (rawTitle) return rawTitle
  const firstLine = prompt
    .trim()
    .split(/\r?\n/, 1)[0]
    .replace(/^#+\s*/, '')
    .trim()
  return firstLine.slice(0, 48) || '未命名许愿'
}

export function buildDecisionPackageFromJson(parsed: Record<string, unknown>, revision: number): DecisionPackage {
  const rawQuestions = Array.isArray(parsed.questions) ? parsed.questions : []
  const questions: DecisionQuestion[] = rawQuestions.map((item, idx) => {
    const q = (item ?? {}) as Record<string, unknown>
    return {
      id: typeof q.id === 'string' && q.id ? q.id : `q${idx + 1}`,
      title: String(q.title ?? `Decision ${idx + 1}`),
      question: String(q.question ?? ''),
      options: Array.isArray(q.options) ? q.options.map(String) : [],
      recommended: typeof q.recommended === 'string' ? q.recommended : undefined,
    }
  })
  const rawFrontier = parsed.frontierState
  const frontierState: FrontierState | undefined =
    rawFrontier === 'continue' ||
    rawFrontier === 'investigate' ||
    rawFrontier === 'boundary_decision' ||
    rawFrontier === 'complete'
      ? rawFrontier
      : undefined
  return {
    revision,
    frontierState,
    summary: String(parsed.summary ?? ''),
    investigationNotes: String(parsed.investigationNotes ?? ''),
    derivedDecisions: Array.isArray(parsed.derivedDecisions) ? parsed.derivedDecisions.map(String) : undefined,
    questions,
    createdAt: new Date().toISOString(),
  }
}

export function buildReviewVerdictFromJson(parsed: Record<string, unknown>, round: number): ReviewVerdict {
  const structuredFindings: ReviewFinding[] | undefined = Array.isArray(parsed.structuredFindings)
    ? parsed.structuredFindings.map((item, idx) => {
        const f = (item ?? {}) as Record<string, unknown>
        const rawSev = String(f.severity ?? 'WARNING').toUpperCase()
        const severity: FindingSeverity =
          rawSev === 'CRITICAL' || rawSev === 'WARNING' || rawSev === 'INFORMATIONAL' ? rawSev : 'WARNING'
        return {
          id: typeof f.id === 'string' && f.id ? f.id : `f${idx + 1}`,
          severity,
          confidence: typeof f.confidence === 'number' ? f.confidence : undefined,
          location: typeof f.location === 'string' ? f.location : undefined,
          contractAnchor: typeof f.contractAnchor === 'string' ? f.contractAnchor : undefined,
          summary: String(f.summary ?? ''),
          evidence: typeof f.evidence === 'string' ? f.evidence : undefined,
          impact: typeof f.impact === 'string' ? f.impact : undefined,
          minimalClosure: typeof f.minimalClosure === 'string' ? f.minimalClosure : undefined,
          nonGoal: typeof f.nonGoal === 'string' ? f.nonGoal : undefined,
        }
      })
    : undefined

  const rawBreaker = parsed.breakerState
  const breakerState: BreakerState | undefined =
    rawBreaker === 'NORMAL' ||
    rawBreaker === 'DESIGN_TRIPPED' ||
    rawBreaker === 'EVIDENCE_TRIPPED' ||
    rawBreaker === 'RELEASED'
      ? rawBreaker
      : undefined

  const rawAudit = parsed.scopeAudit
  const scopeAudit: ScopeAuditState | undefined =
    rawAudit === 'NOT_REQUIRED' || rawAudit === 'INCOMPLETE' || rawAudit === 'COMPLETE' ? rawAudit : undefined

  const hasCritical = structuredFindings?.some((f) => f.severity === 'CRITICAL') ?? false
  const breakerBlocking = breakerState === 'DESIGN_TRIPPED' || breakerState === 'EVIDENCE_TRIPPED'
  // Strict LGTM gate: never allow passed=true if a CRITICAL finding or active circuit breaker exists.
  const passed = Boolean(parsed.passed) && !hasCritical && !breakerBlocking

  const plainFindings = Array.isArray(parsed.findings) ? parsed.findings.map(String) : []
  const findings =
    plainFindings.length > 0 ? plainFindings : (structuredFindings ?? []).map((f) => `[${f.severity}] ${f.summary}`)

  return {
    round,
    reviewMode:
      parsed.reviewMode === 'first-review' || parsed.reviewMode === 're-review'
        ? parsed.reviewMode
        : round > 1
          ? 're-review'
          : 'first-review',
    passed,
    summary: String(parsed.summary ?? ''),
    decisionBrief: typeof parsed.decisionBrief === 'string' ? parsed.decisionBrief : undefined,
    breakerState,
    scopeAudit,
    baseline: typeof parsed.baseline === 'string' ? parsed.baseline : undefined,
    reportPath: typeof parsed.reportPath === 'string' ? parsed.reportPath : undefined,
    findings,
    structuredFindings,
    reviewedAt: new Date().toISOString(),
  }
}

export function buildContractFromJson(raw: Record<string, unknown>, revision: number): Contract {
  const rawTasks = Array.isArray(raw.tasks) ? raw.tasks : []
  const tasks: TaskNode[] = rawTasks.map((item, idx) => {
    const t = (item ?? {}) as Record<string, unknown>
    return {
      id: typeof t.id === 'string' && t.id ? t.id : `t${idx + 1}`,
      title: String(t.title ?? `Task ${idx + 1}`),
      description: String(t.description ?? ''),
      dependsOn: Array.isArray(t.dependsOn) ? t.dependsOn.map(String) : [],
      acceptanceCriteria: Array.isArray(t.acceptanceCriteria) ? t.acceptanceCriteria.map(String) : [],
      status: 'pending',
    }
  })
  if (tasks.length === 0) {
    throw new Error('Contract must include at least one task')
  }
  return createLockedContract({
    revision,
    goal: String(raw.goal ?? ''),
    scope: Array.isArray(raw.scope) ? raw.scope.map(String) : [],
    nonGoals: Array.isArray(raw.nonGoals) ? raw.nonGoals.map(String) : [],
    constraints: Array.isArray(raw.constraints) ? raw.constraints.map(String) : [],
    acceptanceCriteria: Array.isArray(raw.acceptanceCriteria) ? raw.acceptanceCriteria.map(String) : [],
    tasks,
  })
}
