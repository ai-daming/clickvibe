import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { ApiError, apiPost } from '../api/client'
import { newClientRef } from '../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../lib/writeintent'

// The approve action operates on one candidate. Workspace keeps the request
// identity, failure lock and in-flight state in a host that outlives project
// switches, keyed uniformly by project+issue+head+base, so a late result only
// touches its own candidate.
export interface ApprovalLock {
  key: string
  kind: 'unknown' | 'success' | 'conflict'
  reason: string
}

export interface ApprovalHost {
  intent(key: string): { current: string | null }
  busy(key: string): boolean
  lock(key: string): ApprovalLock | null
  error(key: string): string | null
  notice(key: string): string | null
  claim(key: string, owner: symbol): () => void
  begin(key: string, owner: symbol): symbol | null
  end(key: string, op: symbol): void
  setLock(key: string, lock: ApprovalLock | null, owner: symbol, op: symbol | null): boolean
  setError(key: string, message: string | null, owner: symbol, op?: symbol | null): void
  setNotice(key: string, message: string | null, owner: symbol, op?: symbol | null): void
  clearNotices(): void
}

export function approvalCandidateKey(project: string, issue: string, head: string, base?: string): string {
  return JSON.stringify([project, issue, head, base ?? ''])
}

export interface ApprovalProps {
  approveIntent: { current: string | null }
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onConflict: (message: string | null) => void
  onApprovalError: (message: string | null) => void
  // Returns false (or rejects) when the host could not re-read the ticket;
  // resolving without a value is treated as a successful read for legacy
  // callers that only refresh local state.
  onRefresh: () => void | boolean | Promise<void | boolean>
  // Real approval receipt notice. Optional for older callers/tests.
  onApproved?: (message: string | null) => void
  // Candidate baseline the operator saw. Optional for older callers; when
  // present it binds the approve request to the same head/base pair the
  // card displayed.
  base?: string
  // Waiting-instance identity the operator saw (#876). Optional for older
  // callers; when present it binds the approve request to that wait.
  waitId?: string
  // Host-reported read error for the verified ticket. An absent error after
  // a failed readback means a later read-only check succeeded.
  readError?: string | null
  // Host-owned locks keyed by candidate identity, so switching a
  // collaboration record/project and returning cannot drop a failed-readback
  // lock. Retained for older callers; Workspace passes approvalHost.
  approvalLocks?: Readonly<Record<string, ApprovalLock>>
  onApprovalLockChange?: (key: string, lock: ApprovalLock | null) => void
  // Workspace-level recovery state shared across project remounts.
  approvalHost?: ApprovalHost
}

type Props = ApprovalProps & { project: string; issue: string; head: string }

function receiptFailureReason(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 0) return err.message.includes('超时') ? '请求超时' : '网络异常'
    if (err.status >= 500) return `服务响应异常（${err.status}）`
    if (err.status >= 200 && err.status < 300) return '服务回执无法解析'
  }
  return '服务回执无法解析'
}

function unknownReconciledMessage(reason: string): string {
  return `批准结果未确认（${reason}）。已重新读取工单，当前仍待批准；再次提交将沿用同一请求标识核对原操作。`
}

// Only the explicit {ok:true} receipt confirms the approval took effect.
// Any other legal JSON (missing/false/null/non-boolean ok or a primitive
// value) is an unknown outcome that must be reconciled by reading the ticket.
function confirmedApprovalReceipt(value: unknown): boolean {
  return typeof value === 'object' && value !== null && !Array.isArray(value) &&
    (value as { ok?: unknown }).ok === true
}

export default function ApproveButton({
  project, issue, head, waitId, base, actionBusy, onActionBusyChange, approveIntent, onConflict, onApprovalError,
  onRefresh, onApproved, readError, approvalLocks, onApprovalLockChange, approvalHost: host,
}: Props) {
  const inFlight = useRef(false)
  const candidateKey = approvalCandidateKey(project, issue, head, base)
  const activeKey = useRef(candidateKey)
  activeKey.current = candidateKey
  const ownerRef = useRef<symbol | null>(null)
  if (ownerRef.current === null) ownerRef.current = Symbol('approval-owner')
  const owner = ownerRef.current
  const [localLock, setLocalLock] = useState<ApprovalLock | null>(null)
  const controlledLock = typeof onApprovalLockChange === 'function'
  const locked = host
    ? host.lock(candidateKey)
    : controlledLock ? (approvalLocks?.[candidateKey] ?? null) : localLock
  const lockedHere = locked?.key === candidateKey
  const busy = actionBusy || (host ? host.busy(candidateKey) : false)
  const observedReadError = useRef<string | null>(null)

  useLayoutEffect(() => {
    if (!host) return
    return host.claim(candidateKey, owner)
  }, [host, candidateKey, owner])

  const updateLock = (next: ApprovalLock | null, key: string, op: symbol | null): boolean => {
    if (host) return host.setLock(key, next, owner, op)
    if (controlledLock) onApprovalLockChange(key, next)
    else setLocalLock(next)
    return true
  }
  const reportError = (message: string | null, op: symbol | null = null) => {
    if (host) host.setError(candidateKey, message, owner, op)
    else onApprovalError(message)
  }
  const reportNotice = (message: string | null, op: symbol | null = null) => {
    if (host) host.setNotice(candidateKey, message, owner, op)
    else onApproved?.(message)
  }

  // A later successful read-only check (the host's 重试读取 or our own
  // button) clears the read-failure lock and records the reconciled state.
  useEffect(() => {
    if (!locked || locked.key !== candidateKey) {
      observedReadError.current = null
      return
    }
    if (readError) {
      observedReadError.current = locked.key
      return
    }
    if (observedReadError.current !== locked.key) return
    observedReadError.current = null
    if (!updateLock(null, locked.key, null)) return
    if (locked.kind === 'unknown') reportError(unknownReconciledMessage(locked.reason))
    else reportError(null)
  }, [candidateKey, locked, readError, host, owner, onApprovalError, onApprovalLockChange, controlledLock])

  async function readBack(): Promise<boolean> {
    try {
      return (await onRefresh()) !== false
    } catch {
      return false
    }
  }

  async function approve() {
    if (busy || inFlight.current || lockedHere) return
    const key = candidateKey
    const op = host ? host.begin(key, owner) : null
    if (host && !op) return
    inFlight.current = true
    if (!host) onActionBusyChange(true)
    onConflict(null)
    reportError(null, op)
    reportNotice(null, op)
    try {
      approveIntent.current ??= newClientRef()
      const seenBase = typeof base === 'string' ? base.trim() : ''
      const seenWaitId = typeof waitId === 'string' ? waitId.trim() : ''
      const receipt = await apiPost<unknown>('/api/actions', {
        project, issue, head,
        ...(seenBase ? { base: seenBase } : {}),
        // Always sent: an explicit empty string expects no current wait
        // identity instead of silently degrading into no expectation (#876).
        expected_wait_id: seenWaitId,
        action: 'approve', expected_status: 'approval', request_id: approveIntent.current,
      })
      if (!confirmedApprovalReceipt(receipt)) throw new ApiError(200, '服务返回了无法确认的批准回执')
      approveIntent.current = null
      const receiptNotice = `已收到批准回执：项目 ${project} 工单 #${issue} 候选 ${head.slice(0, 10)} 已批准。`
      reportNotice(receiptNotice, op)
      // Stay busy until the ticket readback completes: a second click while
      // the receipt is being reconciled must never issue another POST.
      const readOk = await readBack()
      if (!host && activeKey.current !== key) return
      if (!readOk) {
        if (updateLock({ key, kind: 'success', reason: '' }, key, op))
          reportError('已收到批准回执，但读取工单最新状态失败；请只读核对工单状态，确认前不要再次批准。', op)
      } else if (!updateLock(null, key, op)) {
        // The readback succeeded on a page that is no longer current: it
        // cannot unlock the page now on screen, which must verify itself.
        updateLock({ key, kind: 'success', reason: '' }, key, op)
        reportNotice(receiptNotice, op)
        reportError('已收到批准回执，但当前页面尚未核对最新状态；请只读核对工单状态，确认前不要再次批准。', op)
      }
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // A 409 is a definite refusal of this candidate (state or head/base
        // changed); the refreshed ticket decides what a new approval sees.
        approveIntent.current = null
        onConflict(conflict)
        const readOk = await readBack()
        if (!host && activeKey.current !== key) return
        if (!readOk) {
          if (updateLock({ key, kind: 'conflict', reason: '' }, key, op))
            reportError('状态冲突后读取最新工单失败；请先只读核对工单状态，确认前不要再次批准。', op)
        } else if (!updateLock(null, key, op)) {
          updateLock({ key, kind: 'conflict', reason: '' }, key, op)
          reportError('状态冲突后当前页面尚未核对最新工单；请先只读核对工单状态，确认前不要再次批准。', op)
        }
        return
      }
      const unknown = outcomeUnknown(err)
      if (!unknown) {
        // A definite refusal (auth, permission, bad request…) never
        // reached the delivery pipeline: drop the identity so a later
        // attempt starts a fresh request instead of reconciling a dead one.
        approveIntent.current = null
        reportError(err instanceof Error ? err.message : '批准失败，请稍后重试', op)
        return
      }
      // The receipt is unusable (timeout, network, 5xx, odd 2xx): the
      // approve may or may not have landed. Keep the request identity,
      // never resend automatically, and re-read the ticket so the operator
      // verifies the real status (queued/merged/approval).
      const reason = receiptFailureReason(err)
      const readOk = await readBack()
      if (!host && activeKey.current !== key) return
      if (!readOk) {
        if (updateLock({ key, kind: 'unknown', reason }, key, op))
          reportError(`批准结果未确认（${reason}），且读取工单最新状态失败。请只读核对工单状态，确认前不要再次批准。`, op)
      } else if (updateLock(null, key, op)) {
        reportError(unknownReconciledMessage(reason), op)
      } else {
        updateLock({ key, kind: 'unknown', reason }, key, op)
        reportError(`批准结果未确认（${reason}），且当前页面尚未核对最新状态。请只读核对工单状态，确认前不要再次批准。`, op)
      }
    } finally {
      inFlight.current = false
      if (host) {
        if (op) host.end(key, op)
      } else {
        onActionBusyChange(false)
      }
    }
  }

  async function recheck() {
    if (busy || inFlight.current || !locked || locked.key !== candidateKey) return
    const currentLock = locked
    const key = candidateKey
    const op = host ? host.begin(key, owner) : null
    if (host && !op) return
    inFlight.current = true
    if (!host) onActionBusyChange(true)
    try {
      const readOk = await readBack()
      if (!readOk || activeKey.current !== key) return
      observedReadError.current = null
      if (!updateLock(null, key, op)) return
      if (currentLock.kind === 'unknown') reportError(unknownReconciledMessage(currentLock.reason), op)
      else reportError(null, op)
    } finally {
      inFlight.current = false
      if (host) {
        if (op) host.end(key, op)
      } else {
        onActionBusyChange(false)
      }
    }
  }

  if (lockedHere) {
    return (
      <span className="inline-flex flex-wrap items-center gap-2">
        <button type="button" disabled className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
          批准交付
        </button>
        <button
          type="button"
          disabled={busy}
          onClick={() => void recheck()}
          data-testid="approval-read-check"
          className="rounded-lg border border-line px-3 py-1 text-sm"
        >
          只读核对工单
        </button>
      </span>
    )
  }
  return (
    <button type="button" disabled={busy} onClick={() => void approve()} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
      批准交付
    </button>
  )
}
