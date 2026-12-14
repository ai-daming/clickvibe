// Issue declarations can arrive before the daemon has validated the short
// branch name. Ignore malformed names for display without rejecting the task.
export function readBranchName(value: unknown): string | undefined {
  if (
    typeof value !== 'string' ||
    value === '' ||
    value.startsWith('-') ||
    value.startsWith('refs/') ||
    value.endsWith('.') ||
    value.includes('..') ||
    value.includes('@{') ||
    /[\s\p{Cc}~^:?*[\\]/u.test(value) ||
    value.split('/').some((part) => part === '' || part.startsWith('.') || part.endsWith('.lock'))
  ) {
    return undefined
  }
  return value
}

/**
 * Deterministic local check from existing fields only, mirroring the
 * daemon's execution-time target validation (runner.validateTargetBranch):
 * a declaration naming the task's own source branch — the bound head or the
 * 'clickvibe/issue-<n>' name the daemon derives before the head is even
 * persisted — can never be a valid target, so the queued task is rejected
 * before it runs. The display parse applies the same rule so a queued task
 * with no bound target yet does not badge a declaration the daemon will
 * refuse. Bound targets stay authoritative and are never re-checked here.
 */
function isSelfTargetBranch(declared: string, branch: string | undefined, issueNumber: unknown): boolean {
  if (declared === branch) return true
  if (typeof issueNumber !== 'number' || !Number.isSafeInteger(issueNumber) || issueNumber <= 0) return false
  return declared === `clickvibe/issue-${issueNumber}`
}

export function readTaskBranches(task: {
  branch?: unknown
  issue_number?: unknown
  base_branch?: unknown
  effective_base_branch?: unknown
  default_base_branch?: unknown
  base_branch_error?: unknown
}) {
  const diagnostic = typeof task.base_branch_error === 'string' ? task.base_branch_error : undefined
  const branch = readBranchName(task.branch)
  const declared = readBranchName(task.base_branch)
  // A locally self-targeting declaration renders as no valid declaration
  // (like a daemon diagnostic) — never as an explicit target badge.
  const rejected = declared !== undefined && !diagnostic && isSelfTargetBranch(declared, branch, task.issue_number)
  return {
    branch,
    base_branch: diagnostic || task.base_branch === '' || rejected ? '' : declared,
    effective_base_branch: readBranchName(task.effective_base_branch),
    default_base_branch: readBranchName(task.default_base_branch),
    base_branch_error: diagnostic,
  }
}

/**
 * `task.external_wait` overlay: the daemon's projection of a task sitting in
 * the ordinary `queued` state while an external operation (phase) retries in
 * the background. All six fields come from the daemon's producer contract;
 * `reason` is the bounded, single-line, secret-redacted cause. The overlay is
 * display-only: anything not shaped exactly like the producer's output is
 * dropped so the task degrades to the plain known `queued` rendering instead
 * of an unknown/blank status — and never to a rejection of the task itself.
 */
export interface ExternalWait {
  /** Lifecycle phase the task waits on (e.g. review, merge). */
  phase: string
  /** Producer's wait class (bounded enum on the daemon side). */
  class: string
  /** Bounded, single-line, redacted cause of the wait. */
  reason: string
  /** Failed attempts so far (non-negative). */
  attempts: number
  /** First failure timestamp (RFC3339, daemon clock). */
  first_failed_at: string
  /** Next scheduled retry timestamp (RFC3339, daemon clock). */
  next_attempt_at: string
}

export function readExternalWait(value: unknown): ExternalWait | undefined {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return undefined
  const raw = value as Record<string, unknown>
  if (
    typeof raw.phase !== 'string' ||
    raw.phase === '' ||
    typeof raw.class !== 'string' ||
    raw.class === '' ||
    typeof raw.reason !== 'string' ||
    typeof raw.attempts !== 'number' ||
    !Number.isSafeInteger(raw.attempts) ||
    raw.attempts < 0 ||
    typeof raw.first_failed_at !== 'string' ||
    raw.first_failed_at === '' ||
    typeof raw.next_attempt_at !== 'string' ||
    raw.next_attempt_at === ''
  ) {
    return undefined
  }
  return {
    phase: raw.phase,
    class: raw.class,
    reason: raw.reason,
    attempts: raw.attempts,
    first_failed_at: raw.first_failed_at,
    next_attempt_at: raw.next_attempt_at,
  }
}

/**
 * `task.partial_delivery` overlay: the daemon's projection of a recorded,
 * human-approved partial delivery. Present only when the human agreed that
 * this round delivers only part of the source Issue; absent (or malformed —
 * dropped) for every ordinary task. `turn_id` is the Lead turn that recorded
 * the decision, `deferred` names the declared evidence the human agreed not
 * to require this round (may be absent or empty), and `remaining` lists the
 * acceptance work still open (Lead-written Markdown; absent until the first
 * delivery). Display-only: a merged task carrying it is still terminal — the
 * record never widens the state machine or the control policy.
 */
export interface PartialDelivery {
  /** Lead turn that recorded the human's partial-delivery decision. */
  turn_id: number
  /** Declared evidence names the human agreed not to require this round. */
  deferred?: string[] | undefined
  /** Still-open acceptance work (Markdown), absent until the first delivery. */
  remaining?: string | undefined
}

export function readPartialDelivery(value: unknown): PartialDelivery | undefined {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return undefined
  const raw = value as Record<string, unknown>
  if (
    typeof raw.turn_id !== 'number' ||
    !Number.isSafeInteger(raw.turn_id) ||
    raw.turn_id <= 0 ||
    (raw.deferred !== undefined &&
      (!Array.isArray(raw.deferred) || raw.deferred.some((name) => typeof name !== 'string' || name === ''))) ||
    (raw.remaining !== undefined && typeof raw.remaining !== 'string')
  ) {
    return undefined
  }
  return {
    turn_id: raw.turn_id,
    deferred: raw.deferred === undefined ? undefined : [...raw.deferred],
    remaining: raw.remaining === '' ? undefined : (raw.remaining as string),
  }
}

/**
 * One entry of `task.delivery_history`: a finished partial round of this task
 * (the daemon projects them oldest first). `remaining`/`deferred` are the
 * acceptance work and deferred evidence written when THAT round merged, not
 * the current round's agreement (`task.partial_delivery` keeps that role and
 * is cleared when the next round starts). Display-only projection: a value
 * that is not a well-formed array of well-formed rounds degrades to absent,
 * and a snapshot without the field is exactly the ordinary wire shape.
 */
export interface DeliveryHistoryRound {
  /** 1-based partial-round number assigned by the daemon at append time. */
  round: number
  pr_number: number
  pr_url: string
  /** Remaining acceptance work recorded when the round merged (Markdown). */
  remaining?: string | undefined
  /** Declared evidence names the human agreed to defer that round. */
  deferred?: string[] | undefined
  /** Merge timestamp of the round (RFC3339, daemon clock). */
  merged_at: string
}

/** The wire contract's date-time format (RFC 3339) of a round's merge instant. */
const RFC3339_DATE_TIME = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/

export function readDeliveryHistory(value: unknown): DeliveryHistoryRound[] | undefined {
  if (!Array.isArray(value) || value.length === 0) return undefined
  const rounds: DeliveryHistoryRound[] = []
  for (const raw of value) {
    if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return undefined
    const entry = raw as {
      round?: unknown
      pr_number?: unknown
      pr_url?: unknown
      remaining?: unknown
      deferred?: unknown
      merged_at?: unknown
    }
    if (
      typeof entry.round !== 'number' ||
      !Number.isSafeInteger(entry.round) ||
      entry.round <= 0 ||
      typeof entry.pr_number !== 'number' ||
      !Number.isSafeInteger(entry.pr_number) ||
      entry.pr_number <= 0 ||
      typeof entry.pr_url !== 'string' ||
      entry.pr_url === '' ||
      typeof entry.merged_at !== 'string' ||
      !RFC3339_DATE_TIME.test(entry.merged_at) ||
      (entry.remaining !== undefined && typeof entry.remaining !== 'string') ||
      (entry.deferred !== undefined &&
        (!Array.isArray(entry.deferred) || entry.deferred.some((name) => typeof name !== 'string' || name === '')))
    ) {
      return undefined
    }
    rounds.push({
      round: entry.round,
      pr_number: entry.pr_number,
      pr_url: entry.pr_url,
      remaining: entry.remaining === '' ? undefined : entry.remaining,
      deferred: entry.deferred === undefined ? undefined : [...entry.deferred],
      merged_at: entry.merged_at,
    })
  }
  return rounds
}

/**
 * The daemon persists the protected approval target as the redacted summary
 * of a validated base branch: a plain short ref ('release/v2'), a
 * credential-redacted marker ('release/[REDACTED]'), or the summarizer's
 * truncation output — exactly the first 240 Unicode code points with '...'
 * appended (the cut happens after redaction, so each '[REDACTED]' placeholder
 * counts in full toward the 240). A full marker must read as a short ref once
 * whole redaction spans are replaced. A truncation prefix must carry exactly
 * the producer's 240 code points — measured on the original marker, before
 * replacing redactions — and need only complete to a short ref with one
 * filler character: the cutoff can land right after a '/' (the ellipsis rides
 * a slash) or inside the redaction placeholder, leaving a partial span.
 * Anything else — implausibly short ellipses like 'release/v2...', overlong
 * cuts, glob rules like 'release/*', malformed full markers — never comes
 * from that producer and must not render as a branch marker.
 */
const PARTIAL_REDACTION_SPANS = ['[REDACTED', '[REDACTE', '[REDACT', '[REDAC', '[REDA', '[RED', '[RE', '[R', '[']

/** The summarizer truncates to this many code points before appending '...'. */
const PRODUCER_TRUNCATION_CODE_POINTS = 240

export function readBranchMarker(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined
  const redacted = value.replaceAll('[REDACTED]', 'redacted')
  if (readBranchName(redacted) !== undefined) return value
  if (!value.endsWith('...')) return undefined
  // Only a producer-sized cut is a truncation: count code points on the
  // original marker ('[REDACTED]' is longer than its replacement here).
  if ([...value.slice(0, -3)].length !== PRODUCER_TRUNCATION_CODE_POINTS) return undefined
  let prefix = redacted.slice(0, -3)
  const fragment = PARTIAL_REDACTION_SPANS.find((span) => prefix.endsWith(span))
  if (fragment !== undefined) prefix = prefix.slice(0, -fragment.length)
  return prefix !== '' && readBranchName(prefix + 'x') !== undefined ? value : undefined
}

export function readAttentionRefs(value: unknown): Record<string, string> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return {}
  return Object.fromEntries(
    Object.entries(value).filter(
      ([key, ref]) =>
        // A redacted marker may contain characters that a short Git ref cannot.
        typeof ref === 'string' && (key !== 'protected_branch' || readBranchMarker(ref) !== undefined),
    ),
  )
}
