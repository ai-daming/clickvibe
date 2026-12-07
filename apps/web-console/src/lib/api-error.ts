export const MAX_DIAGNOSTIC_CHARS = 280

export type ApiFailure =
  | { kind: 'unauthorized'; status?: 401; code?: string; message?: string; retryAfterSeconds?: number }
  | { kind: 'server'; status: number; code: string; message: string; retryAfterSeconds?: number }
  | { kind: 'malformed'; status: number; message: string; retryAfterSeconds?: number }
  | { kind: 'network'; cause: string; retryAfterSeconds?: number }

export type Secrets = string | readonly string[]

export function asApiFailure(cause: unknown, secrets: Secrets = ''): ApiFailure {
  if (
    typeof cause === 'object' &&
    cause !== null &&
    'kind' in cause &&
    (cause.kind === 'unauthorized' || cause.kind === 'server' || cause.kind === 'malformed' || cause.kind === 'network')
  ) {
    return cause as ApiFailure
  }
  return networkFailure(cause, secrets)
}

export function isRetryable(failure: ApiFailure): boolean {
  return (
    failure.kind === 'network' || ((failure.kind === 'server' || failure.kind === 'malformed') && failure.status >= 500)
  )
}

export function toSingleLine(text: string, maxChars = MAX_DIAGNOSTIC_CHARS): string {
  const line = text.replace(/[\p{Cc}\p{Cf}\s]+/gu, ' ').trim()
  return line.length > maxChars ? `${line.slice(0, maxChars - 1)}…` : line
}

export function redactSecrets(text: string, secrets: Secrets = ''): string {
  const values = typeof secrets === 'string' ? [secrets] : secrets
  const variants = values
    .filter(Boolean)
    .flatMap((secret) => [secret, JSON.stringify(secret).slice(1, -1)])
    .sort((left, right) => right.length - left.length)
    .map((secret) => secret.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))
  const safe = variants.length ? text.replace(new RegExp(variants.join('|'), 'g'), '***') : text
  return (
    safe
      .replace(/\b((?:https?|socks5h?):\/\/)[^/\s?#"'<>]+@/gi, '$1***@')
      .replace(/\b(?:gh[pousr]|github_pat|sk_(?:live|test)|xox[baprs])[-_][\w-]+/gi, '***')
      .replace(/\beyJ[\w-]+\.[\w-]+\.[\w-]+\b/g, '***')
      // Bearer/basic credentials: redact the value unless it is the plaintext
      // word `token` standing alone — at end, whitespace or prose delimiters
      // (`Bearer token,` / `token)`), with sentence punctuation counting only
      // when itself followed by a delimiter or end (`Bearer token.` stays
      // prose; `Bearer token.foo` is treated as a credential).
      .replace(
        /\b(bearer|basic)\s+(?!token(?=$|\s|[,;)\]}'"]|[.,!?:](?=$|\s|[,;)\]}'"])))(?:"[^"]*"|'[^']*'|[^\s"',;()<>]+)/gi,
        '$1 ***',
      )
      .replace(
        /\b([\w.-]*(?:password|passwd|token|secret|api[ _-]?key|authorization|cookie))["']?\s*[:=]\s*(?!bearer\s|basic\s)(?:"[^"]*"|'[^']*'|[^\s&;,)}]+)/gi,
        '$1=***',
      )
  )
}

export function parseDaemonError(status: number, body: string, secrets: Secrets = ''): ApiFailure {
  let parsed: { error?: { code?: unknown; message?: unknown } } | undefined
  try {
    parsed = JSON.parse(body)
  } catch {
    // A reverse proxy can return HTML or an empty body.
  }
  const rawCode = parsed?.error?.code
  // The password endpoint uses this fixed code to distinguish a rejected
  // password from session expiry, even if a submitted value matches the code.
  const code = status === 401 && rawCode === 'invalid_credentials' ? rawCode : safeField(rawCode, secrets, 64)
  const message = safeField(parsed?.error?.message, secrets, 192)
  if (status === 401) return { kind: 'unauthorized', code, message }
  if (code || message) return { kind: 'server', status, code, message }
  return { kind: 'malformed', status, message: 'Expected a Daemon JSON error response.' }
}

function safeField(value: unknown, secrets: Secrets, limit: number): string {
  return typeof value === 'string' ? toSingleLine(redactSecrets(value, secrets), limit) : ''
}

/**
 * A failure for a response whose error body never completed (the read failed
 * outright or hit the deadline): the trusted HTTP status is kept — a 401
 * stays terminal unauthorized — and the original read cause is preserved as
 * a bounded, redacted, single-line message via the existing safeField
 * pipeline. The partial body itself is never exposed.
 */
export function knownStatusBodyFailure(status: number, cause: unknown, secrets: Secrets = ''): ApiFailure {
  const detail =
    safeField(cause instanceof Error ? cause.message : String(cause ?? ''), secrets, 192) ||
    'The error body read failed.'
  if (status === 401) return { kind: 'unauthorized', status, message: detail }
  return { kind: 'server', status, code: '', message: detail }
}

export function networkFailure(cause: unknown, secrets: Secrets = ''): ApiFailure {
  const detail = cause instanceof Error ? cause.message : String(cause ?? '')
  return {
    kind: 'network',
    cause: safeField(detail, secrets, 160) || 'request failed before a response was received',
  }
}

function describe(prefix: string, detail: string, action: string): string {
  if (!detail) return `${prefix}. ${action}`
  const clipped = toSingleLine(detail, MAX_DIAGNOSTIC_CHARS - prefix.length - action.length - 4)
  return `${prefix}: ${clipped} ${action}`
}

export function describeSessionFailure(failure: ApiFailure): string {
  switch (failure.kind) {
    case 'unauthorized':
      return describe(
        `Your session has expired (HTTP 401 ${failure.code || 'unauthorized'})`,
        failure.message || '',
        'Sign in again to continue.',
      )
    case 'server':
      return describe(
        `Lost contact with the daemon (HTTP ${failure.status}${failure.code ? ` ${failure.code}` : ''})`,
        failure.message,
        'Check the daemon if the problem persists.',
      )
    case 'network':
      return describe('Lost contact with the daemon', failure.cause, 'Check that the daemon is running and reachable.')
    case 'malformed':
      return describe(
        `The daemon returned an unexpected response (HTTP ${failure.status})`,
        failure.message,
        'Check the daemon or proxy.',
      )
  }
}

/** Show the cause of a control operation, with recovery guidance chosen by its caller. */
export function describeControlFailure(phase: string, failure: ApiFailure, guidance = ''): string {
  const detail =
    failure.kind === 'network' ? failure.cause : failure.message || ('code' in failure ? failure.code : '') || ''
  const status = failure.kind === 'network' ? '' : ` (HTTP ${failure.status ?? 401})`
  const diagnostic = toSingleLine(
    `${phase} failed${status}.${detail ? ` ${detail}` : ''}`,
    MAX_DIAGNOSTIC_CHARS - guidance.length - 1,
  )
  return guidance ? `${diagnostic} ${guidance}` : diagnostic
}

export function isUncertainWrite(failure: ApiFailure): boolean {
  if (failure.kind === 'network') return true
  if (failure.kind === 'unauthorized') return false
  return failure.status >= 500 || failure.status === 408 || (failure.status >= 200 && failure.status < 300)
}
