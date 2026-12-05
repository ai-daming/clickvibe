import { describe, expect, it } from 'vitest'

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
    token: () => 'qa-token-123456',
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
    expect(header(first.init, 'Authorization')).toBe('Bearer qa-token-123456')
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
    await flush(20)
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
    await flush(20)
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
    // Explicit session expiry guidance pointing at sign-in.
    expect(harness.unauthorized[0]).toContain('401')
    expect(harness.unauthorized[0]).toContain('missing or invalid bearer token')
    expect(harness.unauthorized[0]).toContain('Sign in again')
    expect(harness.statuses.at(-1)).toMatchObject({ state: 'unauthorized' })
    // No retry after the terminal 401.
    expect(calls).toHaveLength(1)
    handle.close()
  })

  it('keeps the first resync reconnect immediate but backs off repeats', async () => {
    const { fetchImpl, calls } = fetchQueue([
      sseResponse([resyncFrame(VALID_CURSOR)]),
      sseResponse([resyncFrame(VALID_CURSOR)]),
      sseResponse([resyncFrame(VALID_CURSOR)]),
      hangForever,
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(30)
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
    await flush(16)
    expect(harness.resyncs).toEqual([{ reason: 'cursor_outside_window', streamCursor: VALID_CURSOR }])
    expect(cancelled).toBe(true)
    expect(header((calls[1] as FetchCall).init, 'Last-Event-ID')).toBe(VALID_CURSOR)
    handle.close()
    await flush()
  })

  it('ignores resync frames with invalid cursors or reasons', async () => {
    const { fetchImpl, calls } = fetchQueue([sseResponse([resyncFrame(OVERFLOW_CURSOR)]), hangForever])
    const { harness, handle } = startStream(fetchImpl)
    await flush(16)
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
    await flush(16)
    expect(harness.resyncs).toEqual([])
    expect(harness.events).toEqual([{ id: '', event: 'resync', data: 'not-json' }])
    expect(calls).toHaveLength(2)
    handle.close()
  })

  it('honors the daemon retry hint as a sticky floor under the ladder', async () => {
    const { fetchImpl } = fetchQueue([sseResponse(['retry: 3000\n\n']), sseResponse([])])
    const { harness, handle } = startStream(fetchImpl, { maxAttempts: 2 })
    await flush(16)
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
    await flush(24)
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
    await flush(24)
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
    await flush(16)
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
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        const encoder2 = new TextEncoder()
        controller.enqueue(encoder2.encode('retry: 3000\n\n'))
        controller.enqueue(encoder2.encode('id: 1\nevent: task.updated\ndata: {}\n\n'))
        const interval = setInterval(() => controller.enqueue(encoder2.encode(': keep-alive\n\n')), 50)
        void interval
      },
    })
    const { fetchImpl } = fetchQueue([
      new Response(stream, { status: 200, headers: { 'content-type': 'text/event-stream' } }),
    ])
    const { harness, handle } = startStream(fetchImpl)
    await flush(12)
    expect(harness.statuses.map((status) => status.state)).toEqual(['connecting', 'live'])
    expect(harness.events).toHaveLength(1)
    handle.close()
    await flush()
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
