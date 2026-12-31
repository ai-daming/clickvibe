import type { ConvView, ConversationIssue, Item } from '../api/types'
import { turnOf } from '../lib/derive'
import { todoKinds, todoTabLabel } from './todoModel'

// Issue #953: one entry per work-start group of a conversation. The groups
// are the conversation's own server-verified associations (#952), legacy
// first issue included. Display-only: the client never infers an
// association, and a group without a desk fact says so instead of guessing
// a status.
export interface WorkGroup {
  issue: string
  title?: string
  item?: Item
  statusLabel: string
  /** Pending user actions on that ticket (待答复 / 待审批 / 正文提案). */
  todos: string[]
}

// #1145: every ticket the conversation produced or reused — the verified
// associations (conv.issues) plus the legacy issue_id, deduped by id, the
// legacy entry first. Read-only facts only; navigation never creates an
// association. A duplicate keeps the richest metadata (url/at) across the
// legacy and verified entries for the same id. This is the single
// authoritative list for the header, the rail, the list rows and the
// work-start groups/todos.
export function conversationIssueRecords(conv: Pick<ConvView, 'issue_id' | 'issues'>): ConversationIssue[] {
  const byId = new Map<string, ConversationIssue>()
  const push = (linked: ConversationIssue) => {
    if (!linked?.id) return
    const existing = byId.get(linked.id)
    byId.set(
      linked.id,
      existing ? { ...existing, url: existing.url ?? linked.url, at: existing.at ?? linked.at } : linked,
    )
  }
  if (conv.issue_id) push({ id: conv.issue_id })
  for (const linked of conv.issues ?? []) push(linked)
  return [...byId.values()]
}

// The conversation's server-verified associated issues (#952), falling back
// to the legacy single issue_id. The single authoritative source for
// project+issue addressing across the work groups, the todos rail and the
// direct/legacy ticket entries — the client never infers an association.
export function associatedIssues(conv: ConvView): string[] {
  return conversationIssueRecords(conv).map((linked) => linked.id)
}

// The status wording of one group: the desk item is authoritative when the
// conversation's associations reach beyond the snapshot's own issue_id, so
// groups of other tickets never read as the conversation's own phase.
function groupStatus(conv: ConvView, groupIssue: string, item?: Item): string {
  if (item) return turnOf(conv, item).label
  if (conv.issue_id === groupIssue) return conv.archived_at ? '已归档' : '已绑定工单'
  return '状态未知'
}

export function workGroups(
  conv: ConvView,
  itemFor: (project: string, issue: string) => Item | undefined,
): WorkGroup[] {
  const ordered = conversationIssueRecords(conv)
  const groups: WorkGroup[] = []
  for (const ref of ordered) {
    if (!ref?.id) continue
    const item = itemFor(conv.project, ref.id)
    groups.push({
      issue: ref.id,
      title: item?.issue.title,
      item,
      statusLabel: groupStatus(conv, ref.id, item),
      todos: item ? todoKinds(item).map((kind) => todoTabLabel[kind]) : [],
    })
  }
  return groups
}
