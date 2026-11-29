import { createHash } from 'node:crypto'
import type { Contract, DecisionPackage, NextAction, TaskNode, Wish } from './types.ts'

export function computeContractFingerprint(input: Omit<Contract, 'fingerprint' | 'lockedAt'>): string {
  const canonical = JSON.stringify({
    revision: input.revision,
    goal: input.goal,
    scope: input.scope,
    nonGoals: input.nonGoals,
    constraints: input.constraints,
    acceptanceCriteria: input.acceptanceCriteria,
    tasks: input.tasks.map((task) => ({
      id: task.id,
      title: task.title,
      description: task.description,
      dependsOn: [...task.dependsOn].sort(),
      acceptanceCriteria: task.acceptanceCriteria,
    })),
  })
  return createHash('sha256').update(canonical).digest('hex').slice(0, 16)
}

export function createLockedContract(
  input: Omit<Contract, 'fingerprint' | 'lockedAt'>,
  now: string = new Date().toISOString(),
): Contract {
  return {
    ...input,
    fingerprint: computeContractFingerprint(input),
    lockedAt: now,
  }
}

export function isDecisionPackageAnswered(pkg: DecisionPackage | undefined): boolean {
  if (!pkg) return false
  return pkg.questions.every((q) => typeof q.answer === 'string' && q.answer.trim().length > 0)
}

export function findReadyTasks(tasks: readonly TaskNode[]): TaskNode[] {
  const passedIds = new Set(tasks.filter((t) => t.status === 'passed').map((t) => t.id))
  return tasks.filter((task) => task.status === 'pending' && task.dependsOn.every((dep) => passedIds.has(dep)))
}

export function allTasksPassed(tasks: readonly TaskNode[]): boolean {
  return tasks.length > 0 && tasks.every((t) => t.status === 'passed')
}

export function deriveNextAction(wish: Wish, maxReviewRounds = 3): NextAction {
  if (wish.status === 'delivered' || wish.status === 'cancelled' || wish.status === 'blocked') {
    return { kind: 'none', reason: `Wish is terminal/paused (${wish.status})` }
  }
  if (wish.activeRunId) {
    return { kind: 'none', reason: `Run ${wish.activeRunId} is already active` }
  }
  if (!wish.contract) {
    if (!wish.decisionPackage) {
      return { kind: 'grill', reason: 'Needs initial investigation and clarification' }
    }
    if (!isDecisionPackageAnswered(wish.decisionPackage)) {
      return { kind: 'wait_human_decision', reason: 'Waiting for human answers on decision package' }
    }
    return { kind: 'lock_contract', reason: 'All decision questions answered; ready to compile contract' }
  }
  if (!allTasksPassed(wish.contract.tasks)) {
    const ready = findReadyTasks(wish.contract.tasks)
    if (ready.length > 0) {
      return {
        kind: 'execute',
        taskIds: ready.map((t) => t.id),
        reason: `${ready.length} task(s) ready in DAG`,
      }
    }
    return { kind: 'none', reason: 'No executable tasks remaining (blocked or failed)' }
  }
  const latestReview = wish.reviewVerdicts[wish.reviewVerdicts.length - 1]
  if (!latestReview) {
    return { kind: 'review', round: 1, reason: 'All tasks completed; ready for initial review' }
  }
  if (latestReview.passed) {
    return { kind: 'none', reason: 'Review passed' }
  }
  if (latestReview.round >= maxReviewRounds) {
    return { kind: 'none', reason: `Reached max review rounds (${maxReviewRounds})` }
  }
  if (wish.status === 'reworking') {
    return { kind: 'review', round: latestReview.round + 1, reason: 'Rework finished; ready for re-review' }
  }
  return { kind: 'rework', round: latestReview.round, reason: 'Review found issues requiring rework' }
}
