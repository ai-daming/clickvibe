// Issues #946/#847 (F1): the single navigation boundary for the workbench
// address. The rules-page origin lives in the current history entry's
// state — not in tab-level session storage: a reload of the entry keeps
// it, a history return to the entry restores it, and an explicit open of
// a link (a fresh navigation) never inherits a stale origin as user
// intent. Chromium facts (independent probe): a same-address page.goto or
// <a href> navigation *keeps* the old entry's state, so an explicit open
// is told apart by the Navigation Timing type ("navigate") and the stale
// marker is then cleared; only "reload" and "back_forward" (and the
// marker alone where Navigation Timing is unavailable, e.g. tests) may
// restore.

export interface ConfigReturnOrigin {
  project: string
  issue: string
}

const RETURN_STATE_KEY = 'cv.config-return'

/** The Navigation Timing type of the current document load, or
 * "unknown" when the API is unavailable (jsdom, older browsers). */
export function navigationType(): 'reload' | 'back_forward' | 'navigate' | 'unknown' {
  try {
    const entries = performance.getEntriesByType?.('navigation') ?? []
    const type = (entries[0] as (PerformanceEntry & { type?: string }) | undefined)?.type
    if (type === 'reload' || type === 'back_forward' || type === 'navigate') return type
  } catch {
    // No Navigation Timing: the marker alone decides.
  }
  return 'unknown'
}

function isOrigin(value: unknown): value is ConfigReturnOrigin {
  const v = value as { project?: unknown; issue?: unknown } | null | undefined
  return typeof v?.project === 'string' && typeof v?.issue === 'string' && !!v.project && !!v.issue
}

/** The rules-page origin bound to the current history entry, or null. */
export function readConfigReturn(): ConfigReturnOrigin | null {
  try {
    const value = (window.history.state as Record<string, unknown> | null)?.[RETURN_STATE_KEY]
    return isOrigin(value) ? { project: value.project, issue: value.issue } : null
  } catch {
    return null
  }
}

/** Bind (or clear) the rules-page origin on the current history entry. */
export function writeConfigReturn(value: ConfigReturnOrigin | null) {
  try {
    const next = { ...((window.history.state as Record<string, unknown> | null) ?? {}) }
    if (value) next[RETURN_STATE_KEY] = value
    else delete next[RETURN_STATE_KEY]
    window.history.replaceState(next, '')
  } catch {
    // Unavailable history state only loses the convenience of returning to
    // the issue; nothing else depends on it.
  }
}

/** A copy of the current entry state without the origin marker, for a
 * pushState that must not carry the rules-page origin onto a new entry. */
export function stripConfigReturnState(): Record<string, unknown> {
  const next = { ...((window.history.state as Record<string, unknown> | null) ?? {}) }
  delete next[RETURN_STATE_KEY]
  return next
}
