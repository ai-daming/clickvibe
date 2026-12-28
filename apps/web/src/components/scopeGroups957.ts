import type { ActiveScopeView, ConvView, DeskItemStateView, Item, ProposalItemView, StartGroupView, ScopeItemOutcomeView } from '../api/types'

// Issue #957: presentation helpers for the conversation's active multi-item
// scope and its appended per-start receipts. Display-only: everything shown
// here is a server fact from ConvView.active_scope / ConvView.start_groups;
// the client never infers a count, a success or a replacement.

export type ItemLookup = (project: string, issue: string) => Item | undefined

// Desk item state wording. `unknown` deliberately reads as unconfirmed, and
// a withdrawn item is a scope fact, never a creation failure.
const ITEM_STATE_LABELS: Record<DeskItemStateView, string> = {
  pending: '待开工',
  created: '已创建',
  reused: '已沿用',
  released: '已放行',
  'partially-released': '部分放行',
  blocked: '受阻',
  unknown: '结果未确认',
}

const GROUP_PHASE_LABELS: Record<StartGroupView['phase'], string> = {
  running: '执行中',
  done: '已完成',
  failed: '已中断',
}

export function itemStateLabel(state: DeskItemStateView) {
  return ITEM_STATE_LABELS[state] ?? state
}

export function groupPhaseLabel(phase: StartGroupView['phase']) {
  return GROUP_PHASE_LABELS[phase] ?? phase
}

// An item's duplicate choice is unresolved until the user either keeps the
// proposal as new or names the reuse target. The card text, the start gate
// and any other caller share this one predicate.
export function unresolvedDuplicate(item: Pick<ProposalItemView, 'duplicates' | 'decision' | 'reuse'>) {
  return (item.duplicates?.length ?? 0) > 0 &&
    item.decision !== 'new' && !(item.decision === 'reuse' && item.reuse)
}

// Counts mirror the Connector's own StartGroup facts with the display
// refinements the receipts need: a withdrawn item that was already created
// or reused keeps its confirmed receipt in the created/reused numbers (the
// issue exists), while release counts stay restricted to non-withdrawn
// items — withdrawal always excludes an item from release. An item without
// an actual issue ID never counts as created — model submission alone is
// not a receipt.
export function groupCounts(group: StartGroupView) {
  const live = group.items.filter((item) => !item.withdrawn)
  const receipted = group.items.filter((item) =>
    item.issue_id && ['created', 'reused', 'released'].includes(item.state))
  const created = receipted.filter((item) => !item.reused && item.state !== 'reused').length
  const reused = receipted.length - created
  const released = live.filter((item) => item.state === 'released').length
  const pending = live.filter((item) => item.state === 'pending').length
  const undetermined = live.filter((item) => item.state === 'unknown').length
  const blocked = live.filter((item) => item.state === 'blocked').length
  const withdrawn = group.items.length - live.length
  return { total: group.items.length, created, reused, released, pending, undetermined, blocked, withdrawn }
}

// Historical title bug guard: a previous group's local IDs can repeat in
// the current active scope, so a group title is never joined against the
// current scope. Resolution uses the durable title carried by the group's
// own receipt first, then the existing issue title by actual issue ID from
// the Workspace snapshot, and only then the group item's local fallback.
export function groupItemTitle(item: ScopeItemOutcomeView, project: string, itemFor?: ItemLookup): string | undefined {
  const durable = item.title?.trim()
  if (durable) return durable
  if (!item.issue_id || !itemFor) return undefined
  const issueTitle = itemFor(project, item.issue_id)?.issue.title?.trim()
  return issueTitle || undefined
}

// Human-readable identity of one item line: the durable/issue title when
// known, the actual issue ID kept verbatim once confirmed, and the
// technical local ID only as the last fallback.
export function itemIdentity(item: ScopeItemOutcomeView, title?: string) {
  if (title) return item.issue_id ? `${title}（#${item.issue_id}）` : title
  if (item.issue_id) return `#${item.issue_id}`
  return item.local_id
}

// Counts summary line of one group, only naming the numbers that exist —
// except on an interruption, where the release count is shown even at zero
// so the stopped-short state names exactly what did and did not happen.
export function groupCountsText(group: StartGroupView) {
  const c = groupCounts(group)
  const parts: string[] = [`共 ${c.total} 项`, `已建 ${c.created + c.reused}`, `新建 ${c.created}`]
  if (c.reused) parts.push(`沿用 ${c.reused}`)
  parts.push(`已放行 ${c.released}`)
  if (c.pending) parts.push(`待开工 ${c.pending}`)
  if (c.blocked) parts.push(`受阻 ${c.blocked}`)
  if (c.undetermined) parts.push(`结果未确认 ${c.undetermined}`)
  if (c.withdrawn) parts.push(`已撤回 ${c.withdrawn}（不放行）`)
  return parts.join(' · ')
}

export function scopeItemCount(active: ActiveScopeView) {
  return active.scope.items.length
}

// The exact start capability the Connector authorizes: the durable active
// scope is present, not paused, and its round token is still the
// conversation's live DevRound token (the same fact StartDevelopment
// verifies). Without that token neither start nor retry is executable.
export function authorizedStartRound(conv: Pick<ConvView, 'active_scope' | 'dev_round'>): string | undefined {
  const active = conv.active_scope
  if (!active || active.paused) return undefined
  if (!conv.dev_round || conv.dev_round !== active.round) return undefined
  return active.round
}
