import { type ApiFailure, networkFailure, parseDaemonError } from './api-error'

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

export interface JsonGetOptions {
  token: string
  path: string
  fetchImpl?: typeof fetch | undefined
  signal?: AbortSignal | undefined
}

/** GET a JSON resource; maps every failure mode onto a bounded ApiFailure. */
export async function getJson<T>({ token, path, fetchImpl = fetch, signal }: JsonGetOptions): Promise<T> {
  let response: Response
  try {
    response = await fetchImpl(path, {
      method: 'GET',
      headers: authorizationHeaders(token),
      signal: signal ?? null,
      credentials: 'omit',
      cache: 'no-store',
      redirect: 'error',
    })
  } catch (cause: unknown) {
    if (signal?.aborted) throw cause
    throw networkFailure(cause, token)
  }

  const bodyText = await readBody(response, token, signal)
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
}

async function readBody(response: Response, token: string, signal?: AbortSignal): Promise<string> {
  try {
    return await response.text()
  } catch (cause: unknown) {
    if (signal?.aborted) throw cause
    if (response.ok) throw networkFailure(cause, token)
    return ''
  }
}

/** Authorization headers for both JSON and SSE requests. */
export function authorizationHeaders(token: string): Record<string, string> {
  return {
    Authorization: `Bearer ${token}`,
    Accept: 'application/json, text/event-stream;q=0.9, */*;q=0.5',
  }
}
