import { useEffect, useRef, useState } from 'react'
import { ApiError, apiPost } from '../api/client'
import type { Item } from '../api/types'
import { newClientRef } from '../lib/attachments'
import { outcomeUnknown } from '../lib/writeintent'
import type { BodyDecisionView } from './ChatIssueBody'
import { proposalToken, type DetailReadTracker } from './chatIssueState'

interface Options {
  item?: Item
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onRefresh: () => void
  detailRead?: DetailReadTracker
}

interface PendingBodyState {
  accept: boolean
  requestId: string
  token: string
  /** Latest detail-read sequence already started when the write failed. */
  baselineSeq: number
  /** A successful read of this ticket's detail started after baselineSeq. */
  refreshed: boolean
}

// Owns the explicit body-proposal decision: binding to the current proposal
// id, never replaying a decision on a replacement, and keeping the original
// request identity visible when the write outcome is unknown. A stale 409
// token stays locked for the life of the view, and an unknown outcome stays
// locked until this ticket's detail has actually been reread successfully
// after the write and the user confirms they checked it.
export function useBodyDecision({ item, actionBusy, onActionBusyChange, onRefresh, detailRead }: Options): BodyDecisionView {
  const [bodyBusy, setBodyBusy] = useState(false)
  const [bodyError, setBodyError] = useState<string | null>(null)
  const [bodyNotice, setBodyNotice] = useState<string | null>(null)
  const [bodySettled, setBodySettled] = useState<string | null>(null)
  const [bodyNeedsReview, setBodyNeedsReview] = useState<string | null>(null)
  const [pendingBody, setPendingBody] = useState<PendingBodyState | null>(null)
  const [, setBlockVersion] = useState(0)
  const bodySending = useRef(false)
  const currentProposalToken = proposalToken(item?.proposal)
  const previousProposalToken = useRef(currentProposalToken)
  const pendingBodyRef = useRef(pendingBody)
  pendingBodyRef.current = pendingBody
  const settledBodyRef = useRef(bodySettled)
  settledBodyRef.current = bodySettled
  // Tokens learned to be old in this view (replaced while open or refused
  // with 409). They can never be decided again, even if a stale snapshot or
  // a later reread shows the same token.
  const supersededTokens = useRef<Set<string>>(new Set())
  const conflictTokens = useRef<Set<string>>(new Set())
  const markSuperseded = (token: string) => {
    if (!token) return
    supersededTokens.current.add(token)
    setBlockVersion((v) => v + 1)
  }

  useEffect(() => {
    const previous = previousProposalToken.current
    previousProposalToken.current = currentProposalToken
    if (!previous || previous === currentProposalToken) return
    markSuperseded(previous)
    // An unknown write keeps ownership of the page state until its
    // successful reread and explicit acknowledgement complete.
    if (pendingBodyRef.current) return
    if (settledBodyRef.current === previous) return
    // A 409 already told the user this proposal was refused; once a fresh
    // proposal is shown it can be decided on its own identity.
    if (conflictTokens.current.has(previous)) return
    // A stale poll or late reread brought back a token already known to be
    // old. Never present an acknowledgement path for an older version.
    if (currentProposalToken && supersededTokens.current.has(currentProposalToken)) {
      setBodyNeedsReview(null)
      setBodyError(conflictTokens.current.has(currentProposalToken)
        ? '该提案是已被服务端判为过期的旧版本，不能通过确认解锁。请重新读取工单并核对当前提案。'
        : '提案已更新或已失效，请重新核对当前提案后再决定。')
      setBodyNotice(null)
      return
    }
    // A background poll replaced the proposal while the page stayed open.
    // Do not carry a decision to the replacement; show what is now open.
    setBodyNeedsReview(currentProposalToken || null)
    setBodyError(currentProposalToken
      ? '提案已更新，请重新核对当前提案内容后再决定。'
      : '当前提案已失效或被处理，请核对最新正文与提案。')
    setBodyNotice(null)
  }, [currentProposalToken])

  const lastDetailRead = detailRead?.last
  useEffect(() => {
    const pending = pendingBodyRef.current
    if (!pending || pending.refreshed || !item || !lastDetailRead) return
    if (lastDetailRead.project !== item.project || lastDetailRead.issue !== item.issue.id) return
    if (lastDetailRead.seq <= pending.baselineSeq) return
    const next = { ...pending, refreshed: true }
    pendingBodyRef.current = next
    setPendingBody(next)
  }, [lastDetailRead, item?.project, item?.issue.id, pendingBody])

  const decideBody = async (accept: boolean) => {
    if (!item?.proposal || bodySending.current || actionBusy || pendingBodyRef.current || bodyBusy) return
    const token = proposalToken(item.proposal)
    const label = accept ? '采纳修改' : '拒绝修改'
    setBodyNotice(null)
    if (!token) {
      setBodyError('当前提案缺少版本标识，无法确认决定对象。请刷新工单后再核对。')
      return
    }
    if (settledBodyRef.current === token) return
    if (supersededTokens.current.has(token)) {
      setBodyError(conflictTokens.current.has(token)
        ? '该提案是已被服务端判为过期的旧版本，不能通过确认解锁。请重新读取工单并核对当前提案。'
        : '提案已更新或已失效，请重新核对当前提案后再决定。')
      return
    }
    if (bodyNeedsReview === token) {
      setBodyError('提案已更新或已失效，请重新核对当前提案后再决定。')
      return
    }
    const project = item.project
    const issueId = item.issue.id
    const requestId = newClientRef()
    bodySending.current = true
    setBodyBusy(true)
    setBodyError(null)
    setBodyNeedsReview(null)
    onActionBusyChange(true)
    try {
      await apiPost('/api/issues/body', {
        project,
        issue: issueId,
        accept,
        digest: token,
        request_id: requestId,
      })
      pendingBodyRef.current = null
      setPendingBody(null)
      settledBodyRef.current = token
      setBodySettled(token)
      setBodyNotice(accept
        ? '已采纳当前提案，正在更新工单正文与提案显示。'
        : '已拒绝当前提案，工单正文保持不变。')
      onRefresh()
    } catch (err) {
      const status = err instanceof ApiError ? err.status : 0
      const cause = err instanceof Error ? err.message : '操作失败'
      if (status === 409) {
        // The proposal the user saw moved or was handled. This old token is
        // permanently refused and never becomes decidable through an
        // acknowledgement, even if a later read returns the same snapshot.
        conflictTokens.current.add(token)
        markSuperseded(token)
        setBodyNeedsReview(null)
        setBodyError(`${label}未提交到新提案：提案已更新、已处理或已失效。请重新读取工单，核对当前提案后再决定。`)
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
          refreshed: false,
        }
        pendingBodyRef.current = pending
        setPendingBody(pending)
        setBodyError(`${label}结果未确认：${cause}。请重新读取工单并核对当前正文与提案；确认成功重读前不会解除保护，也不会自动重复写入。`)
        onRefresh()
      } else {
        setBodyError(`${label}失败。${cause}`)
      }
    } finally {
      bodySending.current = false
      setBodyBusy(false)
      onActionBusyChange(false)
    }
  }

  const acknowledgeBody = () => {
    const pending = pendingBodyRef.current
    if (pending) {
      if (!pending.refreshed) return
      pendingBodyRef.current = null
      setPendingBody(null)
      setBodyNeedsReview(null)
      // Clearing the pending write must not expose an older token that was
      // already superseded or refused while the write was unresolved.
      const token = proposalToken(item?.proposal)
      setBodyError(token && supersededTokens.current.has(token)
        ? conflictTokens.current.has(token)
          ? '该提案是已被服务端判为过期的旧版本，不能通过确认解锁。请重新读取工单并核对当前提案。'
          : '提案已更新或已失效，请重新核对当前提案后再决定。'
        : null)
      setBodyNotice(null)
      return
    }
    if (!bodyNeedsReview || bodyNeedsReview !== currentProposalToken) return
    setBodyNeedsReview(null)
    setBodyError(null)
    setBodyNotice(null)
  }

  const waitingForReread = !!pendingBody && !pendingBody.refreshed
  const currentSuperseded = !!currentProposalToken && supersededTokens.current.has(currentProposalToken)
  const acknowledge = pendingBody
    ? (pendingBody.refreshed ? 'ready' : 'waiting-read')
    : !currentSuperseded && bodyNeedsReview && bodyNeedsReview === currentProposalToken ? 'ready' : null
  const currentConflict = !!currentProposalToken && conflictTokens.current.has(currentProposalToken)
  const blocked = !!currentProposalToken && (
    bodyBusy ||
    actionBusy ||
    !!pendingBody ||
    bodySettled === currentProposalToken ||
    currentSuperseded ||
    bodyNeedsReview === currentProposalToken
  )

  return {
    busy: bodyBusy || actionBusy,
    error: bodyError,
    // A success message names the proposal that was decided. Hide it once
    // the snapshot moves to a different proposal or clears it, so an old
    // adoption is never read as approval of a new undecided proposal.
    notice: bodySettled && bodySettled === currentProposalToken ? bodyNotice : null,
    settled: bodySettled,
    decideBlocked: blocked,
    acknowledge,
    needsReread: waitingForReread || currentConflict,
    pending: pendingBody
      ? { accept: pendingBody.accept, requestId: pendingBody.requestId, refreshed: pendingBody.refreshed }
      : null,
    onDecide: (accept) => void decideBody(accept),
    onAcknowledge: acknowledgeBody,
    onRetryRead: onRefresh,
  }
}
