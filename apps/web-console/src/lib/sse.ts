/**
 * SSE client for `GET /api/v1/events/stream`.
 *
 * Uses `fetch` + `ReadableStream` (never `EventSource`) so the Bearer token
 * travels in the `Authorization` header. Handles UTF-8 chunk boundaries,
 * CR/LF/CRLF terminators (including CRLF split across chunks), comments,
 * multiline `data:` fields, `id:`/`retry:` fields, bounded exponential
 * backoff reconnects with `Last-Event-ID`, and the daemon's `event: resync`
 * recovery frame.
 *
 * Event IDs and the resync `stream_cursor` are handled as exact strings:
 * daemon cursors are int64 and must never pass through JS numbers.
 */

import { describeSessionFailure, parseDaemonError, redactSecrets, toSingleLine } from './api-error'
import { authorizationHeaders, EVENTS_STREAM_PATH } from './http'

export interface SSEMessage {
  /** Most recent committed event ID, or an empty string after a reset. */
  id: string
  /** `event:` field, or 'message' per the SSE default. */
  event: string
  /** `data:` lines joined with '\n'. */
  data: string
}

export type StreamStatus =
  | { state: 'connecting' }
  | { state: 'live' }
  | { state: 'reconnecting'; attempt: number; delayMs: number; reason: string }
  | { state: 'disconnected'; reason: string }
  | { state: 'unauthorized'; reason: string }

export interface ResyncFrame {
  /** Always "cursor_outside_window" from this daemon. */
  reason: string
  /** Exact int64 cursor string from the daemon; reconnects reuse it verbatim. */
  streamCursor: string
}

export interface EventStreamCallbacks {
  onEvent(message: SSEMessage): void
  onResync(resync: ResyncFrame): void
  onStatus(status: StreamStatus): void
  /** Terminal 401: the session is no longer valid; reconnecting must stop. */
  onUnauthorized(reason: string): void
}

export interface EventStreamOptions extends EventStreamCallbacks {
  token(): string
  lastEventId(): string
  setLastEventId(id: string): void
  fetchImpl?: typeof fetch
  /** Injectable delay for deterministic tests. */
  sleep?(ms: number): Promise<void>
  /** Injectable jitter source in [0, ratio) for deterministic tests. */
  random?(ratio: number): number
  baseDelayMs?: number
  maxDelayMs?: number
  maxAttempts?: number
  jitterRatio?: number
  /**
   * A connection that carried traffic and stayed open at least this long
   * counts as healthy and resets the backoff ladder on close. Instant
   * short-lived streams (or a bare `retry:` prelude) never reset it.
   */
  healthyOpenMs?: number
}

export interface EventStreamHandle {
  close(): void
}

const DEFAULTS = {
  baseDelayMs: 500,
  maxDelayMs: 15000,
  maxAttempts: 6,
  jitterRatio: 0,
  retryFieldFloorMs: 500,
  retryFieldCeilingMs: 30000,
  healthyOpenMs: 1000,
  /** Cap on error-body reads; redaction still runs on the raw bytes. */
  maxErrorBodyBytes: 32 * 1024,
}

/** int64 cursors are decimal digits, at most 19 of them (never negatives). */
const CURSOR_PATTERN = /^\d{1,19}$/
const CURSOR_MAX = '9223372036854775807'
const RESYNC_REASON = 'cursor_outside_window'

/**
 * Incremental SSE frame parser. Feed decoded text chunks; it yields complete
 * event frames. Handles CR, LF, CRLF (including a CRLF split across chunk
 * boundaries), comments, multiline data and keeps partial lines across
 * chunks. `retry:` hints are captured on the parser (they apply to the
 * connection, not to a single frame).
 */
export class SSEParser {
  private buffer = ''
  private dataLines: string[] = []
  private eventType = ''
  private eventId: string
  private skipLF = false
  lastEventId: string
  sawActivity = false
  retryMs: number | undefined

  constructor(lastEventId = '') {
    this.eventId = lastEventId
    this.lastEventId = lastEventId
  }

  /** Feed one decoded chunk; returns fully-terminated event frames. */
  push(text: string): SSEMessage[] {
    const events: SSEMessage[] = []
    if (!text) return events
    if (this.skipLF && text.startsWith('\n')) text = text.slice(1)
    this.skipLF = false
    this.buffer += text

    let start = 0
    for (;;) {
      const index = this.nextTerminator(start)
      if (index === -1) break
      const line = this.buffer.slice(start, index)
      start = index + 1
      if (this.buffer[index] === '\r') {
        if (this.buffer[start] === '\n') start += 1
        else if (start === this.buffer.length) this.skipLF = true
      }
      this.handleLine(line, events)
    }
    this.buffer = this.buffer.slice(start)
    return events
  }

  /** EOF: discard any incomplete event; partial frames are never dispatched. */
  flush(): void {
    this.buffer = ''
    this.dataLines = []
    this.eventType = ''
    this.eventId = this.lastEventId
    this.skipLF = false
  }

  private nextTerminator(from: number): number {
    const lf = this.buffer.indexOf('\n', from)
    const cr = this.buffer.indexOf('\r', from)
    if (lf === -1) return cr
    if (cr === -1) return lf
    return Math.min(lf, cr)
  }

  private handleLine(line: string, events: SSEMessage[]): void {
    // Comments (`:…`) are keep-alives; empty lines dispatch buffered frames.
    if (line === '') {
      this.dispatch(events)
      return
    }
    if (line.startsWith(':')) {
      this.sawActivity = true
      return
    }
    const colon = line.indexOf(':')
    const field = colon === -1 ? line : line.slice(0, colon)
    let value = colon === -1 ? '' : line.slice(colon + 1)
    if (value.startsWith(' ')) value = value.slice(1)
    switch (field) {
      case 'data':
        this.dataLines.push(value)
        break
      case 'event':
        this.eventType = value
        break
      case 'id':
        if (!value.includes('\u0000')) this.eventId = value
        break
      case 'retry': {
        if (/^\d+$/.test(value)) this.retryMs = Math.min(Number(value), DEFAULTS.retryFieldCeilingMs)
        break
      }
      default:
        break
    }
  }

  private dispatch(events: SSEMessage[]): void {
    this.lastEventId = this.eventId
    if (this.dataLines.length === 0) {
      this.eventType = ''
      return
    }
    this.sawActivity = true
    events.push({ id: this.eventId, event: this.eventType || 'message', data: this.dataLines.join('\n') })
    this.dataLines = []
    this.eventType = ''
  }
}

/** A resync cursor is a canonical nonnegative int64 decimal string. */
function isInt64Cursor(cursor: string): boolean {
  if (!CURSOR_PATTERN.test(cursor)) return false
  const digits = cursor.replace(/^0+(?=\d)/, '')
  if (digits.length > CURSOR_MAX.length) return false
  return digits.length < CURSOR_MAX.length || digits <= CURSOR_MAX
}

/** Validate the daemon's resync payload without ever converting the cursor. */
export function parseResyncFrame(data: string): ResyncFrame | undefined {
  try {
    const parsed = JSON.parse(data) as { reason?: unknown; stream_cursor?: unknown }
    const reason = typeof parsed.reason === 'string' ? parsed.reason : ''
    const cursor = typeof parsed.stream_cursor === 'string' ? parsed.stream_cursor : ''
    if (reason !== RESYNC_REASON || !isInt64Cursor(cursor)) return undefined
    return { reason, streamCursor: cursor }
  } catch {
    return undefined
  }
}

/**
 * Open and maintain the event stream until closed or a terminal 401.
 *
 * - Reconnects with bounded exponential backoff, resuming from the last
 *   received event id via the `Last-Event-ID` request header. The daemon's
 *   `retry:` hint acts as a sticky floor; the ladder still grows to
 *   `maxDelayMs`.
 * - Only connections that stayed healthy (traffic + open for at least
 *   `healthyOpenMs`) reset the ladder; a bare `retry:` prelude or an instant
 *   short-lived stream never does.
 * - On `event: resync` it validates the payload, adopts the exact
 *   `stream_cursor` string as the resume point and reconnects immediately.
 *   Repeated resyncs without a healthy connection in between fall onto the
 *   backoff ladder instead of spinning.
 * - On HTTP 401 it stops permanently and reports `unauthorized` with the
 *   session-expiry guidance; other HTTP errors surface the daemon's nested
 *   `error.code`/`error.message` (redacted, bounded) as the retry reason.
 */
export function connectEventStream(options: EventStreamOptions): EventStreamHandle {
  const fetchImpl = options.fetchImpl ?? fetch
  const random = options.random ?? ((ratio: number) => Math.random() * ratio)
  const baseDelayMs = options.baseDelayMs ?? DEFAULTS.baseDelayMs
  const maxDelayMs = options.maxDelayMs ?? DEFAULTS.maxDelayMs
  const maxAttempts = options.maxAttempts ?? DEFAULTS.maxAttempts
  const jitterRatio = options.jitterRatio ?? DEFAULTS.jitterRatio
  const healthyOpenMs = options.healthyOpenMs ?? DEFAULTS.healthyOpenMs

  const controller = new AbortController()
  let closed = false
  // Flips true once the current connection proves alive (first streamed
  // byte), so the status pill shows live while a healthy stream is open
  // rather than waiting for it to close.
  let liveEmitted = false
  let activeReader: ReadableStreamDefaultReader<Uint8Array> | undefined

  /** Cancel the in-flight body reader (fetch abort alone may leave it open). */
  const cancelReader = () => {
    const reader = activeReader
    activeReader = undefined
    if (!reader) return
    try {
      void reader.cancel().catch(() => {})
    } catch {
      // Reader already released; nothing to cancel.
    }
  }

  const close = () => {
    if (closed) return
    closed = true
    cancelReader()
    controller.abort()
  }

  // Sleep that resolves early when the stream is closed, so a logout during
  // a backoff wait reconnects (or stops) promptly.
  const defaultSleep = (ms: number): Promise<void> =>
    new Promise((resolve) => {
      if (closed) {
        resolve()
        return
      }
      function done() {
        clearTimeout(timer)
        controller.signal.removeEventListener('abort', done)
        resolve()
      }
      const timer = setTimeout(done, ms)
      controller.signal.addEventListener('abort', done, { once: true })
    })
  const sleep = options.sleep ?? defaultSleep

  // Redact first, bound second: a raw error must never be clipped around a
  // secret before the secret is replaced.
  const safeReason = (text: string): string => toSingleLine(redactSecrets(text, options.token()), 160)

  void run()

  async function run(): Promise<void> {
    let attempt = 0
    // The daemon's `retry:` hint persists as a floor across reconnects until
    // a newer hint replaces it.
    let serverHintMs: number | undefined
    let resyncStreak = 0
    for (;;) {
      if (closed) return
      if (attempt === 0) {
        options.onStatus({ state: 'connecting' })
      }
      // Each connection may prove itself live again on its first byte.
      liveEmitted = false
      const startedAt = performance.now()
      const outcome = await openStream()
      if (closed) return
      if (outcome.kind === 'retry' && outcome.retryHintMs !== undefined) {
        serverHintMs = outcome.retryHintMs
      }
      const healthy =
        outcome.kind === 'retry' && outcome.sawTraffic === true && performance.now() - startedAt >= healthyOpenMs
      if (healthy) {
        attempt = 0
        resyncStreak = 0
      }

      switch (outcome.kind) {
        case 'unauthorized':
          options.onStatus({ state: 'unauthorized', reason: outcome.reason })
          options.onUnauthorized(outcome.reason)
          return
        case 'resync': {
          // Resume exactly from the daemon-provided cursor string.
          options.setLastEventId(outcome.streamCursor)
          if (resyncStreak === 0) {
            // First valid resync: reconnect immediately so the caller can
            // re-pull a consistent snapshot without waiting.
            resyncStreak = 1
            attempt = 0
            continue
          }
          // Repeated resyncs without a healthy connection in between would
          // spin; schedule them on the bounded backoff ladder instead.
          resyncStreak += 1
          attempt += 1
          if (attempt > maxAttempts) {
            options.onStatus({
              state: 'disconnected',
              reason: safeReason(`daemon repeated resync; gave up after ${maxAttempts} reconnect attempts`),
            })
            return
          }
          const delayMs = nextDelay(attempt - 1, serverHintMs)
          options.onStatus({
            state: 'reconnecting',
            attempt,
            delayMs,
            reason: safeReason('daemon requested resync (cursor_outside_window)'),
          })
          await sleep(delayMs)
          if (closed) return
          continue
        }
        case 'disconnected':
          options.onStatus({ state: 'disconnected', reason: safeReason(outcome.reason) })
          return
        case 'retry':
          break
      }

      attempt += 1
      if (attempt > maxAttempts) {
        options.onStatus({
          state: 'disconnected',
          reason: safeReason(`${outcome.reason}; gave up after ${maxAttempts} reconnect attempts`),
        })
        return
      }
      const delayMs = nextDelay(attempt - 1, serverHintMs)
      options.onStatus({
        state: 'reconnecting',
        attempt,
        delayMs,
        reason: safeReason(outcome.reason),
      })
      await sleep(delayMs)
      if (closed) return
    }
  }

  function nextDelay(previousAttempt: number, retryHintMs: number | undefined): number {
    // Exponential growth always continues up to maxDelayMs; a sticky retry
    // hint only raises the floor of each step.
    const exponential = Math.min(maxDelayMs, baseDelayMs * 2 ** Math.min(previousAttempt, 16))
    let floor = 0
    if (retryHintMs !== undefined) {
      floor = Math.min(Math.max(retryHintMs, DEFAULTS.retryFieldFloorMs), DEFAULTS.retryFieldCeilingMs)
    }
    const jitter = jitterRatio > 0 ? random(exponential * jitterRatio) : 0
    return Math.round(Math.min(maxDelayMs, Math.max(floor, exponential + jitter)))
  }

  type OpenOutcome =
    | { kind: 'unauthorized'; reason: string }
    | { kind: 'disconnected'; reason: string }
    | { kind: 'resync'; streamCursor: string }
    | { kind: 'retry'; reason: string; retryHintMs?: number | undefined; sawTraffic?: boolean | undefined }

  async function openStream(): Promise<OpenOutcome> {
    const token = options.token()
    const resume = options.lastEventId()
    let response: Response
    try {
      response = await fetchImpl(EVENTS_STREAM_PATH, {
        method: 'GET',
        headers: {
          ...authorizationHeaders(token),
          Accept: 'text/event-stream',
          // Resume exactly where the stream left off; an int64-safe string.
          ...(resume !== '' ? { 'Last-Event-ID': resume } : {}),
        },
        signal: controller.signal,
        // Never leak credentials or caching semantics into the stream request.
        credentials: 'omit',
        cache: 'no-store',
        redirect: 'error',
      })
    } catch (cause: unknown) {
      if (closed) return { kind: 'retry', reason: 'stream closed' }
      return { kind: 'retry', reason: `network error: ${describeCause(cause)}` }
    }

    if (closed) {
      void response.body?.cancel().catch(() => {})
      return { kind: 'retry', reason: 'stream closed' }
    }

    if (!response.ok) {
      // Redact-and-bound the daemon's nested error payload into a safe,
      // actionable reason; 401 is terminal and carries session-expiry
      // guidance for the gate.
      const bodyText = await readErrorBody(response)
      if (closed) return { kind: 'retry', reason: 'stream closed' }
      const failure = parseDaemonError(response.status, bodyText, token)
      const reason = describeSessionFailure(failure)
      if (response.status === 401) return { kind: 'unauthorized', reason }
      return { kind: response.status >= 500 ? 'retry' : 'disconnected', reason }
    }
    const contentType = response.headers.get('content-type')?.split(';')[0]?.trim().toLowerCase()
    if (contentType !== 'text/event-stream') {
      void response.body?.cancel().catch(() => {})
      return { kind: 'retry', reason: 'Unexpected response content type. Expected text/event-stream.' }
    }
    if (!response.body) {
      return { kind: 'retry', reason: 'response carried no body to stream' }
    }

    try {
      const result = await consumeStream(response.body)
      if (closed) return { kind: 'retry', reason: 'stream closed' }
      if (result.resyncCursor !== undefined) return { kind: 'resync', streamCursor: result.resyncCursor }
      return {
        kind: 'retry',
        reason: 'connection closed by daemon',
        retryHintMs: result.retryHintMs,
        sawTraffic: result.sawTraffic,
      }
    } catch (cause: unknown) {
      // Abort during a chunk read (close()) or a broken body: stay quiet on
      // deliberate closure, otherwise reconnect with a safe reason.
      if (closed) return { kind: 'retry', reason: 'stream closed' }
      return { kind: 'retry', reason: `stream read error: ${describeCause(cause)}` }
    }
  }

  /** Read an error body up to a transport-safety cap; redaction happens later. */
  async function readErrorBody(response: Response): Promise<string> {
    const reader = response.body?.getReader()
    if (!reader) return ''
    if (closed) {
      void reader.cancel().catch(() => {})
      reader.releaseLock()
      return ''
    }
    activeReader = reader
    try {
      const decoder = new TextDecoder()
      let text = ''
      let remaining = DEFAULTS.maxErrorBodyBytes
      while (remaining > 0) {
        const { done, value } = await reader.read()
        if (done) return text + decoder.decode()
        text += decoder.decode(value.subarray(0, remaining), { stream: true })
        remaining -= value.length
      }
      void reader.cancel().catch(() => {})
      return ''
    } catch {
      return ''
    } finally {
      if (activeReader === reader) activeReader = undefined
      reader.releaseLock()
    }
  }

  /** Pump the body; reports the resync cursor and server retry hint if seen. */
  async function consumeStream(body: ReadableStream<Uint8Array>): Promise<{
    resyncCursor: string | undefined
    retryHintMs: number | undefined
    sawTraffic: boolean
  }> {
    const decoder = new TextDecoder()
    const parser = new SSEParser(options.lastEventId())
    const reader = body.getReader()
    activeReader = reader
    try {
      for (;;) {
        const { done, value } = await reader.read()
        if (done || closed) break
        if (!liveEmitted) {
          liveEmitted = true
          options.onStatus({ state: 'live' })
        }
        // stream:true keeps multi-byte characters split across chunks intact.
        for (const message of parser.push(decoder.decode(value, { stream: true }))) {
          const cursor = applyMessage(message)
          if (cursor !== undefined) {
            // Resync: the daemon closed its side; tear ours down promptly
            // (before completion) so the socket does not linger.
            void reader.cancel().catch(() => {})
            return { resyncCursor: cursor, retryHintMs: parser.retryMs, sawTraffic: parser.sawActivity }
          }
        }
        if (parser.lastEventId === '' || isInt64Cursor(parser.lastEventId)) {
          options.setLastEventId(parser.lastEventId)
        }
      }
      // Flush the buffered multi-byte tail; incomplete trailing events are
      // discarded (never dispatched).
      for (const message of parser.push(decoder.decode())) {
        const cursor = applyMessage(message)
        if (cursor !== undefined) {
          void reader.cancel().catch(() => {})
          return { resyncCursor: cursor, retryHintMs: parser.retryMs, sawTraffic: parser.sawActivity }
        }
      }
      parser.flush()
      return {
        resyncCursor: undefined,
        retryHintMs: parser.retryMs,
        sawTraffic: parser.sawActivity,
      }
    } finally {
      if (activeReader === reader) activeReader = undefined
      reader.releaseLock()
    }

    /** Returns the resync stream_cursor when a valid resync frame was seen. */
    function applyMessage(message: SSEMessage): string | undefined {
      if (message.event === 'resync') {
        const frame = parseResyncFrame(message.data)
        if (frame) {
          options.onResync(frame)
          return frame.streamCursor
        }
        // Malformed resync frames are ignored; the daemon closes anyway.
      }
      options.onEvent(message)
      return undefined
    }
  }

  return { close }
}

function describeCause(cause: unknown): string {
  if (cause instanceof DOMException) return cause.message || cause.name
  if (cause instanceof Error) return cause.message
  return String(cause)
}
