import { afterEach, describe, expect, it, vi } from 'vitest'

import {
  connectEventStream,
  type EventStreamOptions,
  parseResyncFrame,
  type SSEMessage,
  SSEParser,
  type StreamStatus,
} from './sse'

const encoder = new TextEncoder()

/** Valid daemon cursor: 19 digits, above 2**53, within int64 range. */
const VALID_CURSOR = '4223372036854775807'
/** int64 max: the largest acceptable cursor string. */
const CURSOR_MAX_EQ = '9223372036854775807'
/** int64 max + 1: must be rejected. */
const OVERFLOW_CURSOR = '9223372036854775808'

interface FetchCall {
  path: string
  init: RequestInit
}

/** Queue of pre-built responses; throws once exhausted. */
function fetchQueue(
  responses: Array<Response | Promise<Response> | ((call: FetchCall) => Response | Promise<Response>)>,
): { fetchImpl: typeof fetch; calls: FetchCall[] } {
  const calls: FetchCall[] = []
  const queue = [...responses]
  const fetchImpl: typeof fetch = async (input, init) => {
    const call = { path: String(input), init: init ?? {} }
    calls.push(call)
    const next = queue.shift()
    if (!next) throw new TypeError('Failed to fetch')
    return typeof next === 'function' ? next(call) : next
  }
  return { fetchImpl, calls }
}

/** A queue entry that hangs forever, even ignoring abort signals. */
const hangEternally = (): Promise<Response> => new Promise<Response>(() => {})

/** A fetch promise that hangs forever until the stream signal is aborted. */
function hangForever(call: FetchCall): Promise<Response> {
  return new Promise((_resolve, reject) => {
    call.init.signal?.addEventListener('abort', () => {
      reject(new DOMException('The user aborted a request.', 'AbortError'))
    })
  })
}

/** SSE response over a finite body (closes after the given chunks). */
function sseResponse(chunks: Array<string | Uint8Array>): Response {
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(typeof chunk === 'string' ? encoder.encode(chunk) : chunk)
      }
      controller.close()
    },
  })
  return new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } })
}

/** SSE response that emits chunks then stalls open (never closes). */
function sseStallResponse(chunks: Array<string | Uint8Array>): Response {
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(typeof chunk === 'string' ? encoder.encode(chunk) : chunk)
      }
      // Deliberately never closes: the idle watchdog must reap it.
    },
  })
  return new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } })
}

function resyncFrame(cursor: string, reason = 'cursor_outside_window'): string {
  return `event: resync\ndata: {"reason":"${reason}","stream_cursor":"${cursor}"}\n\n`
}

interface Harness {
  events: SSEMessage[]
  resyncs: Array<{ reason: string; streamCursor: string }>
  statuses: StreamStatus[]
  unauthorized: string[]
  lastEventId: string
  delays: number[]
}

function startStream(
  fetchImpl: typeof fetch,
  overrides: Partial<EventStreamOptions> = {},
): { harness: Harness; handle: ReturnType<typeof connectEventStream> } {
  const harness: Harness = { events: [], resyncs: [], statuses: [], unauthorized: [], lastEventId: '', delays: [] }
  const handle = connectEventStream({
    lastEventId: () => harness.lastEventId,
    setLastEventId: (id) => {
      harness.lastEventId = id
    },
    onEvent: (message) => harness.events.push(message),
    onResync: (frame) => harness.resyncs.push(frame),
    onStatus: (status) => harness.statuses.push(status),
    onUnauthorized: (reason) => harness.unauthorized.push(reason),
    sleep: async (ms) => {
      harness.delays.push(ms)
    },
    fetchImpl,
    baseDelayMs: 500,
    maxDelayMs: 15000,
    ...overrides,
  })
  return { harness, handle }
}

function header(init: RequestInit, name: string): string | null {
  return new Headers(init.headers).get(name)
}

function reconnecting(harness: Harness): Extract<StreamStatus, { state: 'reconnecting' }> {
  const status = harness.statuses.find((entry) => entry.state === 'reconnecting')
  if (status?.state !== 'reconnecting') return expect.fail()
  return status
}

async function flush(times = 10): Promise<void> {
  for (let i = 0; i < times; i++) await Promise.resolve()
}

describe('SSEParser', () => {
  it('parses id/event/data frames', () => {
    const parser = new SSEParser()
    const events = parser.push('id: 1\nevent: task.updated\ndata: {"x":1}\n\n')
    expect(events).toEqual([{ id: '1', event: 'task.updated', data: '{"x":1}' }])
  })

  it('joins multiline data fields with newlines', () => {
    const parser = new SSEParser()
    const events = parser.push('data: line1\ndata: line2\n\n')
    expect(events).toEqual([{ id: '', event: 'message', data: 'line1\nline2' }])
  })

  it('treats CR, LF and CRLF as terminators', () => {
    const parser = new SSEParser()
    const events = parser.push('id: 1\r\ndata: a\r\rid: 2\ndata: b\n\n')
    expect(events).toEqual([
      { id: '1', event: 'message', data: 'a' },
      { id: '2', event: 'message', data: 'b' },
    ])
  })

  it('reassembles a CRLF terminator split across chunk boundaries', () => {
    const parser = new SSEParser()
    // CR ends the chunk; the LF arrives in a later chunk (possibly after an
    // empty chunk) and must complete the line, not start an empty one.
    expect(parser.push('id: 1\r')).toEqual([])
    expect(parser.push('')).toEqual([])
    expect(parser.push('\ndata: a\r')).toEqual([])
    // First LF completes the CRLF (data line), the second terminates the frame.
    expect(parser.push('\n\n')).toEqual([{ id: '1', event: 'message', data: 'a' }])
  })

  it('ignores an id field containing NUL', () => {
    const parser = new SSEParser()
    const events = parser.push('id: 12\nid: 7\u0000\u00009\ndata: x\n\n')
    expect(events).toEqual([{ id: '12', event: 'message', data: 'x' }])
  })

  it('carries id-only frames into the next dispatched event', () => {
    const parser = new SSEParser()
    // No data: no dispatch, but the id survives for the next frame.
    expect(parser.push('id: 41\n\n')).toEqual([])
    expect(parser.push('data: later\n\n')).toEqual([{ id: '41', event: 'message', data: 'later' }])
  })

  it('ignores comment keep-alives and fields without data', () => {
    const parser = new SSEParser()
    expect(parser.push(': keep-alive\n\n')).toEqual([])
    expect(parser.push('event: ping\n\n')).toEqual([])
  })

  it('keeps partial frames across chunks', () => {
    const parser = new SSEParser()
    expect(parser.push('id: 7\nevent: a\ndata: hel')).toEqual([])
    expect(parser.push('lo\n\n')).toEqual([{ id: '7', event: 'a', data: 'hello' }])
  })

  it('handles frames split mid-line across chunks', () => {
    const parser = new SSEParser()
    expect(parser.push('data: on')).toEqual([])
    expect(parser.push('e\ndata: two')).toEqual([])
    expect(parser.push('\n\n')).toEqual([{ id: '', event: 'message', data: 'one\ntwo' }])
  })

  it('discards incomplete events at EOF', () => {
    const parser = new SSEParser()
    expect(parser.push('id: 3\nevent: partial\ndata: never')).toEqual([])
    parser.flush()
    // The partial frame and its buffers are gone: nothing dispatches after EOF.
    expect(parser.push('\n')).toEqual([])
    expect(parser.push('data: fresh\n\n')).toEqual([{ id: '', event: 'message', data: 'fresh' }])
  })

  it('records the retry hint and clears ids on empty id fields', () => {
    const parser = new SSEParser()
    parser.push('retry: 3000\nid: 9\n')
    expect(parser.retryMs).toBe(3000)
    const events = parser.push('id:\ndata: x\n\n')
    expect(events).toEqual([{ id: '', event: 'message', data: 'x' }])
  })
})

describe('parseResyncFrame', () => {
  it('validates the daemon resync payload', () => {
    expect(parseResyncFrame(`{"reason":"cursor_outside_window","stream_cursor":"${VALID_CURSOR}"}`)).toEqual({
      reason: 'cursor_outside_window',
      streamCursor: VALID_CURSOR,
    })
  })

  it('enforces the exact reason', () => {
    expect(parseResyncFrame('{"reason":"resync_required","stream_cursor":"1"}')).toBeUndefined()
  })

  it('rejects cursors outside the nonnegative int64 range', () => {
    expect(parseResyncFrame(`{"reason":"cursor_outside_window","stream_cursor":"${OVERFLOW_CURSOR}"}`)).toBeUndefined()
    // Above int64 max even though it once looked like a plausible cursor.
    expect(parseResyncFrame('{"reason":"cursor_outside_window","stream_cursor":"9566900534895633409"}')).toBeUndefined()
    expect(parseResyncFrame('{"reason":"cursor_outside_window","stream_cursor":"-1"}')).toBeUndefined()
    expect(parseResyncFrame('{"reason":"cursor_outside_window","stream_cursor":"0"}')).toBeDefined()
    expect(parseResyncFrame(`{"reason":"cursor_outside_window","stream_cursor":"${CURSOR_MAX_EQ}"}`)).toBeDefined()
  })

  it('rejects malformed payloads and non-string cursors', () => {
    expect(parseResyncFrame('not json')).toBeUndefined()
    expect(parseResyncFrame('{"reason":"cursor_outside_window","stream_cursor":123}')).toBeUndefined()
    expect(parseResyncFrame('{"reason":"","stream_cursor":"123"}')).toBeUndefined()
    expect(parseResyncFrame('{"reason":"x","stream_cursor":"12abc"}')).toBeUndefined()
    // 2**53 precision boundary: digits only, longer than float64 integers.
    expect(parseResyncFrame('{"reason":"cursor_outside_window","stream_cursor":"9007199254740993"}')).toBeDefined()
  })
})

describe('connectEventStream', () => {
  it('delivers events and goes through connecting -> live', async () => {
    const { fetchImpl, calls } = fetchQueue([
      sseResponse(['id: 1\nevent: task.updated\ndata: {"id":"t1"}\n\n', ': keep-alive\n\n']),
    ])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 0 })
    await flush()
    handle.close()

    expect(harness.events).toEqual([{ id: '1', event: 'task.updated', data: '{"id":"t1"}' }])
    expect(harness.lastEventId).toBe('1')
    expect(harness.statuses.map((status) => status.state)).toContain('live')
    const first = calls[0] as FetchCall
    expect(first.path).toBe('/api/v1/events/stream')
    expect(first.init.method).toBe('GET')
    // Cookie transport: same-origin credentials, never a Bearer header.
    expect(first.init.credentials).toBe('same-origin')
    expect(header(first.init, 'Authorization')).toBeNull()
    expect(header(first.init, 'Accept')).toBe('text/event-stream')
    // No resume cursor on the first connect.
    expect(header(first.init, 'Last-Event-ID')).toBeNull()
  })

  it('decodes UTF-8 multibyte characters split across chunk boundaries', async () => {
    const whole = encoder.encode('id: 2\ndata: héllo 🎉 done\n\n')
    // Cut right after the first byte of the 4-byte emoji sequence.
    const emojiStart = whole.indexOf(encoder.encode('🎉').at(0) as number)
    const { fetchImpl } = fetchQueue([sseResponse([whole.slice(0, emojiStart + 1), whole.slice(emojiStart + 1)])])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 0 })
    await flush()
    handle.close()
    expect(harness.events.at(0)?.data).toBe('héllo 🎉 done')
  })

  it('reconnects with bounded backoff and resumes via Last-Event-ID', async () => {
    const { fetchImpl, calls } = fetchQueue([
      () =>
        new Response(JSON.stringify({ error: { code: 'internal_error', message: 'internal error' } }), { status: 500 }),
      sseResponse(['id: 5\nevent: task.updated\ndata: {}\n\n']),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(80)
    // 500 failure (backoff 500) -> instant traffic-carrying close does NOT
    // reset the ladder (attempt 2 -> 1000) -> hanging third attempt.
    expect(harness.delays).toEqual([500, 1000])
    expect(harness.statuses).toEqual(
      expect.arrayContaining([
        expect.objectContaining({ state: 'reconnecting', attempt: 1, delayMs: 500 }),
        expect.objectContaining({ state: 'reconnecting', attempt: 2, delayMs: 1000 }),
        expect.objectContaining({ state: 'live' }),
      ]),
    )
    const reconnectStatus = reconnecting(harness)
    expect(reconnectStatus.reason).toContain('HTTP 500')
    expect(reconnectStatus.reason).toContain('internal_error')
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBeNull()
    expect(header((calls[2] as FetchCall).init, 'Last-Event-ID')).toBe('5')
    handle.close()
    await flush()
    expect((calls[2] as FetchCall).init.signal?.aborted).toBe(true)
    expect(harness.unauthorized).toEqual([])
  })

  it('replays committed id-only frames and drops the header after an empty id', async () => {
    const { fetchImpl, calls } = fetchQueue([sseResponse(['id: 12\r\r']), sseResponse(['id:\n\n']), hangForever])
    const { handle, harness } = startStream(fetchImpl)
    await flush(80)
    expect(calls).toHaveLength(3)
    expect(header(calls[1]!.init, 'Last-Event-ID')).toBe('12')
    expect(header(calls[2]!.init, 'Last-Event-ID')).toBeNull()
    expect(harness.events).toEqual([])
    handle.close()
  })

  it('stops permanently with unauthorized on a stream 401', async () => {
    const { fetchImpl, calls } = fetchQueue([
      () =>
        new Response('{"error":{"code":"unauthorized","message":"missing or invalid bearer token"}}', {
          status: 401,
          headers: { 'content-type': 'application/json' },
        }),
      sseResponse(['id: 9\ndata: should-never-arrive\n\n']),
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(12)
    expect(harness.unauthorized).toHaveLength(1)
    // Terminal straight from the response headers, with sign-in guidance.
    expect(harness.unauthorized[0]).toContain('401')
    expect(harness.unauthorized[0]).toContain('Sign in again')
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'unauthorized' })
    // No retry after the terminal 401.
    expect(calls).toHaveLength(1)
    handle.close()
  })

  it('redacts bearer credentials from a surfaced error body reason', async () => {
    const { fetchImpl, calls } = fetchQueue([
      () =>
        new Response(
          JSON.stringify({ error: { code: 'verifier_crash', message: 'crashed for Bearer qa-token-123456' } }),
          { status: 503, headers: { 'content-type': 'application/json' } },
        ),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(16)
    const status = reconnecting(harness)
    expect(status.reason).toContain('503')
    expect(status.reason).toContain('verifier_crash')
    expect(status.reason).toContain('***')
    expect(status.reason).not.toContain('qa-token-123456')
    await flush(16)
    expect(calls).toHaveLength(2)
    handle.close()
    await flush()
  })

  it('retains the known 500 status and retries when an error body read fails outright', async () => {
    const broken = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":{"code":"internal_'))
        // The read cause itself carries the credential: it must be redacted.
        controller.error(new TypeError('body stream failed for Bearer qa-token-123456'))
      },
    })
    // A genuinely live follow-up stream: emits traffic and stays open.
    const live = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('id: 2\nevent: task.updated\ndata: {}\n\n'))
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(broken, { status: 500, headers: { 'content-type': 'application/json' } }),
      () => new Response(live, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(40)
    const status = reconnecting(harness)
    // The partial body and the raw credential never surface; the trusted
    // status line and the redacted read cause do; the transient failure
    // still retries on the existing bounded ladder.
    expect(status.reason).toContain('HTTP 500')
    expect(status.reason).toContain('body stream failed')
    expect(status.reason).toContain('***')
    expect(status.reason).not.toContain('qa-token-123456')
    expect(status.reason).not.toContain('internal_')
    expect(status.reason).toContain('Check the daemon')
    expect(harness.delays).toEqual([500])
    await flush(40)
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'live' })
    expect(calls).toHaveLength(2)
    handle.close()
    await flush()
  })

  it('never exposes a complete-looking partial JSON body when the read errors', async () => {
    const payload = JSON.stringify({ error: { code: 'internal_error', message: 'boom' } })
    const broken = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode(payload))
        // Preloaded bytes look complete, but the stream never finishes:
        // they must not be parsed or exposed.
        controller.error(new TypeError('body stream failed'))
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(broken, { status: 502, headers: { 'content-type': 'application/json' } }),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(40)
    const status = reconnecting(harness)
    expect(status.reason).toContain('HTTP 502')
    expect(status.reason).toContain('body stream failed')
    expect(status.reason).not.toContain('internal_error')
    expect(status.reason).not.toContain('boom')
    handle.close()
    await flush()
    expect(calls.length).toBeGreaterThanOrEqual(2)
  })

  it('stays quiet when the stream is closed during an error body read', async () => {
    const stalled = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":{"code":"internal_'))
        // Never closes on its own.
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(stalled, { status: 500, headers: { 'content-type': 'application/json' } }),
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(16)
    handle.close()
    await flush()
    // Parent abort: no reconnecting/disconnected statuses and no retry.
    expect(harness.statuses).toEqual([{ state: 'connecting' }])
    expect(harness.delays).toEqual([])
    expect((calls[0] as FetchCall).init.signal?.aborted).toBe(true)
  })

  it('keeps the first resync reconnect immediate but backs off repeats', async () => {
    const { fetchImpl, calls } = fetchQueue([
      sseResponse([resyncFrame(VALID_CURSOR)]),
      sseResponse([resyncFrame(VALID_CURSOR)]),
      sseResponse([resyncFrame(VALID_CURSOR)]),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(120)
    expect(harness.resyncs).toEqual([
      { reason: 'cursor_outside_window', streamCursor: VALID_CURSOR },
      { reason: 'cursor_outside_window', streamCursor: VALID_CURSOR },
      { reason: 'cursor_outside_window', streamCursor: VALID_CURSOR },
    ])
    // Resync frames are not re-emitted as generic events.
    expect(harness.events).toEqual([])
    expect(harness.lastEventId).toBe(VALID_CURSOR)
    // Immediate reconnect first, then the bounded ladder for the spin.
    expect(harness.delays).toEqual([500, 1000])
    const status = reconnecting(harness)
    expect(status.reason).toContain('resync')
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBe(VALID_CURSOR)
    expect(header((calls[2] as FetchCall).init, 'Last-Event-ID')).toBe(VALID_CURSOR)
    handle.close()
    await flush()
  })

  it('cancels the body reader before reconnecting after a resync', async () => {
    let cancelled = false
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode(resyncFrame(VALID_CURSOR)))
        // Stays open: the client must tear it down itself.
      },
      cancel() {
        cancelled = true
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(60)
    expect(harness.resyncs).toEqual([{ reason: 'cursor_outside_window', streamCursor: VALID_CURSOR }])
    expect(cancelled).toBe(true)
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBe(VALID_CURSOR)
    handle.close()
    await flush()
  })

  it('ignores resync frames with invalid cursors or reasons', async () => {
    const { fetchImpl, calls } = fetchQueue([sseResponse([resyncFrame(OVERFLOW_CURSOR)]), hangForever])
    const { harness, handle } = startStream(fetchImpl)
    await flush(60)
    expect(harness.resyncs).toEqual([])
    // Invalid frames degrade to ordinary events; the close schedules a
    // regular reconnect instead of a cursor-based one.
    expect(harness.events).toEqual([
      { id: '', event: 'resync', data: `{"reason":"cursor_outside_window","stream_cursor":"${OVERFLOW_CURSOR}"}` },
    ])
    expect(calls.length).toBeGreaterThanOrEqual(2)
    handle.close()
    await flush()
  })

  it('ignores malformed resync frames and falls back to regular retries', async () => {
    const { fetchImpl, calls } = fetchQueue([sseResponse(['event: resync\ndata: not-json\n\n'])])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 1 })
    await flush(60)
    expect(harness.resyncs).toEqual([])
    expect(harness.events).toEqual([{ id: '', event: 'resync', data: 'not-json' }])
    expect(calls).toHaveLength(2)
    handle.close()
  })

  it('honors the daemon retry hint as a sticky floor under the ladder', async () => {
    const { fetchImpl } = fetchQueue([sseResponse(['retry: 3000\n\n']), sseResponse([])])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 2 })
    await flush(60)
    // Instant streams never reset the ladder, and the hint only lifts the
    // floor: attempt 0 -> max(3000, 500), attempt 1 -> max(3000, 1000).
    expect(harness.delays).toEqual([3000, 3000])
    handle.close()
  })

  it('does not reset the backoff ladder for retry preludes or instant streams', async () => {
    const { fetchImpl } = fetchQueue([
      sseResponse(['id: 1\ndata: {}\n\n']), // instant event stream: no reset
      sseResponse(['retry: 100\n\n']), // mere prelude: clamped floor, no reset
      sseResponse(['id: 2\ndata: {}\n\n']), // instant again: ladder keeps growing
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(120)
    expect(harness.delays).toEqual([500, 1000, 2000])
    handle.close()
  })

  it('resets the backoff ladder after a healthy connection closes', async () => {
    const { fetchImpl } = fetchQueue([
      sseResponse(['id: 1\ndata: {}\n\n']), // instant: attempt 1
      sseResponse(['id: 2\ndata: {}\n\n']), // healthy (healthyOpenMs 0): ladder resets
      () => new Response('{"error":{"code":"internal_error","message":"x"}}', { status: 500 }),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl, { healthyOpenMs: 0 })
    await flush(120)
    expect(harness.delays).toEqual([500, 500, 1000])
    handle.close()
  })

  it('rejects responses that are not text/event-stream', async () => {
    const { fetchImpl, calls } = fetchQueue([
      () => new Response('{"nope":true}', { status: 200, headers: { 'content-type': 'application/json' } }),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(16)
    const status = reconnecting(harness)
    expect(status.reason).toContain('content type')
    expect(status.reason).toContain('Expected text/event-stream')
    expect(calls).toHaveLength(2)
    handle.close()
    await flush()
  })

  it('reports disconnected with a safe reason after exhausting attempts', async () => {
    const { fetchImpl, calls } = fetchQueue([])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 2 })
    await flush(80)
    expect(harness.delays).toEqual([500, 1000])
    expect(calls).toHaveLength(3)
    const finalStatus = harness.statuses.at(-1)
    if (finalStatus?.state !== 'disconnected') return expect.fail()
    expect(finalStatus.reason).toContain('gave up after 2 reconnect attempts')
    expect(finalStatus.reason).toContain('network error')
    handle.close()
  })

  it('reports live while a healthy stream stays open', async () => {
    // Server that streams events and keep-alives forever (like the daemon).
    let keepAlive: ReturnType<typeof setInterval> | undefined
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        const encoder2 = new TextEncoder()
        controller.enqueue(encoder2.encode('retry: 3000\n\n'))
        controller.enqueue(encoder2.encode('id: 1\nevent: task.updated\ndata: {}\n\n'))
        keepAlive = setInterval(() => controller.enqueue(encoder2.encode(': keep-alive\n\n')), 50)
      },
      cancel() {
        clearInterval(keepAlive)
      },
    })
    const { fetchImpl } = fetchQueue([
      new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
    ])
    const { harness, handle } = startStream(fetchImpl)
    try {
      await flush(12)
      expect(harness.statuses.map((status) => status.state)).toEqual(['connecting', 'live'])
      expect(harness.events).toHaveLength(1)
    } finally {
      handle.close()
      await flush()
    }
  })

  it('cancels a response body that arrives after close', async () => {
    let giveResponse: ((response: Response) => void) | undefined
    let cancelled = false
    const fetchImpl: typeof fetch = () =>
      new Promise((resolve) => {
        giveResponse = resolve
      })
    const { handle, harness } = startStream(fetchImpl)
    handle.close()
    giveResponse?.(
      new Response(
        new ReadableStream({
          cancel() {
            cancelled = true
          },
        }),
        {
          headers: { 'content-type': 'text/event-stream' },
        },
      ),
    )
    await flush()
    expect(cancelled).toBe(true)
    expect(harness.statuses).toEqual([{ state: 'connecting' }])
  })

  it('close() cancels the in-flight request and reader without further statuses', async () => {
    let cancelled = false
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('id: 1\ndata: {}\n\n'))
        // Never closes on its own.
      },
      cancel() {
        cancelled = true
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(12)
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'live' })
    handle.close()
    await flush()
    expect((calls[0] as FetchCall).init.signal?.aborted).toBe(true)
    expect(cancelled).toBe(true)
    // No reconnecting/disconnected spam after deliberate closure.
    expect(harness.delays).toEqual([])
  })
})

describe('error body deadline status retention (fake timers)', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  function stalledErrorBody(): ReadableStream<Uint8Array> {
    return new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode('{"error":{"code":"forbidden_'))
        // Never closes on its own: the overall budget must decide.
      },
    })
  }

  it('stops on a non-transient 403 regardless of the body deadline, with the status retained', async () => {
    vi.useFakeTimers()
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(stalledErrorBody(), { status: 403, headers: { 'content-type': 'application/json' } }),
      sseResponse(['id: 1\ndata: should-never-be-fetched\n\n']),
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 1000 })
    await vi.advanceTimersByTimeAsync(1000)
    const final = harness.statuses.at(-1)
    if (final?.state !== 'disconnected') return expect.fail()
    // The known status survives the spent body budget, with the deadline
    // read cause and real guidance; the partial body stays hidden.
    expect(final.reason).toContain('HTTP 403')
    expect(final.reason).toContain('deadline exceeded after 1s')
    expect(final.reason).toContain('Check the daemon')
    expect(final.reason).not.toContain('forbidden_')
    // Stopping is terminal: no reconnect ladder, no further GET, no 401.
    expect(harness.delays).toEqual([])
    expect(calls).toHaveLength(1)
    expect(harness.unauthorized).toEqual([])
    handle.close()
    await flush()
    expect(vi.getTimerCount()).toBe(0)
  })
})

describe('transport deadlines (fake timers)', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('reports a useful reason when response headers hang, then retries on the ladder', async () => {
    vi.useFakeTimers()
    const { fetchImpl, calls } = fetchQueue([hangEternally, hangEternally, hangEternally])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 1000 })
    await vi.advanceTimersByTimeAsync(1000)
    const first = reconnecting(harness)
    expect(first.attempt).toBe(1)
    expect(first.delayMs).toBe(500)
    expect(first.reason).toContain('timed out waiting for response headers after 1s')
    await vi.advanceTimersByTimeAsync(1000)
    // The timeout drove the existing bounded retry ladder.
    expect(harness.delays).toEqual([500, 1000])
    expect(calls).toHaveLength(3)
    handle.close()
    await flush()
    // No deadline timers, listeners or readers survive the close.
    expect(vi.getTimerCount()).toBe(0)
  })

  it('bounds a trickling non-401 error body by the overall attempt budget', async () => {
    vi.useFakeTimers()
    let trickle: ReadableStreamDefaultController<Uint8Array> | undefined
    let cancelled = false
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        trickle = controller
        controller.enqueue(encoder.encode('{"error":{"code":"internal_'))
        // Never closes on its own; more bytes drip in below.
      },
      cancel() {
        cancelled = true
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(stream, { status: 500, headers: { 'content-type': 'application/json' } }),
      hangEternally,
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 1000 })
    await vi.advanceTimersByTimeAsync(400)
    trickle?.enqueue(encoder.encode('error"}}'))
    // Bytes arrived, yet the overall budget still expires at 1s: a trickle
    // cannot stall the reconnect loop.
    await vi.advanceTimersByTimeAsync(600)
    const status = reconnecting(harness)
    expect(status.attempt).toBe(1)
    // The timeout surfaces the explicit HTTP status instead of parsing the
    // truncated body.
    expect(status.reason).toContain('HTTP 500')
    expect(status.reason).toContain('deadline exceeded after 1s')
    expect(status.reason).not.toContain('internal_error')
    expect(harness.delays).toEqual([500])
    expect(calls).toHaveLength(2)
    // The stalled reader was released on timeout.
    expect(cancelled).toBe(true)
    handle.close()
    await flush()
    expect(vi.getTimerCount()).toBe(0)
  })

  it('reaps an idle live body after the budget without granting health credit', async () => {
    vi.useFakeTimers()
    const { fetchImpl, calls } = fetchQueue([
      sseStallResponse(['id: 1\ndata: {}\n\n']),
      sseStallResponse(['id: 2\ndata: {}\n\n']),
      sseStallResponse(['id: 3\ndata: {}\n\n']),
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 1000, healthyOpenMs: 0, maxAttempts: 2 })
    await vi.advanceTimersByTimeAsync(1000)
    await vi.advanceTimersByTimeAsync(1000)
    await vi.advanceTimersByTimeAsync(1000)
    const status = reconnecting(harness)
    expect(status.reason).toContain('timed out: no data for 1s')
    expect(status.reason).toContain('keep-alives every 15s')
    // Traffic arrived on every attempt, yet the ladder kept growing:
    // waiting through an idle timeout is not evidence of sustained health.
    expect(harness.delays).toEqual([500, 1000])
    expect(harness.lastEventId).toBe('3')
    handle.close()
    await flush()
    expect(vi.getTimerCount()).toBe(0)
    // Repeated nonproductive attempts actually exhaust the bounded ladder.
    const finalStatus = harness.statuses.at(-1)
    if (finalStatus?.state !== 'disconnected') return expect.fail()
    expect(finalStatus.reason).toContain('gave up after 2 reconnect attempts')
    expect(finalStatus.reason).toContain('timed out: no data for 1s')
    expect(calls).toHaveLength(3)
  })

  it('stays live while keep-alives continue and times out once they stop', async () => {
    vi.useFakeTimers()
    let pump: ReadableStreamDefaultController<Uint8Array> | undefined
    let cancelled = false
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        pump = controller
        controller.enqueue(encoder.encode('id: 1\ndata: {}\n\n'))
      },
      cancel() {
        cancelled = true
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
      hangEternally,
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 2000 })
    await vi.advanceTimersByTimeAsync(1000)
    pump?.enqueue(encoder.encode(': keep-alive\n\n'))
    await vi.advanceTimersByTimeAsync(1000)
    pump?.enqueue(encoder.encode(': keep-alive\n\n'))
    await vi.advanceTimersByTimeAsync(1000)
    // 3s in with a keep-alive every 1s (budget 2s): still live, no reconnect.
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'live' })
    expect(harness.delays).toEqual([])
    expect(harness.events).toEqual([{ id: '1', event: 'message', data: '{}' }])
    // Keep-alives stop: the idle budget reaps the stalled stream.
    await vi.advanceTimersByTimeAsync(2000)
    expect(reconnecting(harness).reason).toContain('timed out: no data for 2s')
    expect(harness.delays).toEqual([500])
    handle.close()
    await flush()
    expect(cancelled).toBe(true)
    expect(vi.getTimerCount()).toBe(0)
    expect(calls).toHaveLength(2)
  })

  it('resets the ladder when sustained activity precedes an idle timeout, and exhausts on stalls', async () => {
    vi.useFakeTimers()
    const pumps: Array<ReadableStreamDefaultController<Uint8Array> | undefined> = []
    const makeStream = () =>
      new ReadableStream<Uint8Array>({
        start(controller) {
          pumps.push(controller)
        },
      })
    const sseOk = () => new Response(makeStream(), { status: 200, headers: { 'content-type': 'text/event-stream' } })
    const { fetchImpl, calls } = fetchQueue([sseOk, sseOk, sseOk])
    const { harness, handle } = startStream(fetchImpl, {
      attemptTimeoutMs: 500,
      healthyOpenMs: 100,
      maxAttempts: 1,
    })
    const evt = (id: number) => encoder.encode(`id: ${id}\nevent: task.updated\ndata: {}\n\n`)

    // Connection 1: activity spans 150ms, exceeding the health threshold, then
    // silence. Sustained health before the silent window resets the ladder.
    await flush(16)
    pumps[0]?.enqueue(evt(21))
    await vi.advanceTimersByTimeAsync(150)
    pumps[0]?.enqueue(encoder.encode(': keep-alive\n\n'))
    await vi.advanceTimersByTimeAsync(500)
    let reconnects = harness.statuses.filter((entry) => entry.state === 'reconnecting')
    expect(reconnects).toHaveLength(1)
    expect(reconnects[0]).toMatchObject({ state: 'reconnecting', attempt: 1, delayMs: 500 })

    // Connection 2: same prolonged traffic then silence — attempt 1 again.
    await flush(16)
    pumps[1]?.enqueue(evt(22))
    await vi.advanceTimersByTimeAsync(150)
    pumps[1]?.enqueue(encoder.encode(': keep-alive\n\n'))
    await vi.advanceTimersByTimeAsync(500)
    reconnects = harness.statuses.filter((entry) => entry.state === 'reconnecting')
    expect(reconnects).toHaveLength(2)
    expect(reconnects[1]).toMatchObject({ state: 'reconnecting', attempt: 1, delayMs: 500 })
    expect(harness.delays).toEqual([500, 500])
    // Exact cursor resumed across each healthy idle reset.
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBe('21')
    expect(header((calls[2] as FetchCall).init, 'Last-Event-ID')).toBe('22')

    // Connection 3: a single initial event then a stall never proves
    // health — with maxAttempts: 1 the nonproductive attempt actually
    // exhausts instead of retrying forever.
    await flush(16)
    pumps[2]?.enqueue(evt(23))
    await vi.advanceTimersByTimeAsync(500)
    const finalStatus = harness.statuses.at(-1)
    if (finalStatus?.state !== 'disconnected') return expect.fail()
    expect(finalStatus.reason).toContain('gave up after 1 reconnect attempts')
    expect(harness.lastEventId).toBe('23')
    expect(harness.events.map((event) => event.id)).toEqual(['21', '22', '23'])
    handle.close()
    await flush()
    expect(vi.getTimerCount()).toBe(0)
    expect(calls).toHaveLength(3)
  })

  it('treats 401 as terminal from headers alone, cancelling a hung error body', async () => {
    vi.useFakeTimers()
    let cancelled = false
    const hungBody = new ReadableStream<Uint8Array>({
      start() {},
      cancel() {
        cancelled = true
      },
    })
    const { fetchImpl, calls } = fetchQueue([
      () => new Response(hungBody, { status: 401, headers: { 'content-type': 'application/json' } }),
      sseResponse(['id: 9\ndata: should-never-arrive\n\n']),
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 45_000 })
    // No timer advancement at all: terminality must not wait on the body.
    await flush(16)
    expect(harness.unauthorized).toHaveLength(1)
    expect(harness.unauthorized[0]).toContain('HTTP 401')
    expect(harness.unauthorized[0]).toContain('Sign in again')
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'unauthorized' })
    expect(cancelled).toBe(true)
    expect(calls).toHaveLength(1)
    expect(vi.getTimerCount()).toBe(0)
    handle.close()
  })

  it('preserves the cursor across hung attempts and recovers on a healthy reconnect', async () => {
    vi.useFakeTimers()
    const { fetchImpl, calls } = fetchQueue([
      sseResponse(['id: 7\nevent: task.updated\ndata: {}\n\n']), // closes right after traffic
      hangEternally, // headers hang past the budget
      sseResponse(['id: 8\nevent: task.updated\ndata: {}\n\n']), // healthy close: ladder reset
      hangEternally,
      hangEternally,
      hangEternally,
    ])
    const { harness, handle } = startStream(fetchImpl, { attemptTimeoutMs: 1000, healthyOpenMs: 0 })
    await flush(80)
    expect(harness.delays).toEqual([500])
    await vi.advanceTimersByTimeAsync(1000)
    const timeoutStatus = harness.statuses.find(
      (entry) =>
        entry.state === 'reconnecting' && entry.reason.includes('timed out waiting for response headers after 1s'),
    )
    if (timeoutStatus?.state !== 'reconnecting') return expect.fail()
    // The resume cursor survived the hung attempt.
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBe('7')
    await flush(80)
    expect(harness.lastEventId).toBe('8')
    expect(header((calls[2] as FetchCall).init, 'Last-Event-ID')).toBe('7')
    // A genuinely healthy close reset the recovery budget: the next failure
    // restarts from the base delay instead of a grown rung.
    expect(harness.delays).toEqual([500, 1000, 500])
    await vi.advanceTimersByTimeAsync(1000)
    const last = harness.statuses.filter((entry) => entry.state === 'reconnecting').at(-1)
    if (last?.state !== 'reconnecting') return expect.fail()
    expect(last.attempt).toBe(2)
    expect(last.reason).toContain('timed out waiting for response headers after 1s')
    expect(header((calls[3] as FetchCall).init, 'Last-Event-ID')).toBe('8')
    handle.close()
    await flush()
    expect(vi.getTimerCount()).toBe(0)
  })
})
