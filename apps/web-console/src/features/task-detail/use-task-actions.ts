/**
 * Write orchestration for the task detail page: one idempotent POST per
 * explicit submission, an ambiguous-outcome hold, and recovery derived from
 * the task query's own invalidation/refetch — never from a separate readback
 * GET.
 *
 * Invariants (AGENTS.md):
 * - Writes NEVER retry automatically: an ambiguous transport/read/5xx
 *   failure leaves the outcome UNKNOWN. Only an explicit repetition of the
 *   exact same draft on an unchanged guarded snapshot (task state + revision,
 *   attention id + revision + kind + status, pending effect) reuses the same
 *   Idempotency-Key with the byte-exact body; anything else blocks with zero
 *   POST.
 * - EVERY settled outcome refreshes through the existing task query
 *   (invalidate + refetch), so the cache only ever advances through one
 *   in-order query fetch and controls stay unavailable while the refresh is
 *   pending or failed — no duplicate GET, no out-of-order cache writes, and
 *   no premature replay window.
 * - At write settle the ORIGINAL redacted diagnostic and the failed hold
 *   (intent/guard) are persisted in the write state. The recovery text is
 *   derived at RENDER time from the CURRENT fresh snapshot under the exact
 *   submit policy, so a later SSE refresh immediately re-evaluates (and
 *   suppresses) a stale replay. While the refresh is pending or failed the
 *   original failure stays untouched (no retry offer) and a failed refresh is
 *   explained by the generic cached-refresh banner with its real cause.
 * - Drafts are owned by the page and survive every failure; a superseded
 *   session (logout) discards all bookkeeping.
 */

import { useQueryClient } from '@tanstack/react-query'
import { useRef, useState } from 'react'
import { asApiFailure, describeSessionFailure } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import type { ActionFailureView } from './task-controls'
import { createActionIdempotencyKey, invalidateTaskQueries, postTaskAction, taskDetailKey } from './task-detail-api'
import {
  buildActionRequest,
  describeActionFailure,
  type HeldActionRetry,
  isAmbiguousFailure,
  type PlannedAction,
  planTaskActions,
  resolveAttempt,
  retryGuardFromSnapshot,
  type TaskActionId,
  type TaskDetailData,
  toControlSnapshot,
  validateActionText,
} from './task-detail-model'

export interface WriteState {
  busyAction: TaskActionId | null
  failure: ActionFailureView | null
  held: ReadonlyMap<string, HeldActionRetry>
}

export function actionIntent(action: PlannedAction, text: string): string {
  return JSON.stringify([action.id, text])
}

export function useTaskActions(taskId: string) {
  const queryClient = useQueryClient()
  const [write, setWrite] = useState<WriteState>({ busyAction: null, failure: null, held: new Map() })
  const [takeoverForbidden, setTakeoverForbidden] = useState(false)
  const [staleTakeoverRevision, setStaleTakeoverRevision] = useState<number | null>(null)
  const busy = useRef(false)
  const held = useRef(new Map<string, HeldActionRetry>())

  const submit = async (
    renderedAction: PlannedAction,
    rawText: string,
    renderedDetail: TaskDetailData,
  ): Promise<boolean | undefined> => {
    if (busy.current) return
    const session = useSessionStore.getState()
    if (session.phase !== 'ready') return
    const isCurrentSession = () => {
      const current = useSessionStore.getState()
      return current.phase === 'ready' && current.sessionId === session.sessionId
    }

    // Reject clicks from a superseded render or an invalidated snapshot,
    // including a refresh that is paused or has failed with cached data.
    const query = queryClient.getQueryState<TaskDetailData>(taskDetailKey(taskId))
    if (
      query?.status !== 'success' ||
      query.fetchStatus !== 'idle' ||
      query.isInvalidated ||
      query.data !== renderedDetail
    )
      return
    const canReview =
      session.user?.role === 'admin' &&
      !takeoverForbidden &&
      staleTakeoverRevision !== renderedDetail.attention?.revision
    const snapshot = toControlSnapshot(renderedDetail, canReview)
    const action = planTaskActions(snapshot).find((candidate) => candidate.id === renderedAction.id)
    if (!action?.enabled) return
    const validation = validateActionText(action, rawText)
    if (!validation.ok) return

    // Holds are independent for each normalized draft. Dismissing a message
    // or submitting a different draft cannot forget an unknown outcome.
    const intent = actionIntent(action, validation.value)
    const resolution = resolveAttempt(held.current.get(intent) ?? null, action, snapshot, validation.value)
    if (resolution.kind === 'blocked') {
      setWrite((current) => ({
        ...current,
        failure: {
          actionId: action.id,
          actionLabel: action.label,
          message: resolution.reason,
          recovery: null,
          ambiguous: false,
          hold: null,
        },
      }))
      return
    }
    const key = resolution.kind === 'reuse' ? resolution.key : createActionIdempotencyKey()
    const body =
      resolution.kind === 'reuse' ? resolution.body : buildActionRequest(action, snapshot, validation.value).body

    busy.current = true
    setWrite((current) => ({ ...current, busyAction: action.id, failure: null }))
    let failure: ActionFailureView | null = null
    try {
      await postTaskAction({ taskId, endpoint: action.endpoint, body, idempotencyKey: key })
      held.current.delete(intent)
    } catch (cause) {
      if (!isCurrentSession()) return
      const diagnostic = asApiFailure(cause)
      if (diagnostic.kind === 'unauthorized') {
        useSessionStore.getState().expire(describeSessionFailure(diagnostic))
        return
      }
      if (action.id === 'review_takeover' && diagnostic.kind === 'server') {
        if (diagnostic.status === 403 && diagnostic.code === 'review_forbidden') setTakeoverForbidden(true)
        if (diagnostic.status === 409 && diagnostic.code === 'review_stale') {
          setStaleTakeoverRevision(renderedDetail.attention?.revision ?? null)
        }
      }
      const ambiguous = isAmbiguousFailure(diagnostic)
      // Persist the failed hold (intent/guard) with the failure view so the
      // page can derive recovery from whatever snapshot is current later.
      const hold = ambiguous
        ? { key, endpoint: action.endpoint, body, text: validation.value, guard: retryGuardFromSnapshot(snapshot) }
        : null
      if (hold !== null) held.current.set(intent, hold)
      else held.current.delete(intent)
      failure = {
        actionId: action.id,
        actionLabel: action.label,
        message: describeActionFailure(action.label, diagnostic),
        recovery: null,
        ambiguous,
        hold,
      }
    } finally {
      if (isCurrentSession()) {
        // Every result refreshes through the existing task query: the cache
        // advances in order and controls stay gated until it settles. The
        // recovery text itself is derived at render time (see TaskDetail).
        invalidateTaskQueries(queryClient, taskId)
        setWrite({ busyAction: null, failure, held: new Map(held.current) })
      }
      busy.current = false
    }
    return isCurrentSession() && failure === null
  }

  const dismissFailure = () => setWrite((current) => ({ ...current, failure: null }))
  return { write, submit, dismissFailure, takeoverForbidden, staleTakeoverRevision }
}
