import { useEffect, useRef, useState } from 'react'
import { ApiError, apiPost } from '../api/client'
import { newClientRef } from '../lib/attachments'
import { conflictMessage, outcomeUnknown } from '../lib/writeintent'

// The approve action operates on one candidate. Workspace keeps the request
// identity and failure lock per candidate/record, so a late result only
// touches its own request identity.
export interface ApprovalLock {
  key: string
  kind: 'unknown' | 'success' | 'conflict'
  reason: string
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
  // Host-reported read error for the verified ticket. An absent error after
  // a failed readback means a later read-only check succeeded.
  readError?: string | null
  // Host-owned locks keyed by candidate identity, so switching a
  // collaboration record and returning cannot drop a failed-readback lock.
  approvalLocks?: Readonly<Record<string, ApprovalLock>>
  onApprovalLockChange?: (key: string, lock: ApprovalLock | null) => void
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
  project, issue, head, base, actionBusy, onActionBusyChange, approveIntent, onConflict, onApprovalError,
  onRefresh, onApproved, readError, approvalLocks, onApprovalLockChange,
}: Props) {
  const inFlight = useRef(false)
  const candidateKey = JSON.stringify([project, issue, head, base ?? ''])
  const activeKey = useRef(candidateKey)
  activeKey.current = candidateKey
  const [localLock, setLocalLock] = useState<ApprovalLock | null>(null)
  const controlledLock = typeof onApprovalLockChange === 'function'
  const locked = controlledLock ? (approvalLocks?.[candidateKey] ?? null) : localLock
  const lockedHere = locked?.key === candidateKey
  const observedReadError = useRef<string | null>(null)
  const updateLock = (next: ApprovalLock | null, key: string) => {
    if (controlledLock) onApprovalLockChange(key, next)
    else setLocalLock(next)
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
    updateLock(null, locked.key)
    if (locked.kind === 'unknown') onApprovalError(unknownReconciledMessage(locked.reason))
    else onApprovalError(null)
  }, [candidateKey, locked, readError, onApprovalError, onApprovalLockChange])

  async function readBack(): Promise<boolean> {
    try {
      return (await onRefresh()) !== false
    } catch {
      return false
    }
  }

  async function approve() {
    if (actionBusy || inFlight.current || lockedHere) return
    const key = candidateKey
    inFlight.current = true
    onActionBusyChange(true)
    onConflict(null)
    onApprovalError(null)
    onApproved?.(null)
    try {
      approveIntent.current ??= newClientRef()
      const seenBase = typeof base === 'string' ? base.trim() : ''
      const receipt = await apiPost<unknown>('/api/actions', {
        project, issue, head, ...(seenBase ? { base: seenBase } : {}), action: 'approve', expected_status: 'approval', request_id: approveIntent.current,
      })
      if (!confirmedApprovalReceipt(receipt)) throw new ApiError(200, '服务返回了无法确认的批准回执')
      approveIntent.current = null
      onApproved?.(`已收到批准回执：项目 ${project} 工单 #${issue} 候选 ${head.slice(0, 10)} 已批准。`)
      // Stay busy until the ticket readback completes: a second click while
      // the receipt is being reconciled must never issue another POST.
      const readOk = await readBack()
      if (activeKey.current !== key) return
      if (!readOk) {
        updateLock({ key, kind: 'success', reason: '' }, key)
        onApprovalError('已收到批准回执，但读取工单最新状态失败；请只读核对工单状态，确认前不要再次批准。')
      } else {
        updateLock(null, key)
      }
    } catch (err) {
      const conflict = conflictMessage(err)
      if (conflict) {
        // A 409 is a definite refusal of this candidate (state or head/base
        // changed); the refreshed ticket decides what a new approval sees.
        approveIntent.current = null
        onConflict(conflict)
        const readOk = await readBack()
        if (activeKey.current !== key) return
        if (!readOk) {
          updateLock({ key, kind: 'conflict', reason: '' }, key)
          onApprovalError('状态冲突后读取最新工单失败；请先只读核对工单状态，确认前不要再次批准。')
        } else {
          updateLock(null, key)
        }
        return
      }
      const unknown = outcomeUnknown(err)
      if (!unknown) {
        // A definite refusal (auth, permission, bad request…) never
        // reached the delivery pipeline: drop the identity so a later
        // attempt starts a fresh request instead of reconciling a dead one.
        approveIntent.current = null
        onApprovalError(err instanceof Error ? err.message : '批准失败，请稍后重试')
        return
      }
      // The receipt is unusable (timeout, network, 5xx, odd 2xx): the
      // approve may or may not have landed. Keep the request identity,
      // never resend automatically, and re-read the ticket so the operator
      // verifies the real status (queued/merged/approval).
      const reason = receiptFailureReason(err)
      const readOk = await readBack()
      if (activeKey.current !== key) return
      if (!readOk) {
        updateLock({ key, kind: 'unknown', reason }, key)
        onApprovalError(`批准结果未确认（${reason}），且读取工单最新状态失败。请只读核对工单状态，确认前不要再次批准。`)
      } else {
        updateLock(null, key)
        onApprovalError(unknownReconciledMessage(reason))
      }
    } finally {
      inFlight.current = false
      onActionBusyChange(false)
    }
  }

  async function recheck() {
    if (actionBusy || inFlight.current || !locked || locked.key !== candidateKey) return
    const currentLock = locked
    const key = candidateKey
    inFlight.current = true
    onActionBusyChange(true)
    let readOk = false
    try {
      readOk = await readBack()
    } finally {
      inFlight.current = false
      onActionBusyChange(false)
    }
    if (!readOk || activeKey.current !== key) return
    observedReadError.current = null
    updateLock(null, key)
    if (currentLock.kind === 'unknown') onApprovalError(unknownReconciledMessage(currentLock.reason))
    else onApprovalError(null)
  }

  if (lockedHere) {
    return (
      <span className="inline-flex flex-wrap items-center gap-2">
        <button type="button" disabled className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
          批准交付
        </button>
        <button
          type="button"
          disabled={actionBusy}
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
    <button type="button" disabled={actionBusy} onClick={() => void approve()} className="rounded-lg bg-accent px-3 py-1 text-sm text-white">
      批准交付
    </button>
  )
}
