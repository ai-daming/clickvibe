import type { ActiveScopeView, DeskItemStateView, StartGroupView } from '../api/types'

// Issue #957: presentation helpers for the conversation's active multi-item
// scope and its appended per-start receipts. Display-only: everything shown
// here is a server fact from ConvView.active_scope / ConvView.start_groups;
// the client never infers a count, a success or a replacement.

// Desk item state wording. `unknown` deliberately reads as unconfirmed, and
// a withdrawn item is a scope fact, never a creation failure.
const ITEM_STATE_LABELS: Record<DeskItemStateView, string> = {
  pending: '等待执行',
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

// Counts mirror the Connector's own StartGroup counters: a withdrawn item
// is excluded from created/released numbers, and an item without an actual
// issue ID never counts as created — model submission alone is not a
// receipt.
export function groupCounts(group: StartGroupView) {
  const live = group.items.filter((item) => !item.withdrawn)
  const created = live.filter((item) =>
    item.issue_id && ['created', 'reused', 'released'].includes(item.state)).length
  const released = live.filter((item) => item.state === 'released').length
  const pending = live.filter((item) => item.state === 'pending').length
  const undetermined = live.filter((item) => item.state === 'unknown').length
  const blocked = live.filter((item) => item.state === 'blocked').length
  const withdrawn = group.items.length - live.length
  return { total: group.items.length, created, released, pending, undetermined, blocked, withdrawn }
}

// Counts summary line of one group, only naming the numbers that exist.
export function groupCountsText(group: StartGroupView) {
  const c = groupCounts(group)
  const parts: string[] = [`共 ${c.total} 项`, `已建/沿用 ${c.created}`]
  if (c.released) parts.push(`已放行 ${c.released}`)
  if (c.pending) parts.push(`等待执行 ${c.pending}`)
  if (c.blocked) parts.push(`受阻 ${c.blocked}`)
  if (c.undetermined) parts.push(`结果未确认 ${c.undetermined}`)
  if (c.withdrawn) parts.push(`已撤回 ${c.withdrawn}`)
  return parts.join(' · ')
}

export function scopeItemCount(active: ActiveScopeView) {
  return active.scope.items.length
}

// A start entry is offered only for an unpaused active scope; the exact
// round token the Connector issued binds the click, exactly like the
// legacy single-item button.
export function scopeStartable(active: ActiveScopeView | undefined): boolean {
  return !!active && !active.paused
}
