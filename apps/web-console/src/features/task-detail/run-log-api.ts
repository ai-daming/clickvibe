import { type ApiFailure, knownStatusBodyFailure, networkFailure, parseDaemonError } from '@/lib/api-error'
import { authorizationHeaders, createRequestDeadline, raceWithDeadline } from '@/lib/http'

const PAGE_SIZE = 200
const REQUEST_TIMEOUT_MS = 10_000

interface RunLogRequest {
  taskId: string
  runId: number
  token: string
  signal: AbortSignal
  fetchImpl?: typeof fetch
}

export interface RunLogPage {
  lines: string[]
  nextOffset: number
  hasMore: boolean
}

function malformed(status: number, message: string): ApiFailure {
  return { kind: 'malformed', status, message }
}

async function getRunLog(
  { taskId, runId, token, signal, fetchImpl = fetch }: RunLogRequest,
  query: string,
  accept: string,
) {
  signal.throwIfAborted()
  const deadline = createRequestDeadline(REQUEST_TIMEOUT_MS, signal)
  try {
    let pending: Promise<Response> | undefined
    let response: Response
    try {
      pending = fetchImpl(`/api/v1/tasks/${encodeURIComponent(taskId)}/runs/${runId}/logs?${query}`, {
        method: 'GET',
        headers: { ...authorizationHeaders(token), Accept: accept },
        signal: deadline.signal,
        credentials: 'omit',
        cache: 'no-store',
        redirect: 'error',
      })
      response = await raceWithDeadline(pending, deadline)
    } catch (cause) {
      void pending?.then((late) => late.body?.cancel()).catch(() => {})
      signal.throwIfAborted()
      throw networkFailure(cause, token)
    }

    let body: string
    try {
      // Preserve UTF-8 BOM and all line contents in the NDJSON view.
      const bytes = await raceWithDeadline(response.arrayBuffer(), deadline)
      body = new TextDecoder('utf-8', { ignoreBOM: true }).decode(bytes)
    } catch (cause) {
      signal.throwIfAborted()
      if (!response.ok) throw knownStatusBodyFailure(response.status, cause, token)
      throw networkFailure(cause, token)
    }
    signal.throwIfAborted()
    if (!response.ok) throw parseDaemonError(response.status, body, token)
    return { response, body }
  } finally {
    deadline.dispose()
  }
}

export async function fetchRunLogPage(request: RunLogRequest, offset: number): Promise<RunLogPage> {
  const { response, body } = await getRunLog(request, `offset=${offset}&limit=${PAGE_SIZE}`, 'application/x-ndjson')
  const lines = body === '' ? [] : body.split('\n')
  if (body.endsWith('\n')) lines.pop()
  const cursor = response.headers.get('X-Next-Offset')
  const hasMore = response.headers.get('X-Has-More')
  const nextOffset = Number(cursor)
  if (
    cursor === null ||
    !/^\d+$/.test(cursor) ||
    !Number.isSafeInteger(nextOffset) ||
    nextOffset !== offset + lines.length ||
    lines.length > PAGE_SIZE ||
    (hasMore !== 'true' && hasMore !== 'false') ||
    (hasMore === 'true' && lines.length === 0)
  ) {
    throw malformed(response.status, 'The run log returned invalid paging headers.')
  }
  return { lines, nextOffset, hasMore: hasMore === 'true' }
}

export async function fetchRunPrompt(request: RunLogRequest): Promise<string> {
  const { response, body } = await getRunLog(request, 'prompt=true', 'text/markdown')
  if (response.headers.get('Content-Type')?.split(';')[0]?.trim() !== 'text/markdown') {
    throw malformed(response.status, 'Expected a Markdown run prompt.')
  }
  return body
}
