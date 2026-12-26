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

// Issue #977: the 历史 scope's outcome filter. '' clears the filter and lists
// all three terminal states exactly as the unfiltered contract returns; the
// three values reuse the existing evidence-backed terminal outcomes. The
// 开放 and 全部 scopes never see this filter (开放 keeps its status filter,
// 全部 keeps its merged unfiltered behavior).
export type HistoryOutcomeFilter = HistoryOutcome | ''

export const historyOutcomeOptions: { value: HistoryOutcomeFilter; label: string }[] = [
  { value: '', label: '全部状态' },
  { value: 'delivered', label: '已交付' },
  { value: 'closed', label: '已关闭' },
  { value: 'cancelled', label: '已取消' },
]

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

/** Evidence-backed terminal marker present on a record (#843). Terminal
 *  records (including merged 全部 entries that carry a history outcome over)
 *  never offer execution actions. */
export function isTerminalItem(it: Item): boolean {
  return !!it.outcome
}

/** 全部 scope: the open list first, then history records not already open.
 *  Never mutates either input, so the open list stays the single source for
 *  to-do counts and the dependency graph. When the open host record and a
 *  history record share a project+issue id, the open record wins the row but
 *  the history record's verified terminal outcome is carried over, so the
 *  merged entry keeps the evidence-backed badge and stays execution-free. */
export function mergeAllScope(open: Item[], history: Item[]): Item[] {
  const outcomes = new Map<string, HistoryOutcome>()
  for (const it of history) {
    if (it.outcome && !outcomes.has(historyKey(it))) outcomes.set(historyKey(it), it.outcome)
  }
  const openWins = dedupeByIssue([...open, ...history])
  return openWins.map((it) => {
    const carried = outcomes.get(historyKey(it))
    return carried && !it.outcome ? { ...it, outcome: carried } : it
  })
}

/** Scope-local search: match by issue number (with or without #) or title,
 *  case-insensitively, over exactly the records the scope has loaded. */
export function matchesNeedle(it: Item, needle: string): boolean {
  if (!needle) return true
  return it.issue.id.includes(needle) || it.issue.title.toLowerCase().includes(needle)
}
