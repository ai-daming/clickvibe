import type { Item } from '../api/types'

// Issue #1006 / F1: ONE shared human-intervention classification, consumed
// by the 「待我处理」 desk and sidebar (todoModel), the ticket list and ops
// overview (overviewModel), conversation ordering/status (derive) and the
// ticket detail (chatIssueState). Every entry judges the same ticket from
// the same structured facts; none of them re-derives its own rules.

export type InterventionKind = 'failed' | 'ask' | 'approval' | 'proposal' | 'confirm'

/** A server-side automatic wait (CI checks, backoff retries and the hold
 *  beneath an interrupted wait). Automatic waits never ask the human, so a
 *  stale or incidental question_id on such a row never produces a manual
 *  todo, badge or pinned conversation. */
export function interventionAutoWait(item: Item): boolean {
  return typeof item.wait_kind === 'string' && item.wait_kind.trim() !== ''
}

// Server-side automatic waits keep the interrupted hold beneath them; they
// still never ask the human. Queue verification and closed/cancelled work
// are likewise not a pending decision even if an old field is still present.
const NOT_PENDING_STATUS = new Set(['queue', 'queued', 'closed', 'cancelled'])

function notPending(item: Item): boolean {
  return item.issue.closed || NOT_PENDING_STATUS.has(item.status)
}

/** The concrete question the user is being asked, only when the Server
 *  confirmed both the question text and that this is a real question. An
 *  unclassified or failed result never invents a business question from
 *  free-form detail text; a question_id on a needs_input handback is the
 *  hold identity, not a replyable question. */
export function verifiedQuestion(item: Item): string {
  if (interventionAutoWait(item)) return ''
  if (item.status !== 'needs_input' && (item.status !== 'running' || item.progress?.stage === '等待合入')) return ''
  if (item.result?.kind !== 'needs_input') return ''
  return item.result.question?.trim() || ''
}

/** The live question identity a reply can bind to (Item.question_id) on a
 *  pending, non-automatic-wait row outside a needs_input handback — a real
 *  Lead question on a running desk or an option question. A needs_input
 *  handback's question_id is the hold identity, not a replyable question;
 *  its reply identity rides on the verified question's own wait. Empty for
 *  automatic waits, queue verification and closed/cancelled work. */
export function liveQuestionId(item: Item): string {
  if (interventionAutoWait(item) || notPending(item) || item.status === 'needs_input') return ''
  return typeof item.question_id === 'string' && item.question_id.trim() !== '' ? item.question_id.trim() : ''
}

/** Zero or more intervention categories per item, independent so a ticket
 *  can be several (e.g. a proposal plus an approval):
 *  - `failed` — a needs_input handback whose structured result failed
 *    (#995 Reviewer timeout): an execution exception to view and recover.
 *  - `ask` — a real replyable question: a needs_input handback with a
 *    verified question body, or a live Lead question identity on any other
 *    pending status. A needs_input handback with a question_id but no
 *    verified body is NOT replyable (the id is the hold identity) — it is
 *    a human decision to confirm.
 *  - `confirm` — a needs_input handback still needing human judgment with
 *    no verified question (no_changes, unclassified result, no body).
 *  - `approval` / `proposal` — delivery approval and body proposal facts.
 *  Automatic waits, queue verification and terminal statuses yield []. */
export function interventionKinds(item: Item): InterventionKind[] {
  if (interventionAutoWait(item) || notPending(item)) return []
  const kinds: InterventionKind[] = []
  if (item.status === 'needs_input') {
    if (item.result?.kind === 'failed') kinds.push('failed')
    else if (verifiedQuestion(item)) kinds.push('ask')
    else kinds.push('confirm')
  } else if (liveQuestionId(item)) {
    kinds.push('ask')
  }
  if (item.status === 'approval' || !!item.approval) kinds.push('approval')
  if (item.proposal) kinds.push('proposal')
  return kinds
}
