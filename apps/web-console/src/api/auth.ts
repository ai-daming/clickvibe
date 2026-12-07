import { type ApiFailure, asApiFailure } from '@/lib/api-error'
import { getJsonResponse, NODE_INFO_TIMEOUT_MS, writeJson } from '@/lib/http'

export const AUTH_STATUS_PATH = '/api/v1/auth/status'
export const AUTH_SETUP_PATH = '/api/v1/auth/setup'
export const AUTH_LOGIN_PATH = '/api/v1/auth/login'
export const AUTH_LOGOUT_PATH = '/api/v1/auth/logout'
export const AUTH_PASSWORD_PATH = '/api/v1/auth/password'
export const AUTH_REQUEST_TIMEOUT_MS = NODE_INFO_TIMEOUT_MS

export interface WebUser {
  id: number
  username: string
  role: string
}

export interface AuthStatus {
  initialized: boolean
  authenticated: boolean
  user: WebUser | null
  /** Non-authorizing session reference from the authenticated response. */
  sessionRef: string | null
}

/** A successful sign-in or setup: the public user plus optional ref metadata. */
export interface OpenedSession {
  user: WebUser
  sessionRef: string | null
}

export type AuthFailure =
  | { kind: 'unauthorized'; status: 401; code: string; message: string }
  | { kind: 'conflict'; status: 409; code: string; message: string }
  | { kind: 'rate_limited'; status: 429; code: string; message: string; retryAfterSeconds: number | null }
  | { kind: 'rejected'; status: number; code: string; message: string }
  | Extract<ApiFailure, { kind: 'malformed' | 'network' }>

interface AuthCallOptions {
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
  secrets?: readonly string[] | undefined
}

function authFailure(cause: unknown, options: AuthCallOptions): never {
  options.signal?.throwIfAborted()
  const failure = asApiFailure(cause)
  if (failure.kind === 'network') throw failure
  const { message = '' } = failure
  const code = 'code' in failure ? (failure.code ?? '') : ''
  if (failure.kind === 'unauthorized') {
    throw { kind: 'unauthorized', status: 401, code, message } satisfies AuthFailure
  }
  const { status } = failure
  if (status === 409) throw { kind: 'conflict', status, code, message } satisfies AuthFailure
  if (status === 429) {
    throw {
      kind: 'rate_limited',
      status,
      code,
      message,
      retryAfterSeconds: failure.retryAfterSeconds ?? null,
    } satisfies AuthFailure
  }
  if (failure.kind === 'malformed') throw failure
  throw { kind: 'rejected', status, code, message } satisfies AuthFailure
}

function malformed(status: number, message: string): never {
  throw { kind: 'malformed', status, message } satisfies AuthFailure
}

function parseUser(value: unknown, status: number): WebUser {
  if (typeof value === 'object' && value !== null) {
    const { id, username, role } = value as Partial<WebUser>
    if (typeof id === 'number' && Number.isInteger(id) && typeof username === 'string' && typeof role === 'string') {
      return { id, username, role }
    }
  }
  return malformed(status, 'The daemon returned an unexpected user payload.')
}

/** The current web authentication state, based on the browser's cookie. */
export async function fetchAuthStatus(options: AuthCallOptions = {}): Promise<AuthStatus> {
  const { data, status, sessionRef } = await getJsonResponse<unknown>({ path: AUTH_STATUS_PATH, ...options }).catch(
    (cause) => authFailure(cause, options),
  )
  if (status !== 200 || typeof data !== 'object' || data === null) {
    return malformed(status, 'The daemon returned an unexpected session status.')
  }
  const { initialized, authenticated, user } = data as Partial<AuthStatus>
  if (
    typeof initialized !== 'boolean' ||
    typeof authenticated !== 'boolean' ||
    (authenticated && !initialized) ||
    (!authenticated && user !== undefined)
  ) {
    return malformed(status, 'The daemon returned an unexpected session status.')
  }
  return {
    initialized,
    authenticated,
    user: authenticated ? parseUser(user, status) : null,
    sessionRef: authenticated ? sessionRef : null,
  }
}

async function openSession(
  path: string,
  expectedStatus: number,
  username: string,
  password: string,
  options: AuthCallOptions,
): Promise<OpenedSession> {
  const { data, status, sessionRef } = await writeJson<unknown>({
    ...options,
    method: 'POST',
    path,
    body: { username, password },
    secrets: [password],
  }).catch((cause) => authFailure(cause, options))
  if (status !== expectedStatus) return malformed(status, 'The daemon returned an unexpected sign-in response.')
  return { user: parseUser(data, status), sessionRef }
}

export function postAuthSetup(
  username: string,
  password: string,
  options: AuthCallOptions = {},
): Promise<OpenedSession> {
  return openSession(AUTH_SETUP_PATH, 201, username, password, options)
}

export function postAuthLogin(
  username: string,
  password: string,
  options: AuthCallOptions = {},
): Promise<OpenedSession> {
  return openSession(AUTH_LOGIN_PATH, 200, username, password, options)
}

async function updateSession(
  path: string,
  options: AuthCallOptions,
  body?: { current_password: string; new_password: string },
): Promise<void> {
  const { status } = await writeJson<undefined>({
    ...options,
    method: 'POST',
    path,
    noContent: true,
    ...(body && {
      body,
      secrets: [body.current_password, body.new_password],
      unauthorizedCodes: ['invalid_credentials', 'unauthorized'],
    }),
  }).catch((cause) => authFailure(cause, options))
  if (status !== 204) malformed(status, 'Expected the daemon to acknowledge this request with HTTP 204.')
}

export function postAuthLogout(options: AuthCallOptions = {}): Promise<void> {
  return updateSession(AUTH_LOGOUT_PATH, options)
}

export function postAuthPassword(
  currentPassword: string,
  newPassword: string,
  options: AuthCallOptions = {},
): Promise<void> {
  return updateSession(AUTH_PASSWORD_PATH, options, { current_password: currentPassword, new_password: newPassword })
}
