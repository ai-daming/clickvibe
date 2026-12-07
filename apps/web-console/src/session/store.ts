import type { QueryClient } from '@tanstack/react-query'
import { create } from 'zustand'
import {
  type AuthFailure,
  type AuthStatus,
  fetchAuthStatus,
  type OpenedSession,
  postAuthLogin,
  postAuthLogout,
  postAuthPassword,
  postAuthSetup,
  type WebUser,
} from '@/api/auth'
import { NODE_INFO_KEY } from '@/api/node'
import { queryClient } from '@/api/query-client'
import { describeSessionFailure, isUncertainWrite } from '@/lib/api-error'
import {
  describeAccountFailure,
  describeAmbiguousPasswordCheckFailure,
  describeAmbiguousPasswordExpiry,
  describeAmbiguousPasswordRejection,
  describeBootFailure,
  describePasswordChangePending,
  describePasswordPendingRestore,
  describeSessionExpired,
  describeSetupFailure,
  describeSignInFailure,
  describeWrongCurrentPassword,
  PASSWORD_CHANGE_CONFIRMED_MESSAGE,
  PASSWORD_UPDATED_MESSAGE,
  toApiFailure,
  toAuthFailure,
} from '@/session/auth'
import {
  describePasswordProblem,
  describeUsernameProblem,
  passwordProblem,
  usernameProblem,
} from '@/session/validation'
import { readPasswordPendingRef, removePasswordPendingRef, writePasswordPendingRef } from './password-pending'

/**
 * Cookie-auth session state machine for the console.
 *
 * The HttpOnly `clickvibe_session` cookie is owned entirely by the browser:
 * the store never sees or stores the credential. Sign-in and account writes
 * go through `POST /api/v1/auth/*` with `credentials: 'same-origin'`, and the
 * daemon's CSRF check relies on browser-supplied Origin/Sec-Fetch-Site.
 *
 * Race guards: every auth submission allocates a sequence number; async
 * continuations apply their result only if they are still the latest action
 * (e.g. `expire()` while a login request is in flight). Duplicate or
 * concurrent submissions are rejected immediately: a second sign-in while
 * `loginBusy`, an account write while `accountBusy`, and cross-group
 * submissions are all no-ops that return false.
 *
 * Failure rules:
 * - Wrong current password (401 `invalid_credentials` on `/auth/password`)
 *   keeps the session active — only the account notice surfaces.
 * - 401 `unauthorized` expires the session locally: the notice is `expired`,
 *   the cache is cleared and the user is asked to sign in again.
 * - Any other ambiguous 401 (unknown or blank code, truncated or unreadable
 *   body) is settled with exactly one bounded `GET /auth/status` sharing the
 *   operation id and abort signal, never retried: the same user keeps the
 *   session and cache with feedback that assumes no bad password, an
 *   anonymous or different user closes the session with sign-in guidance and
 *   the original diagnostic, and a failed probe keeps the session with both
 *   safe diagnoses.
 * - An uncertain password write keeps the session open and blocks further
 *   password writes until the operator confirms which password signs in.
 *
 * Persist the pending marker before dispatch so a same-session reload
 * can recover an in-flight write. Protected expiry alone cannot settle it.
 */

export type SessionPhase = 'boot' | 'setup' | 'anonymous' | 'ready'

export interface SessionNotice {
  kind: 'expired' | 'error' | 'conflict'
  message: string
}

export interface AccountNotice {
  kind: 'error' | 'success'
  message: string
}

export type AccountAction = 'logout' | 'password'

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

const DEFAULT_EXPIRED_MESSAGE = describeSessionFailure({ kind: 'unauthorized' })

export interface SessionState {
  phase: SessionPhase
  /** Public user fields from the daemon; null unless the phase is `ready`. */
  user: WebUser | null
  sessionId: number
  notice: SessionNotice | null
  /** Retryable boot status failure; the gate offers a retry. */
  bootError: string | null
  loginBusy: boolean
  accountBusy: AccountAction | null
  accountNotice: AccountNotice | null
  /**
   * Set when a password write settled with an unknown outcome: the request
   * is never retried and `changePassword` is blocked until the user
   * reconciles which password signs in via `reconcilePasswordChange`.
   * Restored as a generic message after a reload when the persisted
   * sessionStorage marker matches the active session reference.
   */
  passwordChangePending: string | null
  /** Epoch ms after which a rate-limited sign-in may be retried manually; never auto-retried. */
  retryAt: number | null
  /** Session-scoped resync recovery; null when no recovery is active. */
  resync: ResyncRecovery | null

  /** Probe `GET /api/v1/auth/status` once to pick the boot phase. */
  bootstrap(): Promise<void>
  /** Leave the setup form for the sign-in form (explicit 409 recovery path). */
  switchToLogin(): void
  /** Create the first administrator; true only when a session opened. */
  setup(username: string, password: string): Promise<boolean>
  /** Sign in; true only when a session opened. */
  login(username: string, password: string): Promise<boolean>
  /** Revoke the session server-side and close it locally. */
  logout(): Promise<boolean>
  /** Change the password; true only when the daemon accepted the change. */
  changePassword(current: string, next: string): Promise<boolean>
  /**
   * Resolve a pending uncertain password change once the user has confirmed
   * which password actually signs in: "new" completes the change with a
   * verified success notice, "previous" reopens the form with a clean notice.
   * Local confirmation with no network request; true only when a pending
   * outcome was cleared for the ready session while no account write runs.
   */
  reconcilePasswordChange(result: 'new' | 'previous'): boolean
  /** Terminal 401 from the stream or queries: close everything, ask to re-sign. */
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

export interface SessionStoreDeps {
  fetchImpl?: typeof fetch | undefined
  cache?: QueryClient
  /** Clock for `retryAt` timestamps; defaults to `Date.now`. */
  now?: () => number
}

export type SessionStore = ReturnType<typeof createSessionStore>

export function createSessionStore(deps: SessionStoreDeps = {}) {
  const fetchImpl = deps.fetchImpl
  const cache = deps.cache ?? queryClient
  const now = deps.now ?? ((): number => Date.now())
  let sequence = 0
  let probe: AbortController | undefined
  let probing = false
  let unsubscribeSnapshot: (() => void) | undefined
  let activeRef: string | null = null

  function clearPendingMarker(ref: string | null) {
    if (ref !== null && readPasswordPendingRef() === ref) removePasswordPendingRef()
  }

  function startProbe() {
    probe?.abort()
    probe = new AbortController()
    return { id: ++sequence, signal: probe.signal }
  }

  function stopWatchingSnapshot() {
    unsubscribeSnapshot?.()
    unsubscribeSnapshot = undefined
  }

  const store = create<SessionState>()((set, get) => {
    function openSession(id: number, user: WebUser, sessionRef: string | null) {
      if (id !== sequence) return
      stopWatchingSnapshot()
      probe?.abort()
      activeRef = sessionRef
      const storedRef = sessionRef !== null ? readPasswordPendingRef() : null
      const restoredPending = storedRef !== null && storedRef === sessionRef ? describePasswordPendingRestore() : null
      if (storedRef !== null && storedRef !== sessionRef) removePasswordPendingRef()
      // Drop everything cached from the anonymous era so no snapshot outlives
      // its credential; ready-phase queries refetch under the session cookie.
      cache.clear()
      set({
        phase: 'ready',
        sessionId: id,
        user,
        notice: null,
        bootError: null,
        loginBusy: false,
        accountBusy: null,
        accountNotice: null,
        passwordChangePending: restoredPending,
        retryAt: null,
        resync: null,
      })
    }

    function closeSession(notice: SessionNotice | null) {
      stopWatchingSnapshot()
      probe?.abort()
      activeRef = null
      // The bump re-guards every late callback (recovery refetches, stream
      // events, query results) against the now-dead session.
      sequence = Math.max(sequence, get().sessionId) + 1
      set({
        phase: 'anonymous',
        sessionId: sequence,
        user: null,
        notice,
        bootError: null,
        loginBusy: false,
        accountBusy: null,
        accountNotice: null,
        passwordChangePending: null,
        retryAt: null,
        resync: null,
      })
      // cache.clear() destroys every cached query, cancelling their in-flight
      // fetches, so no abandoned request outlives its credential.
      cache.clear()
    }

    return {
      phase: 'boot',
      user: null,
      sessionId: 0,
      notice: null,
      bootError: null,
      loginBusy: false,
      accountBusy: null,
      accountNotice: null,
      passwordChangePending: null,
      retryAt: null,
      resync: null,

      async bootstrap() {
        const current = get()
        if (current.phase === 'ready' || current.loginBusy || probing) return
        probing = true
        const { id, signal } = startProbe()
        set({ phase: 'boot', bootError: null, notice: null })
        let status: AuthStatus
        try {
          status = await fetchAuthStatus({ fetchImpl, signal })
        } catch (cause: unknown) {
          if (id !== sequence) return
          set({
            phase: 'boot',
            user: null,
            bootError: describeBootFailure(toAuthFailure(cause)),
            loginBusy: false,
          })
          return
        } finally {
          probing = false
        }
        if (id !== sequence) return
        if (!status.initialized) {
          set({ phase: 'setup', user: null, bootError: null, notice: null, loginBusy: false, retryAt: null })
          return
        }
        if (status.authenticated && status.user !== null) {
          openSession(id, status.user, status.sessionRef)
          return
        }
        set({ phase: 'anonymous', user: null, bootError: null, loginBusy: false, retryAt: null })
      },

      switchToLogin() {
        if (get().phase !== 'setup' || get().notice?.kind !== 'conflict') return
        set({ phase: 'anonymous', notice: null, bootError: null })
      },

      async setup(username, password) {
        const current = get()
        if (current.phase !== 'setup' || current.loginBusy || current.notice?.kind === 'conflict') return false
        const usernameIssue = usernameProblem(username)
        if (usernameIssue !== null) {
          set({ notice: { kind: 'error', message: describeUsernameProblem(usernameIssue) } })
          return false
        }
        const passwordIssue = passwordProblem(password)
        if (passwordIssue !== null) {
          set({ notice: { kind: 'error', message: describePasswordProblem(passwordIssue) } })
          return false
        }
        const { id, signal } = startProbe()
        set({ loginBusy: true, notice: null, bootError: null, accountNotice: null, retryAt: null })
        let opened: OpenedSession
        try {
          opened = await postAuthSetup(username, password, { fetchImpl, signal })
        } catch (cause: unknown) {
          if (id !== sequence) return false
          const failure = toAuthFailure(cause)
          set({
            loginBusy: false,
            notice: {
              kind: failure.kind === 'conflict' ? 'conflict' : 'error',
              message: describeSetupFailure(failure),
            },
          })
          return false
        }
        if (id !== sequence) return false
        openSession(id, opened.user, opened.sessionRef)
        return true
      },

      async login(username, password) {
        const current = get()
        if (current.phase !== 'anonymous' || current.loginBusy || (current.retryAt !== null && now() < current.retryAt))
          return false
        // Only empty fields are rejected locally: anything else goes to the
        // daemon, which answers uniform invalid_credentials (and burns dummy
        // verification for unknown usernames).
        if (username.trim() === '') {
          set({ notice: { kind: 'error', message: 'Enter your username to sign in.' } })
          return false
        }
        if (password === '') {
          set({ notice: { kind: 'error', message: 'Enter your password to sign in.' } })
          return false
        }
        const { id, signal } = startProbe()
        set({ loginBusy: true, notice: null, bootError: null, accountNotice: null, retryAt: null })
        let opened: OpenedSession
        try {
          opened = await postAuthLogin(username, password, { fetchImpl, signal })
        } catch (cause: unknown) {
          if (id !== sequence) return false
          const failure = toAuthFailure(cause)
          const message = describeSignInFailure(failure)
          if (failure.kind === 'rate_limited') {
            const seconds = failure.retryAfterSeconds
            set({
              loginBusy: false,
              notice: { kind: 'error', message },
              // Only a valid Retry-After seeds a manual retry deadline; the
              // store never retries by itself.
              retryAt: seconds !== null ? now() + seconds * 1000 : null,
            })
            return false
          }
          set({ loginBusy: false, notice: { kind: 'error', message } })
          return false
        }
        if (id !== sequence) return false
        openSession(id, opened.user, opened.sessionRef)
        return true
      },

      async logout() {
        const current = get()
        if (current.phase !== 'ready' || current.loginBusy || current.accountBusy !== null) return false
        const ref = activeRef
        const { id, signal } = startProbe()
        set({ accountBusy: 'logout', accountNotice: null })
        try {
          await postAuthLogout({ fetchImpl, signal })
        } catch (cause: unknown) {
          if (id !== sequence) return false
          const failure = toAuthFailure(cause)
          if (failure.kind === 'unauthorized') {
            // The daemon already dropped this session: the requested outcome
            // (signed out) is achieved locally as an explicit expiry.
            closeSession({ kind: 'expired', message: describeSessionExpired(failure) })
            return true
          }
          // Uncertain write: the session may still be alive server-side. Keep
          // the session open; an explicit retry is the reconciliation.
          set({
            accountBusy: null,
            accountNotice: { kind: 'error', message: describeAccountFailure('logout', failure) },
          })
          return false
        }
        if (id !== sequence) return false
        clearPendingMarker(ref)
        closeSession(null)
        return true
      },

      async changePassword(currentPassword, nextPassword) {
        const current = get()
        if (current.phase !== 'ready' || current.loginBusy || current.accountBusy !== null) return false
        // An uncertain change must be reconciled first: retrying blind could
        // rotate the password a second time or mask the earlier outcome.
        if (current.passwordChangePending !== null) return false
        if (currentPassword === '') {
          set({ accountNotice: { kind: 'error', message: 'Enter your current password.' } })
          return false
        }
        const issue = passwordProblem(nextPassword)
        if (issue !== null) {
          set({ accountNotice: { kind: 'error', message: describePasswordProblem(issue) } })
          return false
        }
        // An abort or reload can leave the write committed.
        const ref = activeRef
        if (ref !== null) writePasswordPendingRef(ref)
        const { id, signal } = startProbe()
        set({ accountBusy: 'password', accountNotice: null })
        try {
          await postAuthPassword(currentPassword, nextPassword, { fetchImpl, signal })
        } catch (cause: unknown) {
          if (id !== sequence) return false
          const failure: AuthFailure = toAuthFailure(cause)
          const uncertain = isUncertainWrite(toApiFailure(failure))
          if (!uncertain) clearPendingMarker(ref)
          if (failure.kind === 'unauthorized' && failure.code === 'invalid_credentials') {
            // Wrong current password: the daemon verified and refused while
            // the session stays active and usable.
            set({
              accountBusy: null,
              accountNotice: { kind: 'error', message: describeWrongCurrentPassword(failure) },
            })
            return false
          }
          if (failure.kind === 'unauthorized' && failure.code === 'unauthorized') {
            // The daemon named the session itself as invalid: terminal expiry,
            // cache cleared.
            closeSession({ kind: 'expired', message: describeSessionExpired(failure) })
            return false
          }
          if (failure.kind === 'unauthorized') {
            // Check the current session once with the same operation guard.
            let status: AuthStatus
            try {
              status = await fetchAuthStatus({ fetchImpl, signal, secrets: [currentPassword, nextPassword] })
            } catch (probeCause: unknown) {
              if (id !== sequence) return false
              set({
                accountBusy: null,
                accountNotice: {
                  kind: 'error',
                  message: describeAmbiguousPasswordCheckFailure(failure, toAuthFailure(probeCause)),
                },
              })
              return false
            }
            if (id !== sequence) return false
            if (status.user !== null && status.user.id === current.user?.id) {
              // The same account may now be using a replacement cookie.
              activeRef = status.sessionRef ?? activeRef
              set({
                accountBusy: null,
                accountNotice: { kind: 'error', message: describeAmbiguousPasswordRejection(failure) },
              })
            } else {
              closeSession({ kind: 'expired', message: describeAmbiguousPasswordExpiry(failure) })
            }
            return false
          }
          if (uncertain) {
            const message = describePasswordChangePending(failure)
            set({
              accountBusy: null,
              passwordChangePending: message,
              accountNotice: { kind: 'error', message },
            })
            return false
          }
          set({
            accountBusy: null,
            accountNotice: { kind: 'error', message: describeAccountFailure('password', failure) },
          })
          return false
        }
        if (id !== sequence) return false
        clearPendingMarker(ref)
        set({ accountBusy: null, accountNotice: { kind: 'success', message: PASSWORD_UPDATED_MESSAGE } })
        return true
      },

      reconcilePasswordChange(result) {
        const current = get()
        if (current.phase !== 'ready' || current.accountBusy !== null || current.passwordChangePending === null) {
          return false
        }
        clearPendingMarker(activeRef)
        set({
          passwordChangePending: null,
          accountNotice: result === 'new' ? { kind: 'success', message: PASSWORD_CHANGE_CONFIRMED_MESSAGE } : null,
        })
        return true
      },

      expire(reason = DEFAULT_EXPIRED_MESSAGE) {
        if (get().phase === 'ready') closeSession({ kind: 'expired', message: reason })
      },

      beginResync(sessionId) {
        const state = get()
        // Only the captured, still-current session recovers: late frames from
        // a dead session are dropped here and by the upstream sessionId guard.
        if (state.phase !== 'ready' || state.sessionId !== sessionId) return false
        // Coalesce: a resync while a recovery refetch is already running must
        // not reset, cancel or postpone its in-flight retry schedule.
        if (state.resync?.status === 'recovering') return false
        set({ resync: { status: 'recovering', cause: RESYNC_SEED_CAUSE } })
        stopWatchingSnapshot()
        unsubscribeSnapshot = cache.getQueryCache().subscribe((event) => {
          if (event.type !== 'updated' || event.action.type !== 'success') return
          // A cookie-authenticated session starts without a seeded node query.
          if (event.query !== cache.getQueryCache().find({ queryKey: NODE_INFO_KEY, exact: true })) return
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
        const state = get()
        if (state.sessionId !== sessionId) return
        if (state.resync?.status !== 'recovering') return
        set({ resync: { ...state.resync, cause } })
      },

      failResync(cause, sessionId) {
        const state = get()
        if (state.sessionId !== sessionId) return
        if (state.resync?.status !== 'recovering') return
        set({ resync: { ...state.resync, status: 'failed', cause } })
      },
    }
  })

  return store
}

/** Application-wide singleton. */
export const useSessionStore = createSessionStore()
