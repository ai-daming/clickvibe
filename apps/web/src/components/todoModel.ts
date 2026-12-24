import type { Item } from '../api/types'

// Issue #839: single classification model behind the 「待我处理」 page and
// the sidebar badge. A ticket needs the user only when it carries a Lead
// question, a delivery approval or a body proposal. Automatic waits
// (wait_kind: CI checks, retries), queued work and terminal/already-handled
// tickets never count. ProjectNav's `pending` derives from this model, so
// the badge and the page share one source of truth.

export type TodoKind = 'ask' | 'approval' | 'proposal'

export const todoTabLabel: Record<TodoKind, string> = {
  ask: '待答复',
  approval: '待审批',
  proposal: '正文提案',
}

export const todoActionLabel: Record<TodoKind, string> = {
  ask: '答复',
  approval: '查看审批',
  proposal: '核对正文',
}

// Server-side automatic waits keep the interrupted hold beneath them; they
// still never ask the human. Queue verification and closed/cancelled work
// are likewise not a pending decision even if an old field is still present.
const NOT_PENDING_STATUS = new Set(['queue', 'queued', 'closed', 'cancelled'])

function isAutoWait(item: Item): boolean {
  return typeof item.wait_kind === 'string' && item.wait_kind.trim() !== ''
}

// Zero or more categories per item. Status is authoritative for a pending
// approval (older records may omit item.approval); a question is either an
// explicit needs_input status or a live QuestionID on any status. Categories
// are independent so a ticket can be both, e.g. a proposal plus an approval.
export function todoKinds(item: Item): TodoKind[] {
  if (isAutoWait(item) || item.issue.closed || NOT_PENDING_STATUS.has(item.status)) return []
  const kinds: TodoKind[] = []
  if (item.status === 'needs_input' || item.question_id) kinds.push('ask')
  if (item.status === 'approval' || !!item.approval) kinds.push('approval')
  if (item.proposal) kinds.push('proposal')
  return kinds
}

export function isTodoPending(item: Item): boolean {
  return todoKinds(item).length > 0
}

export interface TodoEntry {
  item: Item
  kinds: TodoKind[]
}

// One entry per project+issue id: repeated rows never inflate a tab count or
// the sidebar total, and cross-project same-number tickets stay distinct.
export function todoEntries(items: Item[]): TodoEntry[] {
  const seen = new Set<string>()
  const entries: TodoEntry[] = []
  for (const item of items) {
    const kinds = todoKinds(item)
    if (!kinds.length) continue
    const key = `${item.project}#${item.issue.id}`
    if (seen.has(key)) continue
    seen.add(key)
    entries.push({ item, kinds })
  }
  return entries
}

export function todoTotal(items: Item[]): number {
  return todoEntries(items).length
}

function compact(text: unknown): string {
  return typeof text === 'string' ? text.replace(/\s+/g, ' ').trim() : ''
}

function firstLine(text: unknown): string {
  if (typeof text !== 'string') return ''
  for (const line of text.split(/\r?\n/)) {
    const value = compact(line)
    if (value) return value
  }
  return ''
}

// One-line summary per category, read only from fields the contract
// carries; when the field is missing the placeholder says so explicitly
// instead of fabricating content.
export function todoSummary(item: Item, kind: TodoKind): string {
  if (kind === 'ask') {
    const question = compact(item.detail) || compact(item.progress?.pulse)
    return question || '问题内容未随工单返回，进入工单查看'
  }
  if (kind === 'approval') {
    const candidate = compact(item.pr?.head) || compact(item.pr?.branch)
    const reason = compact(item.approval?.reason) || compact(item.approval?.delivery_summary)
    const parts = [candidate ? `候选 ${candidate}` : '', reason].filter(Boolean)
    return parts.join(' · ') || '候选与审批原因未随工单返回，进入工单查看审批'
  }
  const proposal = item.proposal
  if (!proposal) return '提案内容未随工单返回，进入工单查看'
  const title = compact(proposal.title)
  const body = firstLine(proposal.body) || firstLine(proposal.reason)
  const parts = [title, body].filter(Boolean)
  return parts.join(' · ') || '提案内容未随工单返回，进入工单查看'
}
