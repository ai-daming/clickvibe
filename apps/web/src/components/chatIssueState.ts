import type { ConvView, Item } from '../api/types'
import { statusText } from '../lib/derive'
import { outcomeLabel } from './ops/historyModel'
import { BLOCKED_BADGE, blockedKind } from './ops/overviewModel'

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
  return statusText(item.status) || '状态待确认'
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
