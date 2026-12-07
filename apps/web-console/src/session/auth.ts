import type { AuthFailure } from '@/api/auth'
import type { ApiFailure } from '@/lib/api-error'
import { asApiFailure, describeSessionFailure, MAX_DIAGNOSTIC_CHARS, toSingleLine } from '@/lib/api-error'

export const PASSWORD_UPDATED_MESSAGE = 'Password updated. Other signed-in sessions were signed out.'

export const PASSWORD_CHANGE_CONFIRMED_MESSAGE = 'Sign-in with the new password confirmed.'

function compose(prefix: string, detail: string, action: string): string {
  if (!detail) return `${prefix}. ${action}`
  const budget = MAX_DIAGNOSTIC_CHARS - prefix.length - action.length - 4
  if (budget <= 0) return `${prefix}. ${action}`
  return `${prefix}: ${toSingleLine(detail, budget)} ${action}`
}

function statusLabel(failure: Extract<AuthFailure, { status: number }>): string {
  return `HTTP ${failure.status}${'code' in failure && failure.code ? ` ${failure.code}` : ''}`
}

function isAuthFailure(cause: unknown): cause is AuthFailure {
  return (
    typeof cause === 'object' &&
    cause !== null &&
    'kind' in cause &&
    (cause.kind === 'unauthorized' ||
      cause.kind === 'conflict' ||
      cause.kind === 'rate_limited' ||
      cause.kind === 'rejected' ||
      cause.kind === 'malformed' ||
      cause.kind === 'network')
  )
}

/** Narrow an unknown thrown cause onto the structured auth failure union. */
export function toAuthFailure(cause: unknown): AuthFailure {
  if (isAuthFailure(cause)) return cause
  const failure = asApiFailure(cause)
  return failure.kind === 'network'
    ? failure
    : { kind: 'network', cause: 'request failed before a response was received' }
}

/** Convert any thrown cause (auth or generic) onto the shared ApiFailure union. */
export function toApiFailure(cause: unknown): ApiFailure {
  if (!isAuthFailure(cause)) return asApiFailure(cause)
  switch (cause.kind) {
    case 'unauthorized':
      return { kind: 'unauthorized', status: 401, code: cause.code, message: cause.message }
    case 'conflict':
    case 'rate_limited':
    case 'rejected':
      return { kind: 'server', status: cause.status, code: cause.code, message: cause.message }
    case 'malformed':
      return { kind: 'malformed', status: cause.status, message: cause.message }
    case 'network':
      return { kind: 'network', cause: cause.cause }
  }
}

/** Boot-status probe failure: "lost contact" framing with the preserved cause. */
export function describeBootFailure(failure: AuthFailure): string {
  return describeSessionFailure(toApiFailure(failure))
}

/** Terminal 401 while signed in: expired-session framing for the close notice. */
export function describeSessionExpired(failure: AuthFailure): string {
  return describeSessionFailure(toApiFailure(failure))
}

/** User-facing message for a rejected sign-in (never 429-auto-retried). */
export function describeSignInFailure(failure: AuthFailure): string {
  switch (failure.kind) {
    case 'unauthorized':
      return compose(
        'The daemon rejected this sign-in (HTTP 401)',
        failure.message,
        'Check the username and password, then try again.',
      )
    case 'rate_limited':
      return compose(
        `Too many sign-in attempts (HTTP 429 ${failure.code || 'rate_limited'})`,
        failure.message,
        failure.retryAfterSeconds !== null
          ? `Wait ${failure.retryAfterSeconds}s, then try again.`
          : 'Wait for the cooldown to end, then try again.',
      )
    case 'conflict':
      return compose(
        `Web console is already initialized (HTTP 409 ${failure.code || 'already_initialized'})`,
        failure.message,
        'Sign in to continue.',
      )
    case 'rejected':
      if (failure.status === 403) {
        return compose(
          `The daemon requires a same-origin request (HTTP 403 ${failure.code || 'csrf_rejected'})`,
          failure.message,
          'Reload the page and try again.',
        )
      }
      if (failure.status >= 500) {
        return compose(
          `The daemon failed while verifying the sign-in (${statusLabel(failure)})`,
          failure.message,
          'Retry, then check the daemon logs if it persists.',
        )
      }
      return compose(
        `The daemon rejected the sign-in details (${statusLabel(failure)})`,
        failure.message,
        'Check the username and password, then try again.',
      )
    case 'network':
      return compose(
        'Cannot reach the daemon',
        failure.cause,
        'Check that the daemon is running and reachable, then retry.',
      )
    case 'malformed':
      return compose(
        `The daemon returned an unexpected response (HTTP ${failure.status})`,
        failure.message,
        'Check the daemon or proxy, then retry.',
      )
  }
}

/** User-facing message for a rejected first-admin setup (409 lands as conflict). */
export function describeSetupFailure(failure: AuthFailure): string {
  switch (failure.kind) {
    case 'conflict':
      return compose(
        `Web console is already initialized (HTTP 409 ${failure.code || 'already_initialized'})`,
        failure.message,
        'Sign in to continue.',
      )
    case 'unauthorized':
      return compose(
        `The daemon rejected this setup (${statusLabel(failure)})`,
        failure.message,
        'Reload the page and try again.',
      )
    case 'rate_limited':
      return describeSignInFailure(failure)
    case 'rejected':
      if (failure.status === 403) {
        return compose(
          `The daemon requires a same-origin request (HTTP 403 ${failure.code || 'csrf_rejected'})`,
          failure.message,
          'Reload the page and try again.',
        )
      }
      if (failure.status >= 500) {
        return compose(
          `The daemon failed to create the administrator account (${statusLabel(failure)})`,
          failure.message,
          'Retry. If the account was already created, reload the page to sign in instead.',
        )
      }
      return compose(
        `The daemon rejected these details (${statusLabel(failure)})`,
        failure.message,
        'Check the username and password rules, then try again.',
      )
    case 'network':
      return compose(
        'Cannot reach the daemon',
        failure.cause,
        'Check that the daemon is running and reachable, then retry. If the account was already created, reload the page to sign in instead.',
      )
    case 'malformed':
      return compose(
        `The daemon returned an unexpected response (HTTP ${failure.status})`,
        failure.message,
        'Reload the page and try again.',
      )
  }
}

/** User-facing message for a failed account write; the session itself stays open. */
export function describeAccountFailure(action: 'logout' | 'password', failure: AuthFailure): string {
  switch (failure.kind) {
    case 'rejected':
      if (failure.status === 403) {
        return compose(
          `The daemon requires a same-origin request (HTTP 403 ${failure.code || 'csrf_rejected'})`,
          failure.message,
          'Reload the page and try again.',
        )
      }
      if (action === 'password' && failure.status === 400) {
        return compose(
          `The daemon rejected the new password (${statusLabel(failure)})`,
          failure.message,
          'Check the new password rules, then try again.',
        )
      }
      return compose(
        failure.status >= 500
          ? action === 'logout'
            ? `The daemon failed to sign out (${statusLabel(failure)})`
            : `The daemon failed to update the password (${statusLabel(failure)})`
          : `The ${action} request failed (${statusLabel(failure)})`,
        failure.message,
        action === 'logout'
          ? 'Your session may still be active. Check the connection, then retry sign-out.'
          : 'Retry. If the change already succeeded, other signed-in sessions may now be signed out.',
      )
    case 'conflict':
    case 'rate_limited':
    case 'unauthorized':
      return compose(
        `The ${action} request failed (${statusLabel(failure)})`,
        failure.message,
        action === 'logout'
          ? 'Your session may still be active. Check the connection, then retry sign-out.'
          : 'Retry. If the change already succeeded, other signed-in sessions may now be signed out.',
      )
    case 'network':
      return compose(
        'Cannot reach the daemon',
        failure.cause,
        action === 'logout'
          ? 'Your session may still be active. Check the connection, then retry sign-out.'
          : 'Check the connection, then retry. If the change already succeeded, other signed-in sessions may now be signed out.',
      )
    case 'malformed':
      return compose(
        `The daemon returned an unexpected response (HTTP ${failure.status})`,
        failure.message,
        'Reload the page and try again.',
      )
  }
}

/** Wrong current password: the session stays active and the form stays usable. */
export function describeWrongCurrentPassword(failure: AuthFailure): string {
  const message = failure.kind === 'unauthorized' ? failure.message : ''
  return compose(
    'The daemon rejected the current password (HTTP 401)',
    message,
    'Check the current password, then try again.',
  )
}

function diagnosticOf(failure: AuthFailure): string {
  if (failure.kind === 'network') return failure.cause
  return failure.message || statusLabel(failure)
}

type UnauthorizedFailure = Extract<AuthFailure, { kind: 'unauthorized' }>

function ambiguousPasswordCause(failure: UnauthorizedFailure): string {
  return failure.message || 'The response lacked a recognized daemon error code.'
}

export function describeAmbiguousPasswordRejection(failure: UnauthorizedFailure): string {
  return compose(
    'The password change returned an unclear HTTP 401',
    ambiguousPasswordCause(failure),
    'You are still signed in. Check the daemon or proxy before trying again.',
  )
}

export function describeAmbiguousPasswordExpiry(failure: UnauthorizedFailure): string {
  return compose(
    'Your previous session is no longer active (HTTP 401)',
    ambiguousPasswordCause(failure),
    'Sign in again to continue.',
  )
}

export function describeAmbiguousPasswordCheckFailure(failure: UnauthorizedFailure, probe: AuthFailure): string {
  // Bound each cause separately so both are visible.
  const original = toSingleLine(ambiguousPasswordCause(failure), 55)
  const probeCause = toSingleLine(diagnosticOf(probe), 55)
  return compose(
    'The password change returned an unclear HTTP 401',
    `${original}; the session status check also failed: ${probeCause}`,
    'Keep this session open and check the daemon or proxy.',
  )
}

export function describePasswordChangePending(failure: AuthFailure): string {
  const httpStatus = failure.kind === 'network' ? '' : ` (${statusLabel(failure)})`
  return compose(
    `Password change outcome pending confirmation${httpStatus}`,
    diagnosticOf(failure),
    'Verify which password works before making another change.',
  )
}

export function describePasswordPendingRestore(): string {
  return 'Password change outcome pending confirmation. Verify which password works before making another change.'
}
