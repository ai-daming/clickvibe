import type { ConvView, Item, Message } from '../api/types'
import { statusText } from '../lib/derive'
import { interventionKinds, liveQuestionId, verifiedQuestion } from '../lib/intervention'
import { outcomeLabel } from './ops/historyModel'
import { BLOCKED_BADGE, blockedKind, dependencyReason, waitNextLabel, waitNextText } from './ops/overviewModel'

export function scopedChatItem(conv: ConvView, item?: Item): Item | undefined {
  return item?.project === conv.project && item.issue.id === conv.issue_id ? item : undefined
}

export function isReviewing(item?: Item): boolean {
  return item?.status === 'running' && (
    item.progress?.stage === '独立审查中' ||
    (item.progress?.members ?? []).some((member) => member.role === 'reviewer' && member.state === 'running')
  )
}

// #843: the detail's user-visible status prefers the evidence-backed
// terminal outcome whenever the record carries one — delivered only on real
// completion evidence, closed and cancelled shown for what they are. Legacy
// records without an outcome keep a determinable state only: a closed
// issue with a merged PR is still just 已关闭, never a guessed 已交付.
export function chatIssueStatus(item?: Item): string {
  if (!item) return '状态待确认'
  const outcome = outcomeLabel(item.outcome)
  if (outcome) return outcome
  const blocked = blockedKind(item)
  if (blocked) return BLOCKED_BADGE[blocked]
  if (item.status === 'queue') return '等待合入'
  if (item.status === 'needs_input') {
    // #1006/F1: the shared classification decides — a verified question is
    // 等待你答复, an execution failure names itself, anything else (including
    // a handback whose question_id is only the hold identity) stays a human
    // decision to confirm. Same judgement as todo page and ticket list.
    if (currentQuestion(item)) return '等待你答复'
    return resultTitle(item) || '待人工确认'
  }
  // A live Lead question on a running desk keeps the running status, but the
  // shared classification still means the user owes an answer; an automatic
  // wait never does.
  if (item.status === 'running' && interventionKinds(item).includes('ask')) return '等待你答复'
  // #843: a merged PR on a closed issue is not delivery evidence on its
  // own; the record stays 已关闭 unless an outcome says otherwise.
  return statusText(item.status) || '状态待确认'
}

// The waiting instance identity the Server binds this item's current hold
// to: the verified result's wait identity, otherwise the live Lead
// question ID. An empty string means no current wait identity, which is
// distinct from an older server that ignores expected_wait_id entirely.
export function itemWaitId(item?: Item): string {
  return item?.result?.wait_id || item?.question_id || ''
}

// The concrete question the user is being asked, only when the Server
// confirmed both the question text and that this is a real question — the
// shared verifiedQuestion (#1006/F1). An unclassified or failed result never
// invents a business question from free-form detail text.
export function currentQuestion(item?: Item): string {
  return item ? verifiedQuestion(item) : ''
}

// The verified current question text for a detail read: prefer the structured
// result.question; for a live running Lead question whose text came through
// Discussion bound to Item.question_id (the matching Lead message, or the
// Discussion-populated item.detail for that same identity), use that verified
// text. Never invents text from an unbound detail or a stale wait.
export function currentQuestionText(item?: Item, messages: Message[] = []): string {
  if (!item) return ''
  const structured = verifiedQuestion(item)
  const liveId = item.status === 'running' ? liveQuestionId(item) : ''
  if (structured && (!liveId || !item.result?.wait_id || item.result.wait_id === liveId)) return structured
  if (!liveId) return structured
  const bound = messages.find(
    (message) => message.role === 'lead' && message.request_id === liveId && message.text.trim() !== '',
  )
  if (bound) return bound.text.trim()
  // Item() clears Detail for a live question; Discussion fills it from the
  // Lead comment bound to QuestionID, so a non-empty value here is identity-bound.
  return item.detail?.trim() || ''
}

function resultTitle(item: Item): string {
  if (item.result?.kind === 'failed') return '执行失败'
  return ''
}

// The structured result fact's explanation, preserving the no_changes meaning
// as a reason while the status itself names the human confirmation still needed.
function resultReason(item: Item): string {
  const detail = item.result?.detail || item.detail || ''
  if (item.result?.kind !== 'no_changes') return detail
  if (!detail) return '无需改动'
  return detail.includes('无需改动') ? detail : `无需改动：${detail}`
}

export function canResumeItem(item?: Item): boolean {
  return !!item && !item.issue.closed && ['paused', 'needs_input'].includes(item.status)
}

export function issueNotice(item?: Item, messages: Message[] = []) {
  if (!item) return null
  const { status } = item
  const question = currentQuestionText(item, messages)
  const reason = resultReason(item)
  const resume = canResumeItem(item) ? '可在工单操作中选择恢复。' : ''
  if (question) {
    return {
      question,
      title: status === 'needs_input' ? '团队已交回工单' : 'Lead 有问题需要答复',
      detail: reason === question ? '' : reason,
      next: status === 'needs_input'
        ? `答复后等待领取。${resume}`
        : '答复将写入工单评论，并交给当前 Lead。',
    }
  }
  if (status === 'blocked' && (item.wait_kind || item.waiting_for?.length)) {
    const time = waitNextText(item)
    return {
      title: chatIssueStatus(item),
      detail: item.detail || dependencyReason(item),
      next: [time && `${waitNextLabel(item)} ${time}。`, '系统会在条件满足后继续，留言只记录在工单中。'].filter(Boolean).join(' '),
    }
  }
  const result = resultTitle(item)
  if (status === 'paused') {
    return {
      title: '工单已暂停',
      detail: [
        item.detail,
        [result, reason !== item.detail && reason].filter(Boolean).join(' · '),
      ].filter(Boolean).join(' '),
      next: resume ? '留言不会恢复工单。选择恢复后，工单将重新进入执行流程。' : '',
    }
  }
  if (status === 'needs_input') {
    return {
      title: result || '待人工确认',
      detail: reason || '当前记录缺少具体说明。',
      next: resume ? '可在工单操作中恢复，或提交说明并等待团队重新领取。' : '',
    }
  }
  if (status === 'running' && interventionKinds(item).includes('ask')) {
    return {
      title: '等待事项待核对',
      detail: '暂未读到具体问题。请刷新工单或查看讨论记录。',
    }
  }
  if (result) return { title: result, detail: reason }
  return null
}

// The Server binds a body decision to the current proposal's own ID, never
// to the issue digest the proposal was written against. Legacy proposals
// without an ID cannot be decided safely through this entry; do not fall
// back to Digest, which would only look like a token while being refused or,
// worse, bind to a different fact.
export function proposalToken(proposal?: { id?: string } | null): string {
  return proposal?.id?.trim() ?? ''
}

// A successful read of one ticket's detail, tagged with the identity and the
// sequence assigned when that read started. Workspace hands this to the body
// decision so an old poll or another ticket can never satisfy the post-write
// reread requirement.
export interface DetailReadSignal {
  project: string
  issue: string
  seq: number
}

export interface DetailReadTracker {
  started: () => number
  last: DetailReadSignal | null
}
