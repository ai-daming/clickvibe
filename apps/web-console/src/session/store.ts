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

export interface SessionState {
  phase: SessionPhase
  token: string | null
  sessionId: number
  notice: SessionNotice | null
  /** Retryable boot verification failure; the stored token is kept. */
  bootError: string | null
  loginBusy: boolean

  bootstrap(): Promise<void>
  login(rawToken: string): Promise<boolean>
  logout(): void
  /** Terminal 401 from the stream or queries: clear everything, ask to re-sign. */
  expire(reason?: string): void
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

  const store = create<SessionState>()((set) => {
    function openSession(id: number, token: string, snapshot: NodeInfo) {
      cache.setQueryData(NODE_INFO_KEY, snapshot)
      set({ phase: 'ready', sessionId: id, token, notice: null, bootError: null, loginBusy: false })
    }

    function closeSession(notice: SessionNotice | null) {
      verification?.abort()
      clearStoredToken(storage)
      set({ phase: 'anonymous', sessionId: ++sequence, token: null, notice, bootError: null, loginBusy: false })
      cache.clear()
    }

    return {
      phase: 'boot',
      sessionId: 0,
      token: null,
      notice: null,
      bootError: null,
      loginBusy: false,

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
    }
  })

  return store
}

/** Application-wide singleton. */
export const useSessionStore = createSessionStore()
