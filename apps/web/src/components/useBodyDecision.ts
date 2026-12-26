import { useEffect, useRef, useSyncExternalStore } from 'react'
import { ApiError, apiPost } from '../api/client'
import type { Item } from '../api/types'
import { newClientRef } from '../lib/attachments'
import { outcomeUnknown } from '../lib/writeintent'
import type { BodyDecisionView } from './ChatIssueBody'
import {
  addToken,
  EMPTY_BODY_DECISION,
  type BodyDecisionStore,
  type PendingBodyState,
} from './bodyDecisionStore'
import { proposalToken, type DetailReadTracker } from './chatIssueState'

const STALE_MESSAGE = '提案已更新或已失效，请重新核对当前提案后再决定。'
const STALE_CONFLICT_MESSAGE = '该提案是已被服务端判为过期的旧版本，不能通过确认解锁。请重新读取工单并核对当前提案。'

interface Options {
  item?: Item
  scope: { project: string; issue: string } | null
  store: BodyDecisionStore
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onRefresh: () => void
  detailRead?: DetailReadTracker
}

// Owns the explicit body-proposal decision: binding to the current proposal
// id, never replaying a decision on a replacement, and keeping the original
// request identity visible when the write outcome is unknown. The protective
// state lives in a per-project+issue store for the Workspace lifetime, so
// switching away and back cannot drop an unconfirmed write or a refused
// proposal token. A stale 409 token stays locked for that lifetime, and an
// unknown outcome stays locked until this ticket's detail has actually been
// reread successfully after the write and the user confirms they checked it.
export function useBodyDecision({
  item,
  scope,
  store,
  actionBusy,
  onActionBusyChange,
  onRefresh,
  detailRead,
}: Options): BodyDecisionView {
  const project = scope?.project ?? null
  const issue = scope?.issue ?? null
  const snapshot = useSyncExternalStore(
    store.subscribe,
    () => project && issue ? store.snapshot(project, issue) : EMPTY_BODY_DECISION,
  )
  const currentProposalToken = proposalToken(item?.proposal)
  const currentProposalTokenRef = useRef(currentProposalToken)
  currentProposalTokenRef.current = currentProposalToken

  useEffect(() => {
    if (!project || !issue) return
    store.update(project, issue, (previous) => {
      if (!previous.observed) {
        return { ...previous, observed: true, seenToken: currentProposalToken }
      }
      const oldToken = previous.seenToken
      if (oldToken === currentProposalToken) return previous
      // A late snapshot carrying a token already known to be old is not a
      // newer proposal. Keep the latest token as the reference so returning
      // to the latest proposal later does not mark it superseded forever.
      if (currentProposalToken && previous.superseded.includes(currentProposalToken)) {
        return previous
      }
      const next = {
        ...previous,
        seenToken: currentProposalToken,
        superseded: addToken(previous.superseded, oldToken),
      }
      // Legacy/initial empty snapshots never establish an old proposal.
      if (!oldToken) return next
      // An unknown write keeps ownership of the page state until its
      // successful reread and explicit acknowledgement complete.
      if (previous.pending) return next
      if (previous.settled === oldToken) return next
      // A 409 already told the user this proposal was refused; once a fresh
      // proposal is shown it can be decided on its own identity.
      if (previous.conflicts.includes(oldToken)) return next
      // A background poll replaced the proposal while the page stayed open.
      // Do not carry a decision to the replacement; show what is now open.
      return {
        ...next,
        needsReview: currentProposalToken || null,
        error: currentProposalToken
          ? '提案已更新，请重新核对当前提案内容后再决定。'
          : '当前提案已失效或被处理，请核对最新正文与提案。',
        notice: null,
      }
    })
  }, [project, issue, currentProposalToken, store])

  // Confirmation qualification is derived from the detail currently supplied
  // for this same project + issue. It is never stored as a sticky unlock: if
  // that detail is no longer the one on screen (ticket switch, older read,
  // another ticket's read), the pending operation is protected again.
  const lastDetailRead = detailRead?.last
  const detailReadMatchesPending = (pending: PendingBodyState) =>
    !!project &&
    !!issue &&
    !!lastDetailRead &&
    lastDetailRead.project === project &&
    lastDetailRead.issue === issue &&
    lastDetailRead.seq > pending.baselineSeq
  const rereadReady = !!snapshot.pending && detailReadMatchesPending(snapshot.pending)

  // Share the workspace-wide action lock only while this component is mounted
  // and its own request is in flight. Switching away releases the other
  // ticket; returning while the request is still pending reacquires it.
  const busy = snapshot.busy
  const onBusyChangeRef = useRef(onActionBusyChange)
  onBusyChangeRef.current = onActionBusyChange
  useEffect(() => {
    if (!busy) return
    onBusyChangeRef.current(true)
    return () => { onBusyChangeRef.current(false) }
  }, [busy])

  const decideBody = async (accept: boolean) => {
    if (!project || !issue || !item?.proposal || actionBusy) return
    const before = store.snapshot(project, issue)
    if (before.busy || before.pending) return
    const token = proposalToken(item.proposal)
    const label = accept ? '采纳修改' : '拒绝修改'
    if (!token) {
      store.update(project, issue, (previous) => ({
        ...previous,
        notice: null,
        error: '当前提案缺少版本标识，无法确认决定对象。请刷新工单后再核对。',
      }))
      return
    }
    if (before.settled === token) {
      store.update(project, issue, (previous) => previous.notice ? { ...previous, notice: null } : previous)
      return
    }
    if (before.superseded.includes(token)) {
      store.update(project, issue, (previous) => ({
        ...previous,
        notice: null,
        error: previous.conflicts.includes(token) ? STALE_CONFLICT_MESSAGE : STALE_MESSAGE,
      }))
      return
    }
    if (before.needsReview === token) {
      store.update(project, issue, (previous) => ({
        ...previous,
        notice: null,
        error: '提案已更新或已失效，请重新核对当前提案后再决定。',
      }))
      return
    }
    const projectName = project
    const issueId = issue
    const requestId = newClientRef()
    store.update(projectName, issueId, (previous) => ({
      ...previous,
      busy: true,
      error: null,
      needsReview: null,
      notice: null,
    }))
    try {
      await apiPost('/api/issues/body', {
        project: projectName,
        issue: issueId,
        accept,
        digest: token,
        request_id: requestId,
      })
      store.update(projectName, issueId, (previous) => ({
        ...previous,
        busy: false,
        pending: null,
        settled: token,
        notice: accept
          ? '已采纳当前提案，正在更新工单正文与提案显示。'
          : '已拒绝当前提案，工单正文保持不变。',
      }))
      onRefresh()
    } catch (err) {
      const status = err instanceof ApiError ? err.status : 0
      const cause = err instanceof Error ? err.message : '操作失败'
      if (status === 409 && err instanceof ApiError && err.phase === 'body-applying') {
        // The Server refused because the proposal is still being written:
        // the write may already have landed and this same token is the
        // explicit recovery handle (confirm by read-back). Keep the token
        // decidable — never mark it superseded or conflicted here — and
        // tell the user to check the write result before deciding again.
        store.update(projectName, issueId, (previous) => ({
          ...previous,
          busy: false,
          error: `${label}未执行：提案正在写入，请重新读取工单核对写入结果；确认后仍可用当前提案继续决定。`,
        }))
        onRefresh()
      } else if (status === 409) {
        // The proposal the user saw moved or was handled. This old token is
        // permanently refused and never becomes decidable through an
        // acknowledgement, even if a later read returns the same snapshot.
        store.update(projectName, issueId, (previous) => ({
          ...previous,
          busy: false,
          pending: null,
          conflicts: addToken(previous.conflicts, token),
          superseded: addToken(previous.superseded, token),
          needsReview: null,
          error: `${label}未提交到新提案：提案已更新、已处理或已失效。请重新读取工单，核对当前提案后再决定。`,
        }))
        onRefresh()
      } else if (outcomeUnknown(err)) {
        // The write outcome is unknown. Keep the original request identity
        // visible and block another decision until this ticket's detail is
        // reread successfully after the write and the user checks it.
        const pending: PendingBodyState = {
          accept,
          requestId,
          token,
          baselineSeq: detailRead?.started() ?? 0,
        }
        store.update(projectName, issueId, (previous) => ({
          ...previous,
          busy: false,
          pending,
          error: `${label}结果未确认：${cause}。请重新读取工单并核对当前正文与提案；确认成功重读前不会解除保护，也不会自动重复写入。`,
        }))
        onRefresh()
      } else {
        store.update(projectName, issueId, (previous) => ({
          ...previous,
          busy: false,
          error: `${label}失败。${cause}`,
        }))
      }
    }
  }

  const acknowledgeBody = () => {
    if (!project || !issue) return
    const current = store.snapshot(project, issue)
    if (current.pending) {
      if (!detailReadMatchesPending(current.pending)) return
      const token = currentProposalTokenRef.current
      store.update(project, issue, (previous) => ({
        ...previous,
        pending: null,
        needsReview: null,
        // Clearing the pending write must not expose an older token that was
        // already superseded or refused while the write was unresolved.
        error: token && previous.superseded.includes(token)
          ? previous.conflicts.includes(token)
            ? STALE_CONFLICT_MESSAGE
            : STALE_MESSAGE
          : null,
        notice: null,
      }))
      return
    }
    if (!current.needsReview || current.needsReview !== currentProposalTokenRef.current) return
    store.update(project, issue, (previous) => ({
      ...previous,
      needsReview: null,
      error: null,
      notice: null,
    }))
  }

  const waitingForReread = !!snapshot.pending && !rereadReady
  const currentSuperseded = !!currentProposalToken && snapshot.superseded.includes(currentProposalToken)
  const currentConflict = !!currentProposalToken && snapshot.conflicts.includes(currentProposalToken)
  // A late snapshot showing a token the store already knows to be old stays
  // protected as stale, while the store keeps its latest proposal state so
  // the real current proposal can still be reviewed and decided on return.
  const staleSnapshot = currentSuperseded && snapshot.seenToken !== currentProposalToken && !snapshot.pending
  const acknowledge = snapshot.pending
    ? (rereadReady ? 'ready' : 'waiting-read')
    : !currentSuperseded && snapshot.needsReview && snapshot.needsReview === currentProposalToken
      ? 'ready'
      : null
  const blocked = !!currentProposalToken && (
    snapshot.busy ||
    actionBusy ||
    !!snapshot.pending ||
    snapshot.settled === currentProposalToken ||
    currentSuperseded ||
    snapshot.needsReview === currentProposalToken
  )

  return {
    busy: snapshot.busy || actionBusy,
    error: staleSnapshot
      ? currentConflict ? STALE_CONFLICT_MESSAGE : STALE_MESSAGE
      : snapshot.error,
    // A success message names the proposal that was decided. Hide it once
    // the snapshot moves to a different proposal or clears it, so an old
    // adoption is never read as approval of a new undecided proposal.
    notice: !staleSnapshot && snapshot.settled && snapshot.settled === currentProposalToken ? snapshot.notice : null,
    settled: snapshot.settled,
    decideBlocked: blocked,
    acknowledge,
    needsReread: waitingForReread || currentConflict,
    pending: snapshot.pending
      ? {
        accept: snapshot.pending.accept,
        requestId: snapshot.pending.requestId,
        refreshed: rereadReady,
      }
      : null,
    onDecide: (accept) => void decideBody(accept),
    onAcknowledge: acknowledgeBody,
    onRetryRead: onRefresh,
  }
}
