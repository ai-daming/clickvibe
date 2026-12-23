import { useEffect, useRef, useState } from 'react'
import { ApiError, apiPost } from '../api/client'
import type { Item } from '../api/types'
import { newClientRef } from '../lib/attachments'
import { outcomeUnknown } from '../lib/writeintent'
import type { BodyDecisionView, PendingBodyDecision } from './ChatIssueBody'
import { proposalToken } from './chatIssueState'

interface Options {
  item?: Item
  actionBusy: boolean
  onActionBusyChange: (busy: boolean) => void
  onRefresh: () => void
}

// Owns the explicit body-proposal decision: binding to the current proposal
// id, never replaying a decision on a replacement, and keeping the original
// request identity visible when the write outcome is unknown.
export function useBodyDecision({ item, actionBusy, onActionBusyChange, onRefresh }: Options): BodyDecisionView {
  const [bodyBusy, setBodyBusy] = useState(false)
  const [bodyError, setBodyError] = useState<string | null>(null)
  const [bodyNotice, setBodyNotice] = useState<string | null>(null)
  const [bodyStale, setBodyStale] = useState<string | null>(null)
  const [bodySettled, setBodySettled] = useState<string | null>(null)
  const [bodyNeedsReview, setBodyNeedsReview] = useState<string | null>(null)
  const [pendingBody, setPendingBody] = useState<PendingBodyDecision | null>(null)
  const bodySending = useRef(false)
  const currentProposalToken = proposalToken(item?.proposal)
  const previousProposalToken = useRef(currentProposalToken)
  const pendingBodyRef = useRef(pendingBody)
  pendingBodyRef.current = pendingBody
  const settledBodyRef = useRef(bodySettled)
  settledBodyRef.current = bodySettled
  const staleBodyRef = useRef(bodyStale)
  staleBodyRef.current = bodyStale

  useEffect(() => {
    const previous = previousProposalToken.current
    previousProposalToken.current = currentProposalToken
    if (!previous || previous === currentProposalToken) return
    // A background poll replaced the proposal while the page stayed open.
    // Do not carry a decision to the replacement; show what is now open.
    if (pendingBodyRef.current || settledBodyRef.current === previous || staleBodyRef.current === previous) return
    staleBodyRef.current = previous
    setBodyStale(previous)
    setBodyNeedsReview(currentProposalToken || null)
    setBodyError(currentProposalToken
      ? '提案已更新，请重新核对当前提案内容后再决定。'
      : '当前提案已失效或被处理，请核对最新正文与提案。')
    setBodyNotice(null)
  }, [currentProposalToken])

  const decideBody = async (accept: boolean) => {
    if (!item?.proposal || bodySending.current || actionBusy || pendingBody) return
    const token = proposalToken(item.proposal)
    const label = accept ? '采纳修改' : '拒绝修改'
    setBodyNotice(null)
    if (!token) {
      setBodyError('当前提案缺少版本标识，无法确认决定对象。请刷新工单后再核对。')
      return
    }
    if (bodySettled === token) return
    if (bodyStale === token || bodyNeedsReview === token) {
      setBodyError('提案已更新或已失效，请重新核对当前提案后再决定。')
      return
    }
    const project = item.project
    const issueId = item.issue.id
    const requestId = newClientRef()
    bodySending.current = true
    setBodyBusy(true)
    setBodyError(null)
    staleBodyRef.current = null
    setBodyStale(null)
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
        // The proposal the user saw moved or was handled. Never retry the
        // old decision against whatever proposal is current after refresh.
        staleBodyRef.current = token
        setBodyStale(token)
        setBodyError(`${label}未提交到新提案：提案已更新、已处理或已失效。请重新读取工单，核对当前提案后再决定。`)
        onRefresh()
      } else if (outcomeUnknown(err)) {
        // The write outcome is unknown. Keep the original request identity
        // visible and block another decision until the user checks the issue.
        const pending = { accept, requestId, token }
        pendingBodyRef.current = pending
        setPendingBody(pending)
        setBodyError(`${label}结果未确认：${cause}。请重新读取工单并核对当前正文与提案，不会自动重复写入。`)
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
    pendingBodyRef.current = null
    setPendingBody(null)
    staleBodyRef.current = null
    setBodyStale(null)
    setBodyNeedsReview(null)
    setBodyError(null)
    setBodyNotice(null)
  }

  return {
    busy: bodyBusy || actionBusy,
    error: bodyError,
    // A success message names the proposal that was decided. Hide it once
    // the snapshot moves to a different proposal or clears it, so an old
    // adoption is never read as approval of a new undecided proposal.
    notice: bodySettled && bodySettled === currentProposalToken ? bodyNotice : null,
    stale: bodyStale,
    settled: bodySettled,
    needsReview: bodyNeedsReview,
    pending: pendingBody,
    onDecide: (accept) => void decideBody(accept),
    onAcknowledge: acknowledgeBody,
  }
}
