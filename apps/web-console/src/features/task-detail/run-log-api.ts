import {
  type ApiFailure,
  asApiFailure,
  knownStatusBodyFailure,
  networkFailure,
  parseDaemonError,
} from '@/lib/api-error'
import { authorizationHeaders, createRequestDeadline, type RequestDeadline, raceWithDeadline } from '@/lib/http'
import { RUN_LOG_PAGE_SIZE, RUN_LOG_WINDOW_BYTES, type RunLogLine } from './run-log-window'

// The daemon's scanner caps each line, including the delimiter, at 16 MiB.
// A larger wire line cannot come from a supported daemon log. Fail explicitly.
export const MAX_RUN_LOG_LINE_BYTES = 16 * 1024 * 1024
export const MAX_RUN_PROMPT_BYTES = 2 * 1024 * 1024
const MAX_ERROR_BYTES = 64 * 1024
const REQUEST_TIMEOUT_MS = 10_000

interface RunLogRequest {
  taskId: string
  runId: number
  token: string
  signal: AbortSignal
  fetchImpl?: typeof fetch
}

export interface RunLogPage {
  lines: RunLogLine[]
  nextOffset: number
  hasMore: boolean
}

function malformed(status: number, message: string): ApiFailure {
  return { kind: 'malformed', status, message }
}

async function streamBody(body: Response['body'], deadline: RequestDeadline, consume: (chunk: Uint8Array) => boolean) {
  if (!body) return
  const reader = body.getReader()
  let finished = false
  try {
    while (true) {
      const { done, value } = await raceWithDeadline(reader.read(), deadline)
      if (done) {
        finished = true
        return
      }
      if (!consume(value)) return
    }
  } finally {
    if (!finished) void reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

// Coalesce small transport chunks before decoding so a fragmented stream
// cannot create one retained string fragment per wire byte. At completion a
// line may briefly hold both the decoded pieces and the assembled string.
class StreamText {
  private readonly decoder = new TextDecoder('utf-8', { ignoreBOM: true })
  private readonly scratch = new Uint8Array(16 * 1024)
  private parts: string[] = []
  private used = 0

  append(bytes: Uint8Array) {
    let offset = 0
    while (offset < bytes.length) {
      const length = Math.min(bytes.length - offset, this.scratch.length - this.used)
      this.scratch.set(bytes.subarray(offset, offset + length), this.used)
      offset += length
      this.used += length
      if (this.used === this.scratch.length) {
        this.parts.push(this.decoder.decode(this.scratch, { stream: true }))
        this.used = 0
      }
    }
  }

  finish() {
    this.parts.push(this.decoder.decode(this.scratch.subarray(0, this.used)))
    const text = this.parts.join('')
    this.parts = []
    this.used = 0
    return text
  }
}

async function readText(response: Response, deadline: RequestDeadline, cap: number, name: string) {
  const text = new StreamText()
  let bytes = 0
  await streamBody(response.body, deadline, (chunk) => {
    bytes += chunk.byteLength
    if (bytes > cap) throw new Error(`The ${name} exceeds its ${cap}-byte limit.`)
    text.append(chunk)
    return true
  })
  return text.finish()
}

async function getRunLog<T>(
  { taskId, runId, token, signal, fetchImpl = fetch }: RunLogRequest,
  query: string,
  accept: string,
  read: (response: Response, deadline: RequestDeadline) => Promise<T>,
) {
  signal.throwIfAborted()
  const deadline = createRequestDeadline(REQUEST_TIMEOUT_MS, signal)
  let pending: Promise<Response> | undefined
  let response: Response | undefined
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
    if (!response.ok) {
      let body: string
      try {
        body = await readText(response, deadline, MAX_ERROR_BYTES, 'run log error response')
      } catch (cause) {
        signal.throwIfAborted()
        throw knownStatusBodyFailure(response.status, cause, token)
      }
      throw parseDaemonError(response.status, body, token)
    }
    const result = await read(response, deadline)
    signal.throwIfAborted()
    return result
  } catch (cause) {
    if (response && !response.bodyUsed) void response.body?.cancel().catch(() => {})
    if (!response) void pending?.then((late) => late.body?.cancel()).catch(() => {})
    signal.throwIfAborted()
    throw response ? asApiFailure(cause, token) : networkFailure(cause, token)
  } finally {
    deadline.dispose()
  }
}

async function readLogPage(response: Response, deadline: RequestDeadline, offset: number, limit: number) {
  const cursor = response.headers.get('X-Next-Offset')
  const hasMore = response.headers.get('X-Has-More')
  const nextOffset = Number(cursor)
  const expectedRows = nextOffset - offset
  const invalidPaging = () => malformed(response.status, 'The run log returned invalid paging headers.')
  if (
    cursor === null ||
    !/^\d+$/.test(cursor) ||
    !Number.isSafeInteger(nextOffset) ||
    expectedRows < 0 ||
    expectedRows > limit ||
    (hasMore !== 'true' && hasMore !== 'false') ||
    (hasMore === 'true' && expectedRows === 0)
  )
    throw invalidPaging()

  // The wire can contain up to a page of 16 MiB rows. Cancel as soon as the
  // next row exceeds the byte budget and resume from that same absolute row.
  const lines: RunLogLine[] = []
  const text = new StreamText()
  let bytes = 0
  let lineBytes = 0
  let limited = false

  function finishLine() {
    lines.push({ raw: text.finish(), bytes: lineBytes })
    bytes += lineBytes
    lineBytes = 0
  }

  await streamBody(response.body, deadline, (chunk) => {
    let begin = 0
    while (begin < chunk.length) {
      if (lines.length >= expectedRows) throw invalidPaging()
      const newline = chunk.indexOf(10, begin)
      const end = newline === -1 ? chunk.length : newline
      lineBytes += end - begin
      if (lines.length > 0 && bytes + lineBytes > RUN_LOG_WINDOW_BYTES) {
        limited = true
        return false
      }
      if (lineBytes > MAX_RUN_LOG_LINE_BYTES) {
        throw malformed(response.status, `Run log line ${offset + 1} exceeds the supported 16 MiB line size.`)
      }
      if (end > begin) text.append(chunk.subarray(begin, end))
      if (newline === -1) break
      finishLine()
      begin = end + 1
    }
    return true
  })
  if (limited) return { lines, nextOffset: offset + lines.length, hasMore: true }
  if (lineBytes > 0) finishLine()
  if (lines.length !== expectedRows) throw invalidPaging()
  return { lines, nextOffset, hasMore: hasMore === 'true' }
}

export function fetchRunLogPage(
  request: RunLogRequest,
  offset: number,
  limit = RUN_LOG_PAGE_SIZE,
): Promise<RunLogPage> {
  if (
    !Number.isSafeInteger(offset) ||
    offset < 0 ||
    !Number.isInteger(limit) ||
    limit < 1 ||
    limit > RUN_LOG_PAGE_SIZE
  ) {
    return Promise.reject(malformed(0, 'Invalid run log range.'))
  }
  return getRunLog(request, `offset=${offset}&limit=${limit}`, 'application/x-ndjson', (response, deadline) =>
    readLogPage(response, deadline, offset, limit),
  )
}

export function fetchRunPrompt(request: RunLogRequest): Promise<string> {
  return getRunLog(request, 'prompt=true', 'text/markdown', async (response, deadline) => {
    if (response.headers.get('Content-Type')?.split(';')[0]?.trim() !== 'text/markdown') {
      throw malformed(response.status, 'Expected a Markdown run prompt.')
    }
    try {
      return await readText(response, deadline, MAX_RUN_PROMPT_BYTES, 'run prompt')
    } catch (cause) {
      if (cause instanceof Error && cause.message.startsWith('The run prompt exceeds')) {
        throw malformed(response.status, cause.message)
      }
      throw cause
    }
  })
}
