/**
 * #195 durable pending-promote breadcrumbs (localStorage-backed, injectable
 * for tests). Stores ONLY the minimal retry identity — original intake id,
 * frozen title, promote key — keyed by exact lower-case repo + session id.
 * No discussion text or drafts ever land here. The in-memory frozen record
 * is the fast path; this store preserves usefulness across browser reloads.
 */

/** Minimal key/value storage face (localStorage in the browser; Map fake in tests). */
export interface BindingStorage {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
}

export interface PendingHandoff {
  sessionId: string
  repo: string
  intakeId: string
  title: string
  promoteKey: string
  storedAt: string
}

const STORAGE_KEY = 'clickvibe.dsh.pendingHandoffs.v1'

export function handoffStorageKey(repo: string, sessionId: string): string {
  return `${repo.toLowerCase()}\u0000${sessionId}`
}

export class PendingHandoffStore {
  private readonly storage: BindingStorage | undefined

  constructor(storage?: BindingStorage) {
    this.storage = storage
  }

  /** Exact lower-case repo + session match only. */
  get(repo: string, sessionId: string): PendingHandoff | undefined {
    return this.load()[handoffStorageKey(repo, sessionId)]
  }

  /** All pendings for one exact session id (any repo; repo re-verified at retry). */
  bySession(sessionId: string): PendingHandoff[] {
    return Object.values(this.load()).filter((entry) => entry.sessionId === sessionId)
  }

  /**
   * Persist the breadcrumb BEFORE the promote write. Returns false when the
   * receipt could not be saved: callers must not send a promote whose
   * reboot-retry receipt would be lost.
   */
  put(entry: PendingHandoff): boolean {
    if (!this.storage) return false
    try {
      const all = this.load()
      all[handoffStorageKey(entry.repo, entry.sessionId)] = entry
      this.storage.setItem(STORAGE_KEY, JSON.stringify(all))
      return true
    } catch {
      return false
    }
  }

  remove(repo: string, sessionId: string): void {
    if (!this.storage) return
    try {
      const all = this.load()
      const key = handoffStorageKey(repo, sessionId)
      if (!(key in all)) return
      delete all[key]
      this.storage.setItem(STORAGE_KEY, JSON.stringify(all))
    } catch {
      // Removal failure keeps the harmless breadcrumb; settle is the truth.
    }
  }

  private load(): Record<string, PendingHandoff> {
    if (!this.storage) return {}
    try {
      const raw = this.storage.getItem(STORAGE_KEY)
      if (!raw) return {}
      const parsed: unknown = JSON.parse(raw)
      if (typeof parsed !== 'object' || parsed === null) return {}
      const out: Record<string, PendingHandoff> = {}
      for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
        if (typeof value !== 'object' || value === null) continue
        const v = value as Partial<PendingHandoff>
        if (
          typeof v.sessionId !== 'string' ||
          typeof v.repo !== 'string' ||
          typeof v.intakeId !== 'string' ||
          typeof v.title !== 'string' ||
          typeof v.promoteKey !== 'string' ||
          handoffStorageKey(v.repo, v.sessionId) !== key
        ) {
          continue
        }
        out[key] = {
          sessionId: v.sessionId,
          repo: v.repo,
          intakeId: v.intakeId,
          title: v.title,
          promoteKey: v.promoteKey,
          storedAt: typeof v.storedAt === 'string' ? v.storedAt : '',
        }
      }
      return out
    } catch {
      return {}
    }
  }
}

/** localStorage-backed default via a guarded browser getter (never Node's experimental global). */
export const browserBindingStorage: BindingStorage | undefined = (() => {
  try {
    // The localStorage getter itself can throw (privacy mode, detached iframe).
    return typeof window !== 'undefined' ? window.localStorage : undefined
  } catch {
    return undefined
  }
})()

export const defaultPendingStore = new PendingHandoffStore(browserBindingStorage)
