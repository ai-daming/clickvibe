import { type ApiFailure, knownStatusBodyFailure, networkFailure, parseDaemonError } from './api-error'

/**
 * Minimal relative-path JSON GET client for the daemon control API.
 *
 * Invariants:
 * - Only absolute-path URLs (`/api/v1/...`) are sent: the same bundle works
 *   behind 127.0.0.1:7857 and any reverse-proxied domain.
 * - The token travels exclusively in the `Authorization: Bearer` header —
 *   never in the URL, never in a query string, never via EventSource.
 */

export const NODE_INFO_PATH = '/api/v1/node/info'
export const EVENTS_STREAM_PATH = '/api/v1/events/stream'

/**
 * One sensible overall budget for a node-info GET: response headers and body
 * share a single deadline, so a hung daemon or proxy surfaces as a bounded,
 * actionable network timeout instead of an indefinitely pending request.
 */
export const NODE_INFO_TIMEOUT_MS = 10_000

export interface JsonGetOptions {
  token: string
  path: string
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
}

/**
 * One overall deadline for a single request: response headers and body share
 * it. The caller's abort signal keeps working and wins immediately; expiry
 * aborts the in-flight request and is reported as a network timeout.
 */
export interface RequestDeadline {
  readonly signal: AbortSignal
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
export async function getJson<T>({ token, path, fetchImpl = fetch, signal }: JsonGetOptions): Promise<T> {
  // An already-aborted caller must not reach the network at all.
  if (signal?.aborted) throw signal.reason
  const deadline = createRequestDeadline(NODE_INFO_TIMEOUT_MS, signal)
  try {
    let pending: Promise<Response> | undefined
    let response: Response
    try {
      // The race reaps injected fetches that ignore abort signals, so even a
      // hung implementation cannot stall past the single overall deadline.
      pending = fetchImpl(path, {
        method: 'GET',
        headers: authorizationHeaders(token),
        signal: deadline.signal,
        credentials: 'omit',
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
      if (deadline.timedOut) throw requestTimeoutFailure()
      throw networkFailure(cause, token)
    }

    const bodyText = await readBody(response, token, deadline, signal)
    if (!response.ok) {
      throw parseDaemonError(response.status, bodyText, token)
    }
    try {
      return JSON.parse(bodyText) as T
    } catch {
      throw {
        kind: 'malformed',
        status: response.status,
        message: 'Expected a JSON node snapshot.',
      } satisfies ApiFailure
    }
  } finally {
    deadline.dispose()
  }
}

function requestTimeoutFailure(): ApiFailure {
  return { kind: 'network', cause: `timed out after ${NODE_INFO_TIMEOUT_MS / 1000}s (request deadline)` }
}

async function readBody(
  response: Response,
  token: string,
  deadline: RequestDeadline,
  signal: AbortSignal | undefined,
): Promise<string> {
  try {
    return await raceWithDeadline(response.text(), deadline)
  } catch (cause: unknown) {
    if (signal?.aborted) throw cause
    if (!response.ok) throw knownStatusBodyFailure(response.status, cause, token)
    if (deadline.timedOut) throw requestTimeoutFailure()
    throw networkFailure(cause, token)
  }
}

/** Authorization headers for both JSON and SSE requests. */
export function authorizationHeaders(token: string): Record<string, string> {
  return {
    Authorization: `Bearer ${token}`,
    Accept: 'application/json, text/event-stream;q=0.9, */*;q=0.5',
  }
}
