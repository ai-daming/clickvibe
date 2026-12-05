import { expect, it, vi } from 'vitest'
import { fetchRunLogPage, fetchRunPrompt, MAX_RUN_LOG_LINE_BYTES, MAX_RUN_PROMPT_BYTES } from './run-log-api'

const request = {
  taskId: 'task/with space',
  runId: 17,
  token: 'qa-test-secret',
}

it('uses scoped GETs and preserves raw NDJSON line contents', async () => {
  const fetchImpl = vi.fn<typeof fetch>().mockResolvedValue(
    new Response('  {"future":true}\r\nmalformed\n', {
      headers: { 'X-Next-Offset': '9', 'X-Has-More': 'true' },
    }),
  )
  const signal = new AbortController().signal
  await expect(fetchRunLogPage({ ...request, signal, fetchImpl }, 7)).resolves.toEqual({
    lines: [
      { raw: '  {"future":true}\r', bytes: 18 },
      { raw: 'malformed', bytes: 9 },
    ],
    nextOffset: 9,
    hasMore: true,
  })
  expect(fetchImpl).toHaveBeenCalledWith(
    '/api/v1/tasks/task%2Fwith%20space/runs/17/logs?offset=7&limit=200',
    expect.objectContaining({
      method: 'GET',
      headers: { Authorization: 'Bearer qa-test-secret', Accept: 'application/x-ndjson' },
      redirect: 'error',
    }),
  )
})

it.each([
  [null, 'true', ''],
  ['0', 'true', ''],
  ['0x1', 'true', '{}\n'],
  ['9007199254740992', 'false', '{}\n'],
  ['2', 'false', '{}\n'],
  ['1', 'maybe', '{}\n'],
])('rejects invalid cursor %s / %s', async (cursor, more, body) => {
  const headers = new Headers({ 'X-Has-More': more })
  if (cursor !== null) headers.set('X-Next-Offset', cursor)
  const fetchImpl = vi.fn<typeof fetch>().mockResolvedValue(new Response(body, { headers }))
  await expect(
    fetchRunLogPage({ ...request, signal: new AbortController().signal, fetchImpl }, 0),
  ).rejects.toMatchObject({
    kind: 'malformed',
    message: 'The run log returned invalid paging headers.',
  })
})

it('redacts daemon diagnostics and discards unexpected response bodies', async () => {
  const fetchImpl = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          error: { code: 'log_error', message: 'Read failed\nBearer qa-test-secret password=stored-password' },
        }),
        { status: 503 },
      ),
    )
    .mockResolvedValueOnce(new Response('<html>private proxy response</html>', { status: 502 }))
  const options = { ...request, signal: new AbortController().signal, fetchImpl }
  await expect(fetchRunLogPage(options, 0)).rejects.toEqual({
    kind: 'server',
    status: 503,
    code: 'log_error',
    message: 'Read failed Bearer *** password=***',
  })
  await expect(fetchRunLogPage(options, 0)).rejects.toEqual({
    kind: 'malformed',
    status: 502,
    message: 'Expected a Daemon JSON error response.',
  })
})

it('requests the prompt separately and keeps its original content', async () => {
  const fetchImpl = vi.fn<typeof fetch>().mockResolvedValue(
    new Response('# Prompt\n\n', {
      headers: { 'Content-Type': 'text/markdown; charset=utf-8' },
    }),
  )
  await expect(fetchRunPrompt({ ...request, fetchImpl, signal: new AbortController().signal })).resolves.toBe(
    '# Prompt\n\n',
  )
  expect(fetchImpl).toHaveBeenCalledWith(
    '/api/v1/tasks/task%2Fwith%20space/runs/17/logs?prompt=true',
    expect.objectContaining({
      headers: { Authorization: 'Bearer qa-test-secret', Accept: 'text/markdown' },
    }),
  )
})

it('cancels even a transport that ignores its abort signal', async () => {
  const controller = new AbortController()
  const fetchImpl = vi.fn<typeof fetch>(() => new Promise(() => {}))
  const pending = fetchRunLogPage({ ...request, signal: controller.signal, fetchImpl }, 0)
  controller.abort()
  await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
  const options = fetchImpl.mock.calls[0]?.[1]
  expect(options?.signal?.aborted).toBe(true)
})

function streamingPage(parts: Uint8Array[], nextOffset: number, hasMore = false) {
  const cancel = vi.fn()
  const stream = new ReadableStream<Uint8Array>({
    pull(controller) {
      const chunk = parts.shift()
      if (chunk) controller.enqueue(chunk)
      else controller.close()
    },
    cancel,
  })
  const response = new Response(stream, {
    headers: { 'X-Next-Offset': String(nextOffset), 'X-Has-More': String(hasMore) },
  })
  return { cancel, response }
}

it('preserves bytes and text across split UTF-8 sequences and CRLF', async () => {
  const payload = '\uFEFF  {"text":"é🚀"}\r'
  const encoded = new TextEncoder().encode(payload + '\n{}\n')
  const { response } = streamingPage(
    Array.from(encoded, (byte) => Uint8Array.of(byte)),
    2,
  )
  const fetchImpl = vi.fn<typeof fetch>().mockResolvedValue(response)
  await expect(fetchRunLogPage({ ...request, signal: new AbortController().signal, fetchImpl }, 0)).resolves.toEqual({
    lines: [
      { raw: payload, bytes: encoded.length - 4 },
      { raw: '{}', bytes: 2 },
    ],
    nextOffset: 2,
    hasMore: false,
  })
})

it('keeps a nearly 16 MiB record, cancels at the next row boundary and resumes without a gap', async () => {
  const raw = JSON.stringify({ message: 'x'.repeat(MAX_RUN_LOG_LINE_BYTES - 30) })
  const encoder = new TextEncoder()
  const { response, cancel } = streamingPage(
    [
      encoder.encode(raw.slice(0, 100)),
      encoder.encode(raw.slice(100)),
      encoder.encode('\n{}\n'),
      encoder.encode('{"next":1}\n'),
    ],
    3,
  )
  const next = streamingPage([encoder.encode('{}\n{"next":1}\n')], 3)
  const fetchImpl = vi.fn<typeof fetch>().mockResolvedValueOnce(response).mockResolvedValueOnce(next.response)
  const options = { ...request, signal: new AbortController().signal, fetchImpl }
  const page = await fetchRunLogPage(options, 0)
  expect(page.lines).toHaveLength(1)
  expect(page.lines[0]?.bytes).toBe(raw.length)
  expect(page.lines[0]?.raw === raw).toBe(true)
  expect(page.nextOffset).toBe(1)
  expect(page.hasMore).toBe(true)
  expect(cancel).toHaveBeenCalledOnce()
  await expect(fetchRunLogPage(options, page.nextOffset)).resolves.toMatchObject({
    lines: [{ raw: '{}' }, { raw: '{"next":1}' }],
    nextOffset: 3,
    hasMore: false,
  })
  expect(fetchImpl.mock.calls[1]?.[0]).toContain('offset=1')
})

it('reports wire lines beyond the daemon cap and caps prompt bodies independently', async () => {
  const { response } = streamingPage([new Uint8Array(MAX_RUN_LOG_LINE_BYTES + 1)], 1)
  const fetchImpl = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(response)
    .mockResolvedValueOnce(
      new Response(new Uint8Array(MAX_RUN_PROMPT_BYTES + 1), { headers: { 'Content-Type': 'text/markdown' } }),
    )
  const options = { ...request, signal: new AbortController().signal, fetchImpl }
  await expect(fetchRunLogPage(options, 0)).rejects.toMatchObject({
    kind: 'malformed',
    message: expect.stringContaining('16 MiB'),
  })
  await expect(fetchRunPrompt(options)).rejects.toMatchObject({
    kind: 'malformed',
    message: expect.stringContaining('run prompt exceeds'),
  })
})
