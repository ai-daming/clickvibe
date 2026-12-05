import type { QueryClient } from '@tanstack/react-query'
import { create } from 'zustand'
import { fetchNodeInfo, NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { queryClient } from '@/api/query-client'
import { asApiFailure, describeLoginFailure, describeSessionFailure } from '@/lib/api-error'

/**
 * Session state machine for the console.
 *
 * Credential rules:
 * - A token is persisted to storage ONLY after the daemon verified it via
 *   `GET /api/v1/node/info`.
 * - On every reload the stored token is re-verified before the shell mounts.
 * - Logout or a terminal stream/401 expiry clears the stored token, the
 *   in-memory credential and the session, and the gate asks the user to
 *   sign in again explicitly.
 *
 * Race guards: every mutating action bumps a sequence number; async
 * continuations apply their result only if they are still the latest action
 * (e.g. logout while a login request is in flight).
 */

export type SessionPhase = 'boot' | 'anonymous' | 'ready'

export interface SessionNotice {
  kind: 'expired' | 'error'
  message: string
}

/**
 * Explicit post-resync recovery state for the current session.
 *
 * After the daemon's `event: resync` the cached node snapshot is stale until
 * the recovery refetch settles. While it runs, the session is explicitly
 * `recovering`; a non-transient refetch failure marks it `failed` with a
 * safe cause. Age is never used as a staleness signal — this state is set
 * and cleared by explicit recovery events only.
 */
export interface ResyncRecovery {
  status: 'recovering' | 'failed'
  /** Safe, bounded, single-line failure cause (redacted by the caller). */
  cause: string
}

/** Safe seed cause shown while a recovery refetch has not yet failed. */
export const RESYNC_SEED_CAUSE = 'The daemon requested a snapshot resync (cursor outside its retention window).'

export interface SessionState {
  phase: SessionPhase
  token: string | null
  sessionId: number
  notice: SessionNotice | null
  /** Retryable boot verification failure; the stored token is kept. */
  bootError: string | null
  loginBusy: boolean
  /** Session-scoped resync recovery; null when no recovery is active. */
  resync: ResyncRecovery | null

  bootstrap(): Promise<void>
  login(rawToken: string): Promise<boolean>
  logout(): void
  /** Terminal 401 from the stream or queries: clear everything, ask to re-sign. */
  expire(reason?: string): void
  /**
   * Enter the post-resync recovery state for `sessionId`. Returns true only
   * when a fresh recovery started; repeated resync frames coalesce while a
   * recovery is already running so the in-flight refetch retry schedule is
   * never reset, cancelled or postponed. The store is the single session
   * owner: it starts the one exact refetch invalidation and clears the
   * recovery on the real successful Query cache update.
   */
  beginResync(sessionId: number): boolean
  /** Record a transient recovery failure's safe cause (recovery keeps running). */
  noteRecoveryFailure(cause: string, sessionId: number): void
  /** Non-transient recovery failure: stop, show stale guidance, not "recovering". */
  failResync(cause: string, sessionId: number): void
}

export const TOKEN_STORAGE_KEY = 'clickvibe.console.token'

export interface StorageLike {
  getItem(key: string): string | null
  setItem(key: string, value: string): void
  removeItem(key: string): void
}

export interface SessionStoreDeps {
  storage?: StorageLike
  fetchImpl?: typeof fetch
  cache?: QueryClient
}

const memoryStorage = (): StorageLike => {
  const map = new Map<string, string>()
  return {
    getItem: (key) => map.get(key) ?? null,
    setItem: (key, value) => void map.set(key, value),
    removeItem: (key) => void map.delete(key),
  }
}

/** localStorage when present (browser); a volatile fallback otherwise. */
function defaultStorage(): StorageLike {
  try {
    if (typeof window !== 'undefined') return window.localStorage
  } catch {
    // The browser can deny access to local storage.
  }
  return memoryStorage()
}

function loadStoredToken(storage: StorageLike): string | null {
  try {
    const value = storage.getItem(TOKEN_STORAGE_KEY)
    return typeof value === 'string' && value.trim() !== '' ? value : null
  } catch {
    return null
  }
}

function saveStoredToken(storage: StorageLike, token: string): void {
  try {
    storage.setItem(TOKEN_STORAGE_KEY, token)
  } catch {
    // Storage may be unavailable (private mode); the session stays in memory.
  }
}

function clearStoredToken(storage: StorageLike): void {
  try {
    storage.removeItem(TOKEN_STORAGE_KEY)
  } catch {
    // Ignore: nothing persisted.
  }
}

export type SessionStore = ReturnType<typeof createSessionStore>

export function createSessionStore(deps: SessionStoreDeps = {}) {
  const storage = deps.storage ?? defaultStorage()
  const fetchImpl = deps.fetchImpl
  const cache = deps.cache ?? queryClient
  let sequence = 0
  let verification: AbortController | undefined

  function startVerification() {
    verification?.abort()
    verification = new AbortController()
    return { id: ++sequence, signal: verification.signal }
  }

  const store = create<SessionState>()((set, get) => {
    let unsubscribeSnapshot: (() => void) | undefined

    function stopWatchingSnapshot() {
      unsubscribeSnapshot?.()
      unsubscribeSnapshot = undefined
    }

    function openSession(id: number, token: string, snapshot: NodeInfo) {
      stopWatchingSnapshot()
      cache.setQueryData(NODE_INFO_KEY, snapshot)
      set({ phase: 'ready', sessionId: id, token, notice: null, bootError: null, loginBusy: false, resync: null })
    }

    function closeSession(notice: SessionNotice | null) {
      stopWatchingSnapshot()
      verification?.abort()
      clearStoredToken(storage)
      // The bump re-guards every late callback (recovery refetches, stream
      // events, query results) against the now-dead session.
      set({
        phase: 'anonymous',
        sessionId: ++sequence,
        token: null,
        notice,
        bootError: null,
        loginBusy: false,
        resync: null,
      })
      // cache.clear() destroys every cached query, cancelling their in-flight
      // fetches, so no abandoned request outlives its credential.
      cache.clear()
    }

    return {
      phase: 'boot',
      sessionId: 0,
      token: null,
      notice: null,
      bootError: null,
      loginBusy: false,
      resync: null,

      async bootstrap() {
        const { id, signal } = startVerification()
        const stored = loadStoredToken(storage)
        if (!stored) {
          set({ phase: 'anonymous', token: null, bootError: null })
          return
        }
        set({ phase: 'boot' })
        try {
          // Re-verified after reload: now the credential may re-enter memory.
          const snapshot = await fetchNodeInfo(stored, fetchImpl, signal)
          if (id !== sequence) return
          openSession(id, stored, snapshot)
        } catch (cause: unknown) {
          if (id !== sequence) return
          const failure = asApiFailure(cause, stored)
          if (failure.kind === 'unauthorized') {
            closeSession({ kind: 'expired', message: describeSessionFailure(failure) })
            return
          }
          // Transport/server trouble: keep the stored token, offer a retry.
          set({
            phase: 'anonymous',
            token: null,
            bootError: describeSessionFailure(failure),
            loginBusy: false,
          })
        }
      },

      async login(rawToken) {
        const token = rawToken.trim()
        if (token === '') {
          set({ notice: { kind: 'error', message: 'Enter the daemon control token to sign in.' } })
          return false
        }
        const { id, signal } = startVerification()
        set({ loginBusy: true, notice: null, bootError: null })
        try {
          // Verify BEFORE persisting: invalid credentials never touch storage.
          const snapshot = await fetchNodeInfo(token, fetchImpl, signal)
          if (id !== sequence) return false
          saveStoredToken(storage, token)
          openSession(id, token, snapshot)
          return true
        } catch (cause: unknown) {
          if (id !== sequence) return false
          const failure = asApiFailure(cause, token)
          set({
            phase: 'anonymous',
            loginBusy: false,
            notice: { kind: 'error', message: describeLoginFailure(failure) },
          })
          return false
        }
      },

      logout() {
        closeSession(null)
      },

      expire(reason = describeSessionFailure({ kind: 'unauthorized' })) {
        closeSession({ kind: 'expired', message: reason })
      },

      beginResync(sessionId) {
        const current = get()
        // Only the captured, still-current session recovers: late frames from
        // a dead session are dropped here and by the upstream sessionId guard.
        if (current.phase !== 'ready' || current.sessionId !== sessionId) return false
        // Coalesce: a resync while a recovery refetch is already running must
        // not reset, cancel or postpone its in-flight retry schedule.
        if (current.resync?.status === 'recovering') return false
        set({ resync: { status: 'recovering', cause: RESYNC_SEED_CAUSE } })
        stopWatchingSnapshot()
        const nodeQuery = cache.getQueryCache().find({ queryKey: NODE_INFO_KEY, exact: true })
        unsubscribeSnapshot = cache.getQueryCache().subscribe((event) => {
          if (event.query !== nodeQuery || event.type !== 'updated' || event.action.type !== 'success') return
          if (event.action.manual || get().sessionId !== sessionId) return
          stopWatchingSnapshot()
          set({ resync: null })
        })
        // A fetch that predates the resync may have read the old snapshot.
        // Later resync frames coalesce above without restarting this fetch.
        void cache.invalidateQueries({ queryKey: NODE_INFO_KEY, exact: true })
        return true
      },

      noteRecoveryFailure(cause, sessionId) {
        const current = get()
        if (current.sessionId !== sessionId) return
        if (current.resync?.status !== 'recovering') return
        set({ resync: { ...current.resync, cause } })
      },

      failResync(cause, sessionId) {
        const current = get()
        if (current.sessionId !== sessionId) return
        if (current.resync?.status !== 'recovering') return
        set({ resync: { ...current.resync, status: 'failed', cause } })
      },
    }
  })

  return store
}

/** Application-wide singleton. */
export const useSessionStore = createSessionStore()
