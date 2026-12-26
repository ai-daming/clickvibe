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

// The conversation's server-verified associated issues (#952), falling back
// to the legacy single issue_id. The single authoritative source for
// project+issue addressing across the work groups, the todos rail and the
// direct/legacy ticket entries — the client never infers an association.
export function associatedIssues(conv: ConvView): string[] {
  if (conv.issues && conv.issues.length > 0) return conv.issues.map((linked) => linked.id)
  return conv.issue_id ? [conv.issue_id] : []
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
  const refs: ConversationIssue[] = associatedIssues(conv).map((id) => ({ id }))
  // The legacy first issue always leads; verified associations beyond it
  // follow in the order the server recorded them.
  const ordered = conv.issue_id && !refs.some((r) => r.id === conv.issue_id)
    ? [{ id: conv.issue_id }, ...refs]
    : refs
  const seen = new Set<string>()
  const groups: WorkGroup[] = []
  for (const ref of ordered) {
    if (!ref?.id || seen.has(ref.id)) continue
    seen.add(ref.id)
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
