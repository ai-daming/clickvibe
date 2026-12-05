import { expect, it, vi } from 'vitest'
import { fetchRunLogPage, fetchRunPrompt } from './run-log-api'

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
    lines: ['  {"future":true}\r', 'malformed'],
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
