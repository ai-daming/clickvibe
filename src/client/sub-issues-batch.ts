/**
 * #199 batch Sub-Issues submit orchestration: one explicit frozen
 * Idempotency-Key + payload per parent, persisted in scoped sessionStorage so
 * transient errors, remounts and tab refreshes replay the SAME key+payload
 * (never a silent roll, never a second GitHub write for in-flight refs).
 *
 * Server-unambiguous rejections (400/404/409) clear the freeze and keep the
 * editable draft; anything else (network/5xx/auth) keeps the frozen key for
 * retry. Storage-blocked environments degrade to the normal editor.
 */

import { DaemonApiError, type DaemonIssueRef } from './daemon-client.ts'
import { apiBatchSubIssues, type BatchSubIssuesResult, type BatchSubIssuesItem } from './issue-tree.ts'

export interface FrozenBatch {
  idempotencyKey: string
  items: BatchSubIssuesItem[]
}

export interface BatchSubmitOutcome {
  status: 'created' | 'partial'
  confirmed: BatchSubIssuesResult['created']
  pending: NonNullable<BatchSubIssuesResult['pending_verification']>
  replayed: boolean
}

export type BatchSubmitError = { kind: 'rejected'; message: string } | { kind: 'transient'; message: string }

function parentKey(ref: DaemonIssueRef): string {
  return `cv199:batch:${ref.owner}/${ref.repo}#${ref.number}`.toLowerCase()
}

function safeSession(): Storage | null {
  try {
    const s = window.sessionStorage
    const probe = '__cv199__'
    s.setItem(probe, '1')
    s.removeItem(probe)
    return s
  } catch {
    return null
  }
}

export function loadFrozenBatch(parent: DaemonIssueRef): FrozenBatch | null {
  const store = safeSession()
  if (!store) return null
  try {
    const raw = store.getItem(parentKey(parent))
    if (!raw) return null
    const parsed = JSON.parse(raw) as Partial<FrozenBatch>
    if (typeof parsed.idempotencyKey !== 'string' || !Array.isArray(parsed.items)) return null
    return { idempotencyKey: parsed.idempotencyKey, items: parsed.items as BatchSubIssuesItem[] }
  } catch {
    return null
  }
}

function saveFrozenBatch(parent: DaemonIssueRef, frozen: FrozenBatch | null): void {
  const store = safeSession()
  if (!store) return
  try {
    if (frozen === null) store.removeItem(parentKey(parent))
    else store.setItem(parentKey(parent), JSON.stringify(frozen))
  } catch {
    // storage full/blocked: in-memory flow keeps working
  }
}

/** Key format matches the host pattern [\w.-]{1,128}. */
export function generateBatchKey(): string {
  const rand =
    typeof crypto !== 'undefined' && 'randomUUID' in crypto
      ? crypto.randomUUID().replace(/-/g, '').slice(0, 12)
      : Math.random().toString(36).slice(2, 14)
  return `cv199-batch-${Date.now().toString(36)}-${rand}`
}

export interface BatchDeps {
  batchApi: typeof apiBatchSubIssues
}

/** Per-parent submitter. Holds the frozen key/payload across transient errors. */
export class BatchSubmitter {
  private frozen: FrozenBatch | null
  private inFlight = false
  private readonly deps: BatchDeps

  constructor(parent: DaemonIssueRef, deps?: Partial<BatchDeps>) {
    this.deps = { batchApi: deps?.batchApi ?? apiBatchSubIssues }
    this.frozen = loadFrozenBatch(parent)
  }

  get frozenBatch(): FrozenBatch | null {
    return this.frozen
  }

  get busy(): boolean {
    return this.inFlight
  }

  /**
   * Submit one explicit batch. With an existing frozen batch this replays the
   * exact frozen key + payload (reconcile); an in-flight submit is never
   * modified or duplicated.
   */
  async submit(
    parent: DaemonIssueRef,
    items: ReadonlyArray<BatchSubIssuesItem>,
  ): Promise<BatchSubmitOutcome | BatchSubmitError> {
    if (this.inFlight) return { kind: 'transient', message: '已有一次批次请求在进行中，请等待其完成后再试。' }
    const frozen = this.frozen
    const key = frozen?.idempotencyKey ?? generateBatchKey()
    const payload = frozen?.items ?? [...items]
    this.inFlight = true
    if (!frozen) {
      this.frozen = { idempotencyKey: key, items: payload }
      saveFrozenBatch(parent, this.frozen)
    }
    try {
      const result = await this.deps.batchApi(parent, { items: payload }, { idempotencyKey: key })
      const pending = result.pending_verification ?? []
      if (pending.length === 0) {
        // Fully confirmed: release the key, a fresh batch may start.
        this.frozen = null
        saveFrozenBatch(parent, null)
        return { status: 'created', confirmed: result.created, pending: [], replayed: frozen !== null }
      }
      // 202 partial: keep the frozen key + payload for exact replay.
      return { status: 'partial', confirmed: result.created, pending, replayed: frozen !== null }
    } catch (err) {
      const message = err instanceof DaemonApiError ? `${err.code}: ${err.message}` : String(err)
      if (err instanceof DaemonApiError && [400, 404].includes(err.status)) {
        // Server refused BEFORE any durable write (bad request / parent
        // missing): release the key, keep the editable draft. A same-key 409
        // does NOT prove our attempt absent — keep the frozen key+payload so
        // retry replays exactly; never auto-roll a key.
        this.frozen = null
        saveFrozenBatch(parent, null)
        return { kind: 'rejected', message }
      }
      // Transient: frozen key + payload survive (also persisted) for retry.
      return { kind: 'transient', message }
    } finally {
      this.inFlight = false
    }
  }
}
