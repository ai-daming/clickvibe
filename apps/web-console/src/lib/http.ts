import { type ApiFailure, knownStatusBodyFailure, networkFailure, parseDaemonError } from './api-error'

/**
 * Relative-path JSON client for the daemon control API.
 *
 * Invariants:
 * - Only absolute-path URLs (`/api/v1/...`) are sent: the same bundle works
 *   behind 127.0.0.1:7857 and any reverse-proxied domain.
 * - Transport is the browser session cookie: every request goes out with
 *   `credentials: 'same-origin'` and carries no `Authorization` header, no
 *   token in the URL or query string, and never an `EventSource`.
 * - The optional `secrets` list is used to redact diagnostics.
 */

export const NODE_INFO_PATH = '/api/v1/node/info'
export const EVENTS_STREAM_PATH = '/api/v1/events/stream'

export const SESSION_REF_HEADER = 'ClickVibe-Session-Ref'

export function isSessionRef(value: string): boolean {
  return /^[A-Za-z0-9_-]{22}$/.test(value)
}

function sessionRefHeader(headers: Headers): string | null {
  const raw = headers.get(SESSION_REF_HEADER)
  return raw !== null && isSessionRef(raw) ? raw : null
}

/**
 * One sensible overall budget for a node-info GET: response headers and body
 * share a single deadline, so a hung daemon or proxy surfaces as a bounded,
 * actionable network timeout instead of an indefinitely pending request.
 */
export const NODE_INFO_TIMEOUT_MS = 10_000

export interface JsonGetOptions {
  path: string
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
  timeoutMs?: number
  /** Credential material to redact from surfaced diagnostics. */
  secrets?: readonly string[] | undefined
}

interface JsonWriteOptions extends Omit<JsonGetOptions, 'timeoutMs'> {
  method: 'POST' | 'PUT'
  idempotencyKey?: string
  readJournalStatus?: boolean
  /** Allowlisted protocol codes used to choose write recovery actions. */
  exactErrorCodes?: readonly string[]
  ifMatch?: string
  noContent?: boolean
  /** Exact protocol codes that distinguish a rejected write from an expired session. */
  unauthorizedCodes?: readonly string[]
}

type JsonWriteRequest = JsonWriteOptions &
  ({ body?: unknown; serializedBody?: never } | { body?: never; serializedBody: string })

type JsonRequestOptions =
  | (JsonGetOptions & {
      method?: 'GET'
      body?: never
      serializedBody?: never
      idempotencyKey?: never
      readJournalStatus?: never
      exactErrorCodes?: never
      ifMatch?: never
      noContent?: never
      unauthorizedCodes?: never
    })
  | JsonWriteRequest

interface JsonResponse<T> {
  data: T
  etag: string | null
  status: number
  journalUnconfirmed?: true
  /** Non-authorizing session reference from the response. */
  sessionRef: string | null
}

/**
 * One overall deadline for a single request: response headers and body share
 * it. The caller's abort signal keeps working and wins immediately; expiry
 * aborts the in-flight request and is reported as a network timeout.
 */
export interface RequestDeadline {
  readonly signal: AbortSignal
  readonly timeoutMs: number
  /** True once the countdown expired (not when the caller aborted). */
  readonly timedOut: boolean
  /** Freeze the countdown while keeping caller-abort propagation alive. */
  holdTimer(): void
  /** Stop the countdown and detach from the caller's abort signal. */
  dispose(): void
}

export function createRequestDeadline(timeoutMs: number, caller?: AbortSignal | undefined): RequestDeadline {
  const controller = new AbortController()
  const expiry = new DOMException(`deadline exceeded after ${Math.round(timeoutMs / 1000)}s`, 'TimeoutError')
  let timedOut = false
  let timer: ReturnType<typeof setTimeout> | undefined = setTimeout(() => {
    timedOut = true
    controller.abort(expiry)
  }, timeoutMs)
  const propagateCallerAbort = () => controller.abort(caller?.reason)
  if (caller?.aborted) propagateCallerAbort()
  else caller?.addEventListener('abort', propagateCallerAbort, { once: true })
  const deadline: RequestDeadline = {
    signal: controller.signal,
    timeoutMs,
    get timedOut() {
      return timedOut
    },
    holdTimer() {
      if (timer !== undefined) {
        clearTimeout(timer)
        timer = undefined
      }
    },
    dispose() {
      deadline.holdTimer()
      caller?.removeEventListener('abort', propagateCallerAbort)
    },
  }
  return deadline
}

/**
 * Reject with the deadline's reason if it expires before `promise` settles.
 * The temporary abort listener is always detached once the race settles, so
 * neither timers nor listeners outlive the attempt.
 */
export function raceWithDeadline<T>(promise: Promise<T>, deadline: RequestDeadline): Promise<T> {
  let detach: (() => void) | undefined
  const expiry = new Promise<never>((_resolve, reject) => {
    const onAbort = () => reject(deadline.signal.reason)
    detach = () => deadline.signal.removeEventListener('abort', onAbort)
    if (deadline.signal.aborted) {
      onAbort()
      return
    }
    deadline.signal.addEventListener('abort', onAbort, { once: true })
  })
  return Promise.race([promise, expiry]).finally(detach)
}

/** GET a JSON resource; maps every failure mode onto a bounded ApiFailure. */
export async function getJson<T>(options: JsonGetOptions): Promise<T> {
  return (await getJsonResponse<T>(options)).data
}

export function getJsonResponse<T>(options: JsonGetOptions): Promise<JsonResponse<T>> {
  return requestJson<T>(options, options.timeoutMs)
}

export function writeJson<T>(options: JsonWriteRequest): Promise<JsonResponse<T>> {
  return requestJson<T>(options)
}

export function createIdempotencyKey(): string {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID()
  // Web Crypto still exposes getRandomValues on non-secure HTTP origins.
  const bytes = crypto.getRandomValues(new Uint8Array(16))
  return Array.from(bytes, (value) => value.toString(16).padStart(2, '0')).join('')
}

async function requestJson<T>(
  {
    path,
    fetchImpl = fetch,
    signal,
    secrets,
    method = 'GET',
    body: payload,
    serializedBody,
    idempotencyKey,
    readJournalStatus,
    exactErrorCodes,
    ifMatch,
    noContent,
    unauthorizedCodes,
  }: JsonRequestOptions,
  timeoutMs = NODE_INFO_TIMEOUT_MS,
): Promise<JsonResponse<T>> {
  // An already-aborted caller must not reach the network at all.
  if (signal?.aborted) throw signal.reason
  const deadline = createRequestDeadline(timeoutMs, signal)
  try {
    let pending: Promise<Response> | undefined
    let response: Response
    try {
      // The race reaps injected fetches that ignore abort signals, so even a
      // hung implementation cannot stall past the single overall deadline.
      const headers = daemonAcceptHeaders()
      const body = serializedBody ?? (payload === undefined ? undefined : JSON.stringify(payload))
      if (method !== 'GET') {
        headers['Idempotency-Key'] = idempotencyKey ?? createIdempotencyKey()
        if (ifMatch !== undefined) headers['If-Match'] = ifMatch
        if (body !== undefined) headers['Content-Type'] = 'application/json'
      }
      pending = fetchImpl(path, {
        method,
        headers,
        ...(body === undefined ? {} : { body }),
        signal: deadline.signal,
        // Cookie-authenticated transport: the session cookie rides only on
        // same-origin requests; cross-site sends stay credential-free.
        credentials: 'same-origin',
        cache: 'no-store',
        redirect: 'error',
      })
      response = await raceWithDeadline(pending, deadline)
    } catch (cause: unknown) {
      // A hung injected fetch may still resolve later; never leave its
      // body open once we have stopped waiting for it.
      if (pending !== undefined) {
        void pending
          .then((settled) => {
            void settled.body?.cancel().catch(() => {})
          })
          .catch(() => {})
      }
      if (signal?.aborted) throw cause
      if (deadline.timedOut) throw requestTimeoutFailure(deadline)
      throw networkFailure(cause, secrets)
    }

    if (noContent && response.status === 204) {
      return {
        data: undefined as T,
        etag: response.headers.get('ETag'),
        status: response.status,
        sessionRef: sessionRefHeader(response.headers),
      }
    }
    const journalUnconfirmed = readJournalStatus && response.headers.get('Idempotency-Status') === 'unconfirmed'
    const bodyText = await readBody(response, secrets, deadline, signal)
    if (!response.ok) {
      const failure = parseDaemonError(response.status, bodyText, secrets)
      if (failure.kind === 'unauthorized' && unauthorizedCodes !== undefined) {
        throw { ...failure, code: exactDaemonCode(bodyText, unauthorizedCodes) } satisfies ApiFailure
      }
      const normalized = withRetryAfter(
        exactErrorCodes !== undefined && failure.kind === 'server'
          ? { ...failure, code: exactDaemonCode(bodyText, exactErrorCodes) }
          : failure,
        response,
      )
      throw journalUnconfirmed ? { ...normalized, journalUnconfirmed: true } : normalized
    }
    try {
      return {
        data: JSON.parse(bodyText) as T,
        ...(journalUnconfirmed ? { journalUnconfirmed: true } : {}),
        etag: response.headers.get('ETag'),
        status: response.status,
        sessionRef: sessionRefHeader(response.headers),
      }
    } catch {
      throw {
        kind: 'malformed',
        status: response.status,
        message:
          path === NODE_INFO_PATH ? 'Expected a JSON node snapshot.' : 'Expected a JSON response from the daemon.',
      } satisfies ApiFailure
    }
  } finally {
    deadline.dispose()
  }
}

function exactDaemonCode(body: string, recognized: readonly string[]): string {
  try {
    const envelope = JSON.parse(body) as { error?: { code?: unknown } } | null
    return recognized.find((code) => code === envelope?.error?.code) ?? ''
  } catch {
    return ''
  }
}

function requestTimeoutFailure(deadline: RequestDeadline): ApiFailure {
  return { kind: 'network', cause: `timed out after ${deadline.timeoutMs / 1000}s (request deadline)` }
}

async function readBody(
  response: Response,
  secrets: readonly string[] | undefined,
  deadline: RequestDeadline,
  signal: AbortSignal | undefined,
): Promise<string> {
  try {
    return await raceWithDeadline(response.text(), deadline)
  } catch (cause: unknown) {
    if (signal?.aborted) throw cause
    if (!response.ok) throw withRetryAfter(knownStatusBodyFailure(response.status, cause, secrets), response)
    if (deadline.timedOut) throw requestTimeoutFailure(deadline)
    throw networkFailure(cause, secrets)
  }
}

/** Accept headers for JSON requests; SSE overrides with its own media type. */
export function daemonAcceptHeaders(): Record<string, string> {
  return {
    Accept: 'application/json, text/event-stream;q=0.9, */*;q=0.5',
  }
}

/** The daemon contract specifies Retry-After as positive delta seconds. */
function retryAfterSeconds(response: Response): number | undefined {
  const raw = response.headers.get('Retry-After')
  if (response.status !== 429 || raw === null || !/^\d+$/.test(raw)) return undefined
  const seconds = Number(raw)
  return Number.isSafeInteger(seconds) && seconds > 0 ? seconds : undefined
}

/** Surface the auth API's rate-limit wait on any failure carrying the header. */
function withRetryAfter(failure: ApiFailure, response: Response): ApiFailure {
  const seconds = retryAfterSeconds(response)
  return seconds === undefined ? failure : { ...failure, retryAfterSeconds: seconds }
}
