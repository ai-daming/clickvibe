// Loopback cookie-auth fixture mirroring the daemon's web auth contract
// (apps/daemon/internal/api/web_auth.go + docs/contracts/daemon-api.openapi.yaml
// paths auth). Implemented shapes:
// - GET  /api/v1/auth/status   → { initialized, authenticated, user? }, no auth required.
// - POST /api/v1/auth/setup    → first admin + session (201), 409 once initialized.
// - POST /api/v1/auth/login    → session cookie on success, 401 invalid_credentials,
//                                short fixture cooldown: next attempt 429 + Retry-After.
// - POST /api/v1/auth/password → 204 keeps the current session, 401 wrong current password,
//                                other sessions of the account are revoked.
// - POST /api/v1/auth/logout   → 204, presented session revoked, cookie cleared (Max-Age=0).
// - GET  /qa/auth-requests     → { requests } safe audit ledger (see record()).
// - POST /qa/auth-expire       → revokes every session for marker-protected 401 testing.
//
// Deliberate auth failures answer with the exact daemon error envelope while the
// wire status stays 200 plus an X-QA-Auth-Status marker — but only in blank mode
// (blank: true); otherwise real status codes go out. Session tokens and passwords
// are never written to any ledger: entries carry booleans only.
//
// The session cookie is clickvibe_session, HttpOnly, SameSite=Lax, Path=/, without
// Secure because the loopback fixture serves plain HTTP.
import { createHash, randomBytes } from 'node:crypto'
import { FIXTURE_PASSWORD, FIXTURE_USERNAME } from './auth-helpers.mjs'

export const SESSION_COOKIE = 'clickvibe_session'

const SESSION_TTL_MS = 30 * 24 * 60 * 60 * 1000
const MAX_AUTH_BODY = 4096
const LOGIN_COOLDOWN_MS = 2000

const ERROR_MESSAGES = {
  unauthorized: 'missing or invalid web session',
  invalid_request: 'invalid request',
  invalid_credentials: 'invalid credentials',
  csrf_rejected: 'same-origin request required',
  already_initialized: 'web auth is already initialized',
  rate_limited: 'Too many login attempts. Try again after the Retry-After delay.',
}

function rawHeaderValues(req, name) {
  const lower = name.toLowerCase()
  const values = []
  for (let index = 0; index < req.rawHeaders.length; index += 2) {
    if (req.rawHeaders[index].toLowerCase() === lower) values.push(req.rawHeaders[index + 1])
  }
  return values
}

/** Daemon NormalizeUsername: trim ASCII whitespace, lowercase, 1–64 host-safe bytes. */
function normalizeUsername(value) {
  const normalized = value.trim().toLowerCase()
  return /^[a-z0-9][a-z0-9._-]{0,63}$/.test(normalized) ? normalized : null
}

/** Daemon NewWebPassword: 12–72 UTF-8 bytes, NUL forbidden, whitespace preserved. */
function validatePassword(value) {
  if (typeof value !== 'string') return false
  const bytes = Buffer.byteLength(value, 'utf8')
  return bytes >= 12 && bytes <= 72 && !value.includes('\0')
}

function sessionCookieHeader(value, maxAge) {
  return `${SESSION_COOKIE}=${value}; Path=/; Max-Age=${maxAge}; HttpOnly; SameSite=Lax`
}

function clearSessionCookieHeader() {
  return `${SESSION_COOKIE}=; Path=/; Max-Age=0; HttpOnly; SameSite=Lax`
}

/**
 * Daemon csrfAllowed: duplicate or malformed same-origin evidence is rejected.
 * Session-cookie writes require evidence; public auth endpoints (setup/login)
 * also accept clients that send neither header.
 */
function csrfAllowed(req, public_) {
  const fetchSites = rawHeaderValues(req, 'sec-fetch-site')
  const origins = rawHeaderValues(req, 'origin')
  if (fetchSites.length > 1 || origins.length > 1) return false
  let fetchSame = false
  if (fetchSites.length === 1) {
    if (fetchSites[0] === 'same-origin') fetchSame = true
    else if (fetchSites[0] !== 'none') return false
  }
  if (origins.length === 1) return sameOrigin(req, origins[0])
  return fetchSame || (public_ === true && fetchSites.length === 0)
}

function sameOrigin(req, origin) {
  return origin === 'http://' + req.headers.host
}

/**
 * Strict daemon authFields reader: exactly one application/json Content-Type,
 * at most 4096 bytes of valid UTF-8, one JSON object with exactly the two
 * expected string fields (no duplicates, no unknown keys). Resolves null when
 * the shape is invalid; callers answer 400 invalid_request.
 */
async function readAuthFields(req, first, second) {
  const types = rawHeaderValues(req, 'content-type')
  if (types.length !== 1) return null
  if (types[0].split(';')[0].trim().toLowerCase() !== 'application/json') return null
  const chunks = []
  let total = 0
  try {
    for await (const chunk of req) {
      total += chunk.length
      if (total > MAX_AUTH_BODY) return null
      chunks.push(chunk)
    }
  } catch {
    return null
  }
  let text
  try {
    text = new TextDecoder('utf-8', { fatal: true }).decode(Buffer.concat(chunks))
  } catch {
    return null
  }
  let parsed
  try {
    parsed = JSON.parse(text)
  } catch {
    return null
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) return null
  const keys = Object.keys(parsed)
  if (keys.length !== 2 || !keys.includes(first) || !keys.includes(second)) return null
  if (typeof parsed[first] !== 'string' || typeof parsed[second] !== 'string') return null
  return { [first]: parsed[first], [second]: parsed[second] }
}

export function createAuthFixture({ blank = false, sendJSON }) {
  /** Safe audit ledger: method/path/status + booleans only, never secret values. */
  const requests = []
  /** value → { expiresAt, sessionRef } for active sessions; values are 43-char base64url. */
  const sessions = new Map()
  /** null until setup; { username, password } afterwards. Never logged. */
  let account = blank ? null : { username: FIXTURE_USERNAME, password: FIXTURE_PASSWORD }
  /** Login cooldown window: further attempts get 429 until this instant passes. */
  let loginLockedUntil = 0
  let loseNextPasswordAck = false

  const userOf = () => (account === null ? null : { id: 1, username: account.username, role: 'admin' })

  function sessionOf(req) {
    const header = req.headers.cookie
    const matches = []
    if (typeof header === 'string' && header !== '') {
      for (const part of header.split(';')) {
        const equals = part.indexOf('=')
        if (equals === -1 || part.slice(0, equals).trim() !== SESSION_COOKIE) continue
        matches.push(part.slice(equals + 1).trim())
      }
    }
    const entry = matches.length === 1 ? sessions.get(matches[0]) : undefined
    return {
      value: matches.length === 1 ? matches[0] : null,
      present: matches.length > 0,
      sessionRef: entry?.sessionRef,
      valid: entry !== undefined && entry.expiresAt > Date.now(),
    }
  }

  /** Wire-ledger booleans for protected API requests; never cookie/token values. */
  function metadata(req) {
    const session = sessionOf(req)
    return {
      authorizationPresent: rawHeaderValues(req, 'authorization').length > 0,
      sessionPresent: session.present,
      sessionValid: session.valid,
    }
  }

  /** Auth-ledger entry: method/path/status + shape and matching booleans only. */
  function record(req, pathname, status, fields) {
    requests.push({ method: req.method, path: pathname, status, ...fields, ...metadata(req) })
  }

  /** Deliberate auth failure: daemon envelope, marker-wrapped to wire 200 in blank mode. */
  function reject(res, status, code, message, extraHeaders = {}) {
    const body = JSON.stringify({ error: { code, message } })
    const headers = {
      'Content-Type': 'application/json; charset=utf-8',
      'Cache-Control': 'no-store',
      ...extraHeaders,
    }
    const expectedFailure = blank && [401, 409, 429, 503].includes(status)
    if (expectedFailure) headers['X-QA-Auth-Status'] = String(status)
    res.writeHead(expectedFailure ? 200 : status, headers)
    res.end(body)
  }

  function sendNoContent(res) {
    res.writeHead(204, { 'Cache-Control': 'no-store' })
    res.end()
  }

  function createSession(res) {
    const raw = randomBytes(32)
    const value = raw.toString('base64url')
    const digest = createHash('sha256').update(raw).digest()
    const sessionRef = createHash('sha256')
      .update('clickvibe/daemon/web-session-ref/v1')
      .update(digest)
      .digest()
      .subarray(0, 16)
      .toString('base64url')
    sessions.set(value, { expiresAt: Date.now() + SESSION_TTL_MS, sessionRef })
    res.setHeader('ClickVibe-Session-Ref', sessionRef)
    res.setHeader('Set-Cookie', sessionCookieHeader(value, Math.floor(SESSION_TTL_MS / 1000)))
  }

  function revokeAllSessions() {
    const revoked = sessions.size
    sessions.clear()
    return revoked
  }

  function methodNotAllowed(req, res, pathname) {
    record(req, pathname, 405, { bodyValid: true })
    sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'method not allowed' } })
    return true
  }

  function handleStatus(req, res, pathname) {
    const session = sessionOf(req)
    const user = session.valid ? userOf() : null
    const body = { initialized: account !== null, authenticated: user !== null }
    if (user !== null) {
      body.user = user
      res.setHeader('ClickVibe-Session-Ref', session.sessionRef)
    }
    record(req, pathname, 200, { bodyValid: true })
    sendJSON(res, 200, body)
  }

  async function handleSetup(req, res, pathname) {
    if (!csrfAllowed(req, true)) {
      record(req, pathname, 403, { bodyValid: false })
      reject(res, 403, 'csrf_rejected', ERROR_MESSAGES.csrf_rejected)
      return
    }
    const fields = await readAuthFields(req, 'username', 'password')
    if (fields === null) {
      record(req, pathname, 400, { bodyValid: false })
      reject(res, 400, 'invalid_request', ERROR_MESSAGES.invalid_request)
      return
    }
    const username = normalizeUsername(fields.username)
    const passwordOk = validatePassword(fields.password)
    const matches = {
      bodyValid: true,
      usernameMatches: username === FIXTURE_USERNAME,
      passwordMatches: fields.password === FIXTURE_PASSWORD,
    }
    if (account !== null) {
      record(req, pathname, 409, matches)
      reject(res, 409, 'already_initialized', ERROR_MESSAGES.already_initialized)
      return
    }
    if (username === null || !passwordOk) {
      record(req, pathname, 400, matches)
      reject(res, 400, 'invalid_request', ERROR_MESSAGES.invalid_request)
      return
    }
    account = { username, password: fields.password }
    createSession(res)
    record(req, pathname, 201, matches)
    sendJSON(res, 201, userOf())
  }

  async function handleLogin(req, res, pathname) {
    if (!csrfAllowed(req, true)) {
      record(req, pathname, 403, { bodyValid: false })
      reject(res, 403, 'csrf_rejected', ERROR_MESSAGES.csrf_rejected)
      return
    }
    const fields = await readAuthFields(req, 'username', 'password')
    if (fields === null) {
      record(req, pathname, 400, { bodyValid: false })
      reject(res, 400, 'invalid_request', ERROR_MESSAGES.invalid_request)
      return
    }
    const matches = {
      bodyValid: true,
      usernameMatches: account !== null && normalizeUsername(fields.username) === account.username,
      passwordMatches: account !== null && fields.password === account.password,
    }
    const now = Date.now()
    if (now < loginLockedUntil) {
      const seconds = Math.max(1, Math.ceil((loginLockedUntil - now) / 1000))
      record(req, pathname, 429, matches)
      reject(res, 429, 'rate_limited', ERROR_MESSAGES.rate_limited, { 'Retry-After': String(seconds) })
      return
    }
    if (account === null || !matches.usernameMatches || !matches.passwordMatches) {
      // Fixture cooldown: one invalid attempt starts a short lockout.
      loginLockedUntil = now + LOGIN_COOLDOWN_MS
      record(req, pathname, 401, matches)
      reject(res, 401, 'invalid_credentials', ERROR_MESSAGES.invalid_credentials)
      return
    }
    loginLockedUntil = 0
    createSession(res)
    record(req, pathname, 200, matches)
    sendJSON(res, 200, userOf())
  }

  function handleLogout(req, res, pathname) {
    const session = sessionOf(req)
    if (!session.valid) {
      record(req, pathname, 401, { bodyValid: true })
      reject(res, 401, 'unauthorized', ERROR_MESSAGES.unauthorized)
      return
    }
    if (!csrfAllowed(req, false)) {
      record(req, pathname, 403, { bodyValid: true })
      reject(res, 403, 'csrf_rejected', ERROR_MESSAGES.csrf_rejected)
      return
    }
    // The daemon expects no body for logout.
    const bodyValid = req.headers['transfer-encoding'] === undefined && Number(req.headers['content-length'] ?? 0) === 0
    record(req, pathname, 204, { bodyValid })
    sessions.delete(session.value)
    res.setHeader('Set-Cookie', clearSessionCookieHeader())
    sendNoContent(res)
  }

  async function handlePassword(req, res, pathname) {
    const session = sessionOf(req)
    if (!session.valid) {
      record(req, pathname, 401, { bodyValid: false })
      reject(res, 401, 'unauthorized', ERROR_MESSAGES.unauthorized)
      return
    }
    if (!csrfAllowed(req, false)) {
      record(req, pathname, 403, { bodyValid: false })
      reject(res, 403, 'csrf_rejected', ERROR_MESSAGES.csrf_rejected)
      return
    }
    const fields = await readAuthFields(req, 'current_password', 'new_password')
    const matches = {
      bodyValid: fields !== null,
      currentPasswordMatches: fields !== null && fields.current_password === account.password,
      newPasswordValid: fields !== null && validatePassword(fields.new_password),
    }
    if (fields === null || !matches.newPasswordValid) {
      record(req, pathname, 400, matches)
      reject(res, 400, 'invalid_request', ERROR_MESSAGES.invalid_request)
      return
    }
    if (!matches.currentPasswordMatches) {
      record(req, pathname, 401, matches)
      reject(res, 401, 'invalid_credentials', ERROR_MESSAGES.invalid_credentials)
      return
    }
    account = { ...account, password: fields.new_password }
    // Daemon semantics: other sessions of the account die, the current one lives.
    for (const value of [...sessions.keys()]) {
      if (value !== session.value) sessions.delete(value)
    }
    if (loseNextPasswordAck) {
      loseNextPasswordAck = false
      record(req, pathname, 503, { ...matches, applied: true })
      reject(res, 503, 'upstream_unavailable', 'The proxy lost the password change acknowledgement.')
      return
    }
    record(req, pathname, 204, matches)
    sendNoContent(res)
  }

  /**
   * Handles the auth endpoints plus the /qa auth control routes; returns false
   * for anything else so the caller keeps its normal dispatch. Auth endpoint
   * traffic must go through here before generic API handling so the protected
   * wire ledger stays free of it.
   */
  async function handle(req, res, url) {
    const pathname = url.pathname
    if (blank && pathname === '/qa/auth-lose-next-password-ack' && req.method === 'POST') {
      loseNextPasswordAck = true
      sendJSON(res, 200, { armed: true })
      return true
    }
    if (pathname === '/qa/auth-requests') {
      if (req.method !== 'GET') {
        sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
        return true
      }
      sendJSON(res, 200, { requests })
      return true
    }
    if (pathname === '/qa/auth-expire') {
      if (req.method !== 'POST') {
        sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'POST only' } })
        return true
      }
      sendJSON(res, 200, { expired: revokeAllSessions() })
      return true
    }
    if (pathname.startsWith('/api/v1/auth/') && metadata(req).authorizationPresent) {
      record(req, pathname, 400, { bodyValid: false })
      reject(res, 400, 'unexpected_authorization', 'Fixture requires cookie authentication')
      return true
    }
    switch (pathname) {
      case '/api/v1/auth/status':
        if (req.method !== 'GET') return methodNotAllowed(req, res, pathname)
        handleStatus(req, res, pathname)
        return true
      case '/api/v1/auth/setup':
        if (req.method !== 'POST') return methodNotAllowed(req, res, pathname)
        await handleSetup(req, res, pathname)
        return true
      case '/api/v1/auth/login':
        if (req.method !== 'POST') return methodNotAllowed(req, res, pathname)
        await handleLogin(req, res, pathname)
        return true
      case '/api/v1/auth/logout':
        if (req.method !== 'POST') return methodNotAllowed(req, res, pathname)
        handleLogout(req, res, pathname)
        return true
      case '/api/v1/auth/password':
        if (req.method !== 'POST') return methodNotAllowed(req, res, pathname)
        await handlePassword(req, res, pathname)
        return true
      default:
        return false
    }
  }

  return {
    handle,
    metadata,
    reject,
    writeAllowed: (req) => !['POST', 'PUT', 'PATCH', 'DELETE'].includes(req.method) || csrfAllowed(req, false),
  }
}
