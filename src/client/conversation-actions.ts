/**
 * #195 alignment orchestrator: explicitly authorized one-click writes with
 * replay-safe idempotency and fresh-state verification.
 *
 * Phase rules (this supersedes global-snapshot-based assumptions):
 * - The default snapshot lists collecting Intakes only; #190 verifies exact
 *   Intakes across collecting/promoting/promoted via the scoped host query.
 *   A locally frozen pending record therefore authorizes the retry by itself:
 *   `retryPromote` re-sends the SAME frozen key/payload with the original
 *   session id WITHOUT a global snapshot prerequisite, and pending state is
 *   only cleared on a literal `enqueued` response whose `intake_id` matches
 *   the record — never inferred from a global task snapshot (which can
 *   project the session before real admission, usually as reconcile).
 * - `approveAndPromote` routes any already-frozen exact pending to the same
 *   frozen replay BEFORE any new history operation; a partial append record
 *   (collecting, no promote key) resumes its per-entry append loop after
 *   ownership verification and only freezes afterwards.
 * - Without a frozen breadcrumb, a fresh exact snapshot gates new creates:
 *   settled normal tasks dedupe with zero writes; reconcile/unknown status
 *   suppresses all writes ("already associated, unverified"); ambiguity
 *   blocks. Repo strings are canonicalized lower-case for stable keys and
 *   consistent payloads.
 */

import {
  type ConfirmedEntry,
  assembleIntakeBody,
  deriveTitle,
  entryKey,
  handoffKey,
  promoteKey,
  replyKey,
  steerKey,
} from './alignment-keys.ts'
import type { DaemonPromoteResult, DaemonSteerResult } from './daemon-intake.ts'
import {
  apiDaemonIntakeCreate,
  apiDaemonIntakeMessage,
  apiDaemonIntakePromote,
  apiDaemonTaskSteer,
} from './daemon-intake.ts'
import { apiDaemonSnapshot, apiDaemonTaskGet, apiDaemonTaskReply, type DaemonSnapshot } from './daemon-client.ts'
import { PendingHandoffStore, defaultPendingStore } from './pending-handoff.ts'
import {
  loadVerifiedTaskDetail,
  findSessionTask,
  reposEqual,
  taskRefOf,
  uniqueFreshTask,
  verifyIntakeOwningInSnap,
  type TaskRef,
} from './task-identity.ts'

export type { TaskRef }

export interface AlignmentDeps {
  createIntake: typeof apiDaemonIntakeCreate
  appendMessage: typeof apiDaemonIntakeMessage
  promoteIntake: typeof apiDaemonIntakePromote
  steerTask: typeof apiDaemonTaskSteer
  replyTask: typeof apiDaemonTaskReply
  taskGet: typeof apiDaemonTaskGet
  snapshot: typeof apiDaemonSnapshot
  now?: () => string
}

export type AlignmentOutcome<T> =
  | { ok: true; deduped?: boolean; status?: 'enqueued' | 'reconcile'; task?: TaskRef; result?: T }
  | { ok: false; kind: 'blocked' | 'failed'; reason: string }

export const DEFAULT_ALIGNMENT_DEPS: AlignmentDeps = {
  createIntake: apiDaemonIntakeCreate,
  appendMessage: apiDaemonIntakeMessage,
  promoteIntake: apiDaemonIntakePromote,
  steerTask: apiDaemonTaskSteer,
  replyTask: apiDaemonTaskReply,
  taskGet: apiDaemonTaskGet,
  snapshot: apiDaemonSnapshot,
  now: () => new Date().toISOString(),
}

interface HandoffRecord {
  sessionId: string
  repo: string
  intakeId: string
  frozenTitle: string
  status: 'intake' | 'pending_promote' | 'reconcile' | 'promoted'
  appendedKeys: Set<string>
  promoteKey: string
  taskId?: string
}

/** Entry author field carries the role; the visible text stays verbatim. */
const roleAuthor = (entry: ConfirmedEntry): string => entry.role

export class ConversationAlignment {
  private readonly deps: AlignmentDeps
  readonly pending: PendingHandoffStore
  private readonly inFlight = new Set<string>()
  private readonly handoffs = new Map<string, HandoffRecord>()

  constructor(deps: AlignmentDeps = DEFAULT_ALIGNMENT_DEPS, pending: PendingHandoffStore = defaultPendingStore) {
    this.deps = deps
    this.pending = pending
  }

  /** All durable pendings for one exact session id (repo verified at retry). */
  pendingBySession(sessionId: string): Array<{ intakeId: string; title: string }> {
    return this.pending.bySession(sessionId).map((p) => ({ intakeId: p.intakeId, title: p.title }))
  }

  /** One fresh snapshot read; transport failure is retryable, not absence. */
  private async freshSnapshot(): Promise<
    { ok: true; snap: DaemonSnapshot } | { ok: false; kind: 'blocked'; reason: string }
  > {
    try {
      return { ok: true, snap: await this.deps.snapshot() }
    } catch (err) {
      return {
        ok: false,
        kind: 'blocked',
        reason: `无法获取最新在线快照（稍后重试）：${err instanceof Error ? err.message : String(err)}`,
      }
    }
  }

  private adoptRecord(repo: string, sessionId: string): HandoffRecord | undefined {
    const guard = handoffKey(repo, sessionId)
    const memory = this.handoffs.get(guard)
    if (memory) return memory
    const stored = this.pending.get(repo, sessionId)
    if (!stored) return undefined
    const adopted: HandoffRecord = {
      sessionId,
      repo,
      intakeId: stored.intakeId,
      frozenTitle: stored.title,
      status: 'pending_promote',
      appendedKeys: new Set(),
      promoteKey: stored.promoteKey,
    }
    this.handoffs.set(guard, adopted)
    return adopted
  }

  /** Frozen re-promote: same intake, title, key, payload, session id. */
  private async frozenPromote(record: HandoffRecord): Promise<AlignmentOutcome<null>> {
    const promoted = await this.deps.promoteIntake(
      record.repo,
      record.sessionId,
      record.intakeId,
      { title: record.frozenTitle },
      { idempotencyKey: record.promoteKey },
    )
    return this.settlePromote(record, promoted)
  }

  async approveAndPromote(
    sessionId: string,
    repoInput: string,
    entries: ConfirmedEntry[],
  ): Promise<AlignmentOutcome<null>> {
    if (!sessionId || !repoInput) return { ok: false, kind: 'blocked', reason: '缺少会话或仓库标识' }
    const repo = repoInput.toLowerCase()
    const guard = handoffKey(repo, sessionId)
    if (this.inFlight.has(guard)) return { ok: true, deduped: true }
    this.inFlight.add(guard)
    try {
      // Any already-frozen exact pending routes to the frozen replay BEFORE
      // new history operations — never another create/append.
      const memory = this.handoffs.get(guard)
      const frozen = memory ?? undefined
      const durable = this.pending.get(repo, sessionId)
      if ((frozen && frozen.status !== 'intake') || (!frozen && durable)) {
        const record = this.adoptRecord(repo, sessionId)
        if (!record) return { ok: false, kind: 'blocked', reason: '没有可重试的放行记录' }
        if (record.status === 'promoted') {
          // Confirmed memory state is not in-flight: report accepted with the
          // exact recorded task identity.
          return {
            ok: true,
            deduped: true,
            status: 'enqueued',
            task: record.taskId ? (taskRefOf(record.taskId, record.repo) ?? undefined) : undefined,
          }
        }
        return await this.frozenPromote(record)
      }
      if (frozen && frozen.status === 'intake') {
        // Partial append resume: verify the collecting intake still owns this
        // session (collecting records stay in the default snapshot), then
        // fill only the missing entries; freeze + promote once afterwards.
        const fresh = await this.freshSnapshot()
        if (!fresh.ok) return fresh
        if (!verifyIntakeOwningInSnap(fresh.snap, frozen.intakeId, sessionId, repo)) {
          return { ok: false, kind: 'failed', reason: '收集会话未能在最新在线快照中确认归属，已拒绝续写' }
        }
        return await this.resumeAppendsAndPromote(frozen, entries)
      }

      // No frozen breadcrumb: fresh exact snapshot gates new creates.
      const fresh = await this.freshSnapshot()
      if (!fresh.ok) return fresh
      const found = findSessionTask(fresh.snap, sessionId, repo)
      if (!found.ok && found.kind === 'ambiguous') return { ok: false, kind: 'blocked', reason: found.reason }
      if (!found.ok && found.kind === 'pending_placeholder') {
        // A placeholder without our frozen record is not ours to authorize.
        return {
          ok: false,
          kind: 'blocked',
          reason: '检测到本会话的放行占位任务，但缺少本地冻结记录；已拒绝写入（关联未验证）',
        }
      }
      if (found.ok) {
        if (found.status === 'reconcile' || found.status === 'unknown') {
          // Already associated but unverified: suppress ALL new writes and
          // never report enqueued from a projected snapshot.
          return { ok: true, deduped: true, status: 'reconcile', task: found.task }
        }
        return { ok: true, deduped: true, status: 'enqueued', task: found.task }
      }

      const body = assembleIntakeBody(entries)
      if (!body.ok) return { ok: false, kind: 'blocked', reason: body.reason }
      const intake = await this.deps.createIntake(repo, sessionId, { idempotencyKey: guard })
      // Cross-check the create result BEFORE the first append.
      if (
        !intake.id ||
        intake.channel !== 'dsh' ||
        intake.dsh_session_id !== sessionId ||
        !reposEqual(intake.repo, repo)
      ) {
        return { ok: false, kind: 'failed', reason: '创建收集会话返回的归属与会话/仓库不一致，已拒绝写入讨论内容' }
      }
      const record: HandoffRecord = {
        sessionId,
        repo,
        intakeId: intake.id,
        frozenTitle: deriveTitle(entries),
        status: 'intake',
        appendedKeys: new Set(),
        promoteKey: '',
      }
      this.handoffs.set(guard, record)
      return await this.resumeAppendsAndPromote(record, entries)
    } catch (err) {
      return { ok: false, kind: 'failed', reason: err instanceof Error ? err.message : String(err) }
    } finally {
      this.inFlight.delete(guard)
    }
  }

  /** Fill missing entries (stable keys skip posted ones), then freeze+promote once. */
  private async resumeAppendsAndPromote(
    record: HandoffRecord,
    entries: ConfirmedEntry[],
  ): Promise<AlignmentOutcome<null>> {
    const body = assembleIntakeBody(entries)
    if (!body.ok) return { ok: false, kind: 'blocked', reason: body.reason }
    for (const entry of entries) {
      const key = entryKey(record.repo, record.sessionId, entry)
      if (record.appendedKeys.has(key)) continue
      await this.deps.appendMessage(
        record.repo,
        record.sessionId,
        record.intakeId,
        { author: roleAuthor(entry), text: entry.text },
        { idempotencyKey: key },
      )
      record.appendedKeys.add(key)
    }
    record.frozenTitle = record.frozenTitle || deriveTitle(entries)
    record.promoteKey =
      record.promoteKey || promoteKey(record.repo, record.sessionId, record.intakeId, record.frozenTitle)
    // Durable receipt BEFORE the write; without it the promote is never sent
    // (a lost receipt would make a reboot retry impossible to authorize).
    if (
      !this.pending.put({
        sessionId: record.sessionId,
        repo: record.repo,
        intakeId: record.intakeId,
        title: record.frozenTitle,
        promoteKey: record.promoteKey,
        storedAt: this.deps.now?.() ?? '',
      })
    ) {
      return {
        ok: false,
        kind: 'blocked',
        reason: '浏览器存储不可用，无法保存放行重试凭据；已保留收集状态未发送放行（稍后可重试）',
      }
    }
    record.status = 'pending_promote'
    return await this.frozenPromote(record)
  }

  /** Retry path after uncertain promote outcomes or a browser reload. */
  async retryPromote(sessionId: string, repoInput: string): Promise<AlignmentOutcome<null>> {
    const repo = repoInput.toLowerCase()
    const guard = handoffKey(repo, sessionId)
    if (this.inFlight.has(guard)) return { ok: true, deduped: true }
    // No global snapshot prerequisite: the frozen record + #190 scoped host
    // identity query authorize the retry.
    const record = this.adoptRecord(repo, sessionId)
    if (!record) return { ok: false, kind: 'blocked', reason: '没有可重试的放行记录' }
    if (record.status === 'promoted') {
      return {
        ok: true,
        deduped: true,
        status: 'enqueued',
        task: record.taskId ? (taskRefOf(record.taskId, record.repo) ?? undefined) : undefined,
      }
    }
    if (record.status === 'intake') {
      return { ok: false, kind: 'blocked', reason: '该收集会话尚未完成沉淀，请通过「放行建单」继续补齐后再放行' }
    }
    this.inFlight.add(guard)
    try {
      return await this.frozenPromote(record)
    } catch (err) {
      return { ok: false, kind: 'failed', reason: err instanceof Error ? err.message : String(err) }
    } finally {
      this.inFlight.delete(guard)
    }
  }

  private async settlePromote(record: HandoffRecord, promoted: DaemonPromoteResult): Promise<AlignmentOutcome<null>> {
    // The response itself must belong to the record.
    if (promoted.intake_id !== record.intakeId) {
      return { ok: false, kind: 'failed', reason: '放行响应的收集会话与本地记录不一致，已保持待重试状态' }
    }
    if (promoted.status === 'enqueued') {
      // Literal enqueued (including a legitimate same-key final replay):
      // acceptance confirmed — clear pending, keep the exact task result.
      record.status = 'promoted'
      record.taskId = promoted.task?.global_task_id
      this.pending.remove(record.repo, record.sessionId)
      const task = promoted.task ? { ...promoted.task, repo: record.repo } : undefined
      return { ok: true, status: 'enqueued', task }
    }
    // Reconcile / 202 / anything else: keep the freeze + durable breadcrumb
    // and report honestly — never infer completion from any snapshot.
    record.status = 'reconcile'
    return { ok: true, status: 'reconcile' }
  }

  /** Soft steering at the fresh, verified, eligible task. */
  async sendSteering(
    sessionId: string,
    text: string,
    operationIdentity?: string | number,
  ): Promise<AlignmentOutcome<DaemonSteerResult>> {
    const trimmed = text.trim()
    if (!trimmed) return { ok: false, kind: 'blocked', reason: 'Steering 内容为空' }
    const fresh = await this.freshSnapshot()
    if (!fresh.ok) return fresh
    const found = uniqueFreshTask(fresh.snap, sessionId)
    if (!found.ok) return found
    const detail = await loadVerifiedTaskDetail(this.deps.taskGet, found.task, sessionId)
    if (!detail.ok) return detail
    if (!(detail.task.available_actions ?? []).includes('steer')) {
      return { ok: false, kind: 'blocked', reason: `任务当前状态不支持 Steering（${detail.task.status ?? '未知'}）` }
    }
    const key = steerKey(sessionId, found.task.global_task_id, trimmed, operationIdentity)
    if (this.inFlight.has(key)) return { ok: true, deduped: true }
    this.inFlight.add(key)
    try {
      const result = await this.deps.steerTask(found.task, { kind: 'steering', text: trimmed }, { idempotencyKey: key })
      return { ok: true, result }
    } catch (err) {
      return { ok: false, kind: 'failed', reason: err instanceof Error ? err.message : String(err) }
    } finally {
      this.inFlight.delete(key)
    }
  }

  /** Spec-question reply: verified identity, matching question, raw revision. */
  async answerSpecQuestion(sessionId: string, questionId: string, answer: string): Promise<AlignmentOutcome<null>> {
    const trimmed = answer.trim()
    if (!trimmed) return { ok: false, kind: 'blocked', reason: '答复内容为空' }
    const fresh = await this.freshSnapshot()
    if (!fresh.ok) return fresh
    const found = uniqueFreshTask(fresh.snap, sessionId)
    if (!found.ok) return found
    const detail = await loadVerifiedTaskDetail(this.deps.taskGet, found.task, sessionId)
    if (!detail.ok) return detail
    if (!(detail.task.available_actions ?? []).includes('reply')) {
      return { ok: false, kind: 'blocked', reason: '任务当前不接受答复（无 reply 动作）' }
    }
    if (detail.task.question?.question_id !== questionId) {
      return { ok: false, kind: 'blocked', reason: '该问题已不再是任务的当前待答复问题，请刷新后重试' }
    }
    const revision = detail.task.spec?.revision
    if (typeof revision !== 'number') {
      return { ok: false, kind: 'blocked', reason: '任务缺少当前 SPEC 版本号（revision），已拒绝提交答复' }
    }
    const key = replyKey(sessionId, questionId, trimmed, revision)
    if (this.inFlight.has(key)) return { ok: true, deduped: true }
    this.inFlight.add(key)
    try {
      await this.deps.replyTask(
        found.task,
        { question_id: questionId, answer: trimmed, specRevision: revision },
        { idempotencyKey: key },
      )
      return { ok: true }
    } catch (err) {
      return { ok: false, kind: 'failed', reason: err instanceof Error ? err.message : String(err) }
    } finally {
      this.inFlight.delete(key)
    }
  }
}

/** Default singleton wired to the real daemon client + browser storage. */
export const conversationAlignment = new ConversationAlignment()
