// In-memory body-decision state for one Workspace lifetime. It is keyed by
// project + issue so switching tickets (or projects) keeps an unresolved
// decision with its original request identity without ever leaking that
// state into another ticket. Nothing is written to browser storage.

export interface PendingBodyState {
  accept: boolean
  requestId: string
  token: string
  /** Latest detail-read sequence already started when the write failed. */
  baselineSeq: number
  /** A successful read of this ticket's detail started after baselineSeq. */
  refreshed: boolean
}

export interface BodyDecisionSnapshot {
  observed: boolean
  seenToken: string
  busy: boolean
  error: string | null
  notice: string | null
  settled: string | null
  needsReview: string | null
  pending: PendingBodyState | null
  superseded: readonly string[]
  conflicts: readonly string[]
}

export const EMPTY_BODY_DECISION: BodyDecisionSnapshot = Object.freeze({
  observed: false,
  seenToken: '',
  busy: false,
  error: null,
  notice: null,
  settled: null,
  needsReview: null,
  pending: null,
  superseded: [],
  conflicts: [],
})

export interface BodyDecisionStore {
  subscribe: (listener: () => void) => () => void
  snapshot: (project: string, issue: string) => BodyDecisionSnapshot
  update: (
    project: string,
    issue: string,
    change: (previous: BodyDecisionSnapshot) => BodyDecisionSnapshot,
  ) => void
}

function scopeKey(project: string, issue: string): string {
  return JSON.stringify([project, issue])
}

export function addToken(tokens: readonly string[], token: string): readonly string[] {
  if (!token || tokens.includes(token)) return tokens
  return [...tokens, token]
}

export function createBodyDecisionStore(): BodyDecisionStore {
  const scopes = new Map<string, BodyDecisionSnapshot>()
  const listeners = new Set<() => void>()
  return {
    subscribe: (listener) => {
      listeners.add(listener)
      return () => { listeners.delete(listener) }
    },
    snapshot: (project, issue) => scopes.get(scopeKey(project, issue)) ?? EMPTY_BODY_DECISION,
    update: (project, issue, change) => {
      const key = scopeKey(project, issue)
      const previous = scopes.get(key) ?? EMPTY_BODY_DECISION
      const next = change(previous)
      if (next === previous) return
      scopes.set(key, next)
      for (const listener of listeners) listener()
    },
  }
}
