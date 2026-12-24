import type { HistoryOutcome, Item } from '../../api/types'

// Pure derivations for the #843 list scopes (开放 / 历史 / 全部). The history
// scope reads only GET /api/items/history records; the 全部 scope merges the
// current open list with the loaded history pages, deduplicated by
// project + issue id with the open record preferred. The default open scope,
// the server-side ignore rules and the to-do statistics are never fed
// history records.

export type ListScopeKind = 'open' | 'history' | 'all'

export const listScopeOptions: { value: ListScopeKind; label: string }[] = [
  { value: 'open', label: '开放' },
  { value: 'history', label: '历史' },
  { value: 'all', label: '全部' },
]

const OUTCOME_LABEL: Record<HistoryOutcome, string> = {
  delivered: '已交付',
  closed: '已关闭',
  cancelled: '已取消',
}

/** Evidence-backed terminal label; null when the record has no verified
 *  outcome and the row keeps its existing status label. */
export function outcomeLabel(outcome: HistoryOutcome | undefined): string | null {
  return outcome ? OUTCOME_LABEL[outcome] ?? outcome : null
}

/** Terminal badges stay visually quiet: delivered is positive, closed and
 *  cancelled are neutral. */
export function outcomeBadgeClass(outcome: HistoryOutcome | undefined): string {
  return outcome === 'delivered' ? 'bg-ok/10 text-ok' : 'bg-inkMuted/10 text-inkMuted'
}

/** Badge phase override for a terminal record: delivered keeps the positive
 *  marker, closed and cancelled render the muted one. */
export function outcomeBadgePhase(outcome: HistoryOutcome | undefined): 'delivered' | 'stalled' | null {
  if (!outcome) return null
  return outcome === 'delivered' ? 'delivered' : 'stalled'
}

/** One issue's identity across scopes: project + issue id. The same number
 *  in another project is a different record and is never merged. */
export function historyKey(it: Item): string {
  return `${it.project}#${it.issue.id}`
}

/** Keep the first occurrence per project+issue id: earlier pages and the
 *  open list win over later duplicates of the same record. */
export function dedupeByIssue(items: Item[]): Item[] {
  const seen = new Set<string>()
  const kept: Item[] = []
  for (const it of items) {
    const key = historyKey(it)
    if (seen.has(key)) continue
    seen.add(key)
    kept.push(it)
  }
  return kept
}

/** 全部 scope: the open list first, then history records not already open.
 *  Never mutates either input, so the open list stays the single source for
 *  to-do counts and the dependency graph. */
export function mergeAllScope(open: Item[], history: Item[]): Item[] {
  return dedupeByIssue([...open, ...history])
}

/** Scope-local search: match by issue number (with or without #) or title,
 *  case-insensitively, over exactly the records the scope has loaded. */
export function matchesNeedle(it: Item, needle: string): boolean {
  if (!needle) return true
  return it.issue.id.includes(needle) || it.issue.title.toLowerCase().includes(needle)
}
