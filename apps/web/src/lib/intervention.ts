import type { Item } from '../api/types'

// Issue #1006 / F1: ONE shared human-intervention classification, consumed
// by the 「待我处理」 desk and sidebar (todoModel), the ticket list and ops
// overview (overviewModel), conversation ordering/status (derive) and the
// ticket detail (chatIssueState). Every entry judges the same ticket from
// the same structured facts; none of them re-derives its own rules.

export type InterventionKind = 'failed' | 'ask' | 'approval' | 'proposal' | 'confirm'

function hasWaitingRefs(value: unknown): boolean {
  return Array.isArray(value) && value.some((ref) => typeof ref === 'string' && ref.trim() !== '')
}

function waitKindAuto(item: Item): boolean {
  return typeof item.wait_kind === 'string' && item.wait_kind.trim() !== ''
}

// Server projection: a dependency wait is a blocked row whose structured
// waiting_for names the open dependencies; wait_kind stays unset there. A
// running row may carry waiting_for in legacy fixtures without being a wait.
function dependencyWait(item: Item): boolean {
  return item.status === 'blocked' && hasWaitingRefs(item.waiting_for)
}

/** A server-side automatic wait (CI checks, backoff retries, and dependency
 *  waits signalled by waiting_for alongside wait_kind). Automatic waits never
 *  ask the human, so a stale or incidental question_id on such a row never
 *  produces a manual todo, badge or pinned conversation. */
export function interventionAutoWait(item: Item): boolean {
  return waitKindAuto(item) || dependencyWait(item)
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

/** The expected_wait_id a free-text reply must bind to, or '' when this
 *  item has no confirmed replyable question. A needs_input handback binds to
 *  its structured result's verified wait identity (the client never sends a
 *  question_id for free text); a live Lead question binds to its live
 *  question identity. Stale/automatic-wait rows yield ''. */
export function replyWaitId(item: Item): string {
  if (!interventionKinds(item).includes('ask')) return ''
  if (item.status === 'needs_input') {
    return verifiedQuestion(item) ? (item.result?.wait_id ?? '').trim() : ''
  }
  return liveQuestionId(item) || (verifiedQuestion(item) ? (item.result?.wait_id ?? '').trim() : '')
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
 *  - `approval` — the interrupted execution hold's delivery approval fact.
 *  - `proposal` — an independent open body proposal projected by the Server.
 *  Terminal statuses and queue verification yield []. Automatic waits
 *  (wait_kind or blocked dependency waiting_for) never derive execution-stage
 *  human actions: stale question ids, result facts and an old approval marker
 *  are ignored (the Server does not project approval context on a blocked
 *  wait, and approve is refused while a wait is armed). An open body proposal
 *  is its own token-bound decision the Server projects alongside a wait (e.g.
 *  a claim read failure waiting to retry), and adopt/reject stay allowed
 *  there, so it remains a valid human action. */
export function interventionKinds(item: Item): InterventionKind[] {
  if (notPending(item)) return []
  const autoWait = interventionAutoWait(item)
  const kinds: InterventionKind[] = []
  if (!autoWait) {
    if (item.status === 'needs_input') {
      if (item.result?.kind === 'failed') kinds.push('failed')
      else if (verifiedQuestion(item)) kinds.push('ask')
      else kinds.push('confirm')
    } else if (liveQuestionId(item) || verifiedQuestion(item)) {
      kinds.push('ask')
    }
    if (item.status === 'approval' || !!item.approval) kinds.push('approval')
  }
  if (item.proposal) kinds.push('proposal')
  return kinds
}
