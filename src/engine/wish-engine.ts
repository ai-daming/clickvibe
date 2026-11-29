import { randomUUID } from 'node:crypto'
import type { ClickVibeConfig } from '../config/schema.ts'
import { deriveNextAction, findReadyTasks, isDecisionPackageAnswered } from '../core/contract.ts'
import type {
  DecisionPackage,
  NextAction,
  ReviewVerdict,
  RoleName,
  StageName,
  StageRun,
  TaskNode,
  Wish,
  WishEvent,
  WishSource,
} from '../core/types.ts'
import type { RoleRouter } from '../drivers/router.ts'
import type { DriverStreamEvent } from '../drivers/types.ts'
import { extractJsonObject } from '../packs/general-dag/index.ts'
import type { WorkflowPack } from '../packs/types.ts'
import type { WishStore } from '../store/sqlite-store.ts'
import {
  buildContractFromJson,
  buildDecisionPackageFromJson,
  buildReviewVerdictFromJson,
  deriveWishTitle,
} from './parsers.ts'
import { WishRunGuard } from './run-guard.ts'

export interface CreateWishInput {
  title: string
  prompt: string
  workspace: string
  packId?: string
  source?: WishSource
}

export interface EngineStreamNotice {
  wishId: string
  runId?: string
  event: WishEvent | DriverStreamEvent
}

export class WishEngine {
  private readonly packs = new Map<string, WorkflowPack>()
  private readonly listeners = new Set<(notice: EngineStreamNotice) => void>()
  private readonly runGuard = new WishRunGuard()
  private readonly store: WishStore
  private readonly router: RoleRouter
  private readonly getConfig: () => ClickVibeConfig

  constructor(store: WishStore, router: RoleRouter, getConfig: () => ClickVibeConfig, packs: WorkflowPack[]) {
    this.store = store
    this.router = router
    this.getConfig = getConfig
    for (const pack of packs) {
      this.packs.set(pack.id, pack)
    }
  }

  subscribe(listener: (notice: EngineStreamNotice) => void): () => void {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  private emit(notice: EngineStreamNotice): void {
    for (const listener of this.listeners) {
      try {
        listener(notice)
      } catch {
        // isolate subscriber errors
      }
    }
  }

  private emitEvent(wishId: string, type: string, payload: Record<string, unknown>): WishEvent {
    const event = this.store.appendEvent(wishId, type, payload)
    this.emit({ wishId, event })
    return event
  }

  createWish(input: CreateWishInput): Wish {
    const now = new Date().toISOString()
    const packId = input.packId ?? this.getConfig().defaultPack
    if (!this.packs.has(packId)) {
      throw new Error(`Unknown workflow pack: ${packId}`)
    }
    const trimmedPrompt = input.prompt.trim()
    const wish: Wish = {
      id: `wish-${randomUUID().slice(0, 8)}`,
      title: deriveWishTitle(input.title, trimmedPrompt),
      prompt: trimmedPrompt,
      workspace: input.workspace,
      packId,
      source: input.source ?? { channel: 'api' },
      status: 'draft',
      reviewVerdicts: [],
      createdAt: now,
      updatedAt: now,
    }
    this.store.createWish(wish)
    this.emitEvent(wish.id, 'wish.created', { title: wish.title, packId: wish.packId })
    return wish
  }

  getWish(id: string): Wish | undefined {
    return this.store.getWish(id)
  }

  listWishes(): Wish[] {
    return this.store.listWishes()
  }

  listEvents(wishId: string, afterSeq = 0): WishEvent[] {
    return this.store.listEvents(wishId, afterSeq)
  }

  listRuns(wishId: string): StageRun[] {
    return this.store.listRuns(wishId)
  }

  listPacks(): Array<{ id: string; name: string; description: string }> {
    return [...this.packs.values()].map((p) => ({ id: p.id, name: p.name, description: p.description }))
  }

  nextAction(id: string): NextAction {
    const wish = this.requireWish(id)
    return deriveNextAction(wish, this.getConfig().maxReviewRounds)
  }

  cancelWish(id: string): Wish {
    const wish = this.requireWish(id)
    this.runGuard.abort(id)
    const cancelled = this.patchWish(wish, { status: 'cancelled', activeRunId: undefined, blockedReason: undefined })
    this.emitEvent(cancelled.id, 'wish.cancelled', {})
    return cancelled
  }

  deleteWish(id: string): boolean {
    this.runGuard.abort(id)
    const deleted = this.store.deleteWish(id)
    if (deleted) {
      this.emit({
        wishId: id,
        event: { seq: 0, wishId: id, type: 'wish.deleted', payload: {}, createdAt: new Date().toISOString() },
      })
    }
    return deleted
  }

  async retryWish(id: string, signal?: AbortSignal): Promise<Wish> {
    let wish = this.requireWish(id)
    if (this.runGuard.isActive(id)) {
      throw new Error(`Wish ${id} already has an active run`)
    }
    if (!wish.contract) {
      if (wish.decisionPackage && isDecisionPackageAnswered(wish.decisionPackage)) {
        return this.answerDecisions(id, {}, signal)
      }
      return this.grillWish(id, signal)
    }
    const resetTasks = wish.contract.tasks.map((task) =>
      task.status === 'passed' ? task : { ...task, status: 'pending' as const, error: undefined },
    )
    wish = this.patchWish(wish, {
      status: 'contract_locked',
      blockedReason: undefined,
      activeRunId: undefined,
      contract: { ...wish.contract, tasks: resetTasks },
    })
    return this.runAutonomous(wish.id, signal)
  }

  async grillWish(id: string, signal?: AbortSignal): Promise<Wish> {
    return this.runGuard.run(id, signal, async (runSignal) => {
      let wish = this.requireWish(id)
      const pack = this.requirePack(wish.packId)

      wish = this.patchWish(wish, { status: 'grilling', blockedReason: undefined })
      const result = await this.executeStage(wish, 'grill', 'planner', pack.buildGrillPrompt(wish), {
        resumeSessionId: wish.plannerSessionId,
        signal: runSignal,
      })

      wish = this.requireWish(id)
      if (wish.status === 'cancelled') return wish
      if (result.remoteSessionId) {
        wish = this.patchWish(wish, { plannerSessionId: result.remoteSessionId })
      }
      if (result.stopReason !== 'completed') {
        return result.stopReason === 'cancelled'
          ? wish
          : this.blockWish(wish, result.error ?? 'Planner failed during grill')
      }

      try {
        const parsed = extractJsonObject(result.text)
        if (parsed.status === 'ready' && parsed.contract && typeof parsed.contract === 'object') {
          return this.lockContract(wish, parsed.contract as Record<string, unknown>, 1)
        }
        const pkg = buildDecisionPackageFromJson(parsed, (wish.decisionPackage?.revision ?? 0) + 1)
        const waiting = this.patchWish(wish, { decisionPackage: pkg, status: 'awaiting_decision' })
        this.emitEvent(waiting.id, 'decision_package.created', {
          revision: pkg.revision,
          questionCount: pkg.questions.length,
        })
        return waiting
      } catch (error) {
        return this.blockWish(
          wish,
          `Invalid planner grill output: ${error instanceof Error ? error.message : String(error)}`,
        )
      }
    })
  }

  async answerDecisions(id: string, answers: Record<string, string>, signal?: AbortSignal): Promise<Wish> {
    let wish = this.requireWish(id)
    if (!wish.decisionPackage) {
      throw new Error(`Wish ${id} has no decision package to answer`)
    }
    const now = new Date().toISOString()
    const updatedQuestions = wish.decisionPackage.questions.map((q) => ({
      ...q,
      answer: answers[q.id] !== undefined ? answers[q.id] : q.answer,
    }))
    const updatedPkg: DecisionPackage = {
      ...wish.decisionPackage,
      questions: updatedQuestions,
      answeredAt: now,
    }
    wish = this.patchWish(wish, { decisionPackage: updatedPkg })
    this.emitEvent(wish.id, 'decision_package.answered', { answers })

    if (!isDecisionPackageAnswered(updatedPkg)) {
      return wish
    }

    const pack = this.requirePack(wish.packId)
    return this.runGuard.run(id, signal, async (runSignal) => {
      wish = this.patchWish(this.requireWish(id), { status: 'grilling', blockedReason: undefined })
      const result = await this.executeStage(wish, 'grill', 'planner', pack.buildContractPrompt(wish), {
        resumeSessionId: wish.plannerSessionId,
        signal: runSignal,
      })

      wish = this.requireWish(id)
      if (wish.status === 'cancelled') return wish
      if (result.remoteSessionId) {
        wish = this.patchWish(wish, { plannerSessionId: result.remoteSessionId })
      }
      if (result.stopReason !== 'completed') {
        return result.stopReason === 'cancelled'
          ? wish
          : this.blockWish(wish, result.error ?? 'Planner failed while compiling contract')
      }

      try {
        const parsed = extractJsonObject(result.text)
        const payload =
          parsed.contract && typeof parsed.contract === 'object' ? (parsed.contract as Record<string, unknown>) : parsed
        return this.lockContract(wish, payload, (wish.contract?.revision ?? 0) + 1)
      } catch (error) {
        return this.blockWish(wish, `Invalid contract JSON: ${error instanceof Error ? error.message : String(error)}`)
      }
    })
  }

  async runAutonomous(id: string, signal?: AbortSignal): Promise<Wish> {
    return this.runGuard.run(id, signal, async (runSignal) => {
      let wish = this.requireWish(id)
      if (!wish.contract) {
        throw new Error(`Wish ${id} has no locked contract; complete grill/decision first`)
      }
      const pack = this.requirePack(wish.packId)
      const maxRounds = this.getConfig().maxReviewRounds

      wish = this.patchWish(wish, { status: 'executing', blockedReason: undefined })

      while (!runSignal.aborted) {
        const current = this.requireWish(id)
        if (current.status === 'cancelled') return current
        const ready = findReadyTasks(current.contract?.tasks ?? [])
        if (ready.length === 0) break

        for (const task of ready) {
          if (runSignal.aborted) return this.requireWish(id)
          const updatedTask = await this.runSingleTask(this.requireWish(id), pack, task, runSignal)
          const after = this.requireWish(id)
          if (after.status === 'cancelled') return after
          if (updatedTask.status !== 'passed') {
            return this.blockWish(after, updatedTask.error ?? `Task ${task.id} did not pass`)
          }
        }
      }

      for (let round = 1; round <= maxRounds; round += 1) {
        if (runSignal.aborted) return this.requireWish(id)
        wish = this.patchWish(this.requireWish(id), { status: 'reviewing' })
        const reviewRes = await this.executeStage(wish, 'review', 'reviewer', pack.buildReviewPrompt(wish, round), {
          signal: runSignal,
        })
        wish = this.requireWish(id)
        if (wish.status === 'cancelled') return wish
        if (reviewRes.stopReason !== 'completed') {
          return reviewRes.stopReason === 'cancelled'
            ? wish
            : this.blockWish(wish, reviewRes.error ?? `Review round ${round} failed`)
        }

        let verdict: ReviewVerdict
        try {
          verdict = buildReviewVerdictFromJson(extractJsonObject(reviewRes.text), round)
        } catch (error) {
          return this.blockWish(wish, `Invalid review JSON: ${error instanceof Error ? error.message : String(error)}`)
        }

        wish = this.patchWish(wish, { reviewVerdicts: [...wish.reviewVerdicts, verdict] })
        this.emitEvent(wish.id, 'review.completed', {
          round: verdict.round,
          passed: verdict.passed,
          findingsCount: verdict.findings.length,
        })

        if (verdict.passed) {
          const delivered = this.patchWish(wish, { status: 'delivered' })
          this.emitEvent(delivered.id, 'wish.delivered', { round: verdict.round })
          return delivered
        }
        if (round >= maxRounds) {
          return this.blockWish(wish, `Review did not pass within ${maxRounds} rounds: ${verdict.summary}`)
        }

        wish = this.patchWish(wish, { status: 'reworking' })
        const reworkRes = await this.executeStage(wish, 'rework', 'executor', pack.buildReworkPrompt(wish, verdict), {
          signal: runSignal,
        })
        const afterRework = this.requireWish(id)
        if (afterRework.status === 'cancelled') return afterRework
        if (reworkRes.stopReason !== 'completed') {
          return reworkRes.stopReason === 'cancelled'
            ? afterRework
            : this.blockWish(afterRework, reworkRes.error ?? `Rework round ${round} failed`)
        }
      }

      return this.requireWish(id)
    })
  }

  private async runSingleTask(wish: Wish, pack: WorkflowPack, task: TaskNode, signal?: AbortSignal): Promise<TaskNode> {
    this.updateTask(wish.id, task.id, { status: 'running', error: undefined })
    const res = await this.executeStage(
      this.requireWish(wish.id),
      'execute',
      'executor',
      pack.buildTaskPrompt(this.requireWish(wish.id), task),
      { taskId: task.id, signal },
    )
    if (res.stopReason !== 'completed') {
      return this.updateTask(wish.id, task.id, {
        status: 'failed',
        error: res.error ?? `Executor stopped with ${res.stopReason}`,
      })
    }
    try {
      const parsed = extractJsonObject(res.text)
      if (parsed.status === 'blocked') {
        return this.updateTask(wish.id, task.id, {
          status: 'blocked',
          error: String(parsed.reason ?? 'Worker reported blocked'),
        })
      }
      return this.updateTask(wish.id, task.id, {
        status: 'passed',
        outputSummary: String(parsed.summary ?? res.text.slice(0, 500)),
        artifacts: Array.isArray(parsed.artifacts) ? parsed.artifacts.map(String) : [],
      })
    } catch {
      return this.updateTask(wish.id, task.id, {
        status: 'passed',
        outputSummary: res.text.trim().slice(0, 1000),
      })
    }
  }

  private async executeStage(
    wish: Wish,
    stage: StageName,
    role: RoleName,
    prompt: string,
    opts?: { taskId?: string; resumeSessionId?: string; signal?: AbortSignal },
  ) {
    const runId = `run-${randomUUID().slice(0, 8)}`
    const startedAt = new Date().toISOString()
    const runRecord: StageRun = {
      id: runId,
      wishId: wish.id,
      stage,
      role,
      driver: 'acp',
      taskId: opts?.taskId,
      status: 'running',
      startedAt,
    }
    this.store.saveRun(runRecord)
    this.patchWish(wish, { activeRunId: runId })
    this.emitEvent(wish.id, 'run.started', { runId, stage, role, taskId: opts?.taskId })

    const res = await this.router.dispatch({
      role,
      prompt,
      cwd: wish.workspace,
      resumeSessionId: opts?.resumeSessionId,
      signal: opts?.signal,
      onEvent: (event) => this.emit({ wishId: wish.id, runId, event }),
    })

    const finishedAt = new Date().toISOString()
    const finalRun: StageRun = {
      ...runRecord,
      driver: res.driver,
      model: res.modelUsed,
      remoteSessionId: res.remoteSessionId,
      status: res.stopReason === 'completed' ? 'completed' : res.stopReason === 'cancelled' ? 'cancelled' : 'failed',
      output: res.text,
      error: res.error,
      finishedAt,
    }
    this.store.saveRun(finalRun)
    const latestWish = this.requireWish(wish.id)
    if (latestWish.activeRunId === runId) {
      this.patchWish(latestWish, { activeRunId: undefined })
    }
    this.emitEvent(wish.id, 'run.finished', {
      runId,
      stage,
      role,
      driver: res.driver,
      model: res.modelUsed,
      status: finalRun.status,
      error: res.error,
    })
    return res
  }

  private updateTask(wishId: string, taskId: string, patch: Partial<TaskNode>): TaskNode {
    const wish = this.requireWish(wishId)
    if (!wish.contract) throw new Error(`Wish ${wishId} has no contract`)
    let target: TaskNode | undefined
    const tasks = wish.contract.tasks.map((task) => {
      if (task.id !== taskId) return task
      target = { ...task, ...patch }
      return target
    })
    if (!target) throw new Error(`Task ${taskId} not found in wish ${wishId}`)
    this.patchWish(wish, { contract: { ...wish.contract, tasks } })
    this.emitEvent(wishId, 'task.updated', { taskId, status: target.status })
    return target
  }

  private lockContract(wish: Wish, raw: Record<string, unknown>, revision: number): Wish {
    const contract = buildContractFromJson(raw, revision)
    const locked = this.patchWish(wish, { contract, status: 'contract_locked' })
    this.emitEvent(locked.id, 'contract.locked', {
      revision: contract.revision,
      fingerprint: contract.fingerprint,
      taskCount: contract.tasks.length,
    })
    return locked
  }

  private blockWish(wish: Wish, reason: string): Wish {
    const blocked = this.patchWish(wish, { status: 'blocked', blockedReason: reason, activeRunId: undefined })
    this.emitEvent(blocked.id, 'wish.blocked', { reason })
    return blocked
  }

  private patchWish(wish: Wish, patch: Partial<Wish>): Wish {
    const next: Wish = {
      ...wish,
      ...patch,
      updatedAt: new Date().toISOString(),
    }
    this.store.saveWish(next)
    return next
  }

  private requireWish(id: string): Wish {
    const wish = this.store.getWish(id)
    if (!wish) throw new Error(`Wish not found: ${id}`)
    return wish
  }

  private requirePack(packId: string): WorkflowPack {
    const pack = this.packs.get(packId)
    if (!pack) throw new Error(`Workflow pack not found: ${packId}`)
    return pack
  }
}
