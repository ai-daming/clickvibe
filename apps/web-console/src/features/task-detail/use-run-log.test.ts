import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { useSessionStore } from '@/session/store'
import { dispatchStreamEvent } from '@/stream/use-event-stream'
import { RUN_LOG_PAGE_SIZE, windowEnd } from './run-log-window'
import { createRunLogResource, matchesRunLogEvent } from './use-run-log'

const previousSession = useSessionStore.getState()
const identity = { sessionId: 11, token: 'run-log-test-token', taskId: 'task', runId: 13 }
const mounted = new Set<() => void>()

beforeEach(() => useSessionStore.setState({ sessionId: identity.sessionId, token: identity.token }))
afterEach(() => {
  for (const unsubscribe of mounted) unsubscribe()
  mounted.clear()
  useSessionStore.setState(previousSession, true)
  vi.unstubAllGlobals()
})

function page(body: string, nextOffset: number, hasMore = false) {
  return new Response(body, { headers: { 'X-Next-Offset': String(nextOffset), 'X-Has-More': String(hasMore) } })
}

function event(event = 'run.progress', taskId = identity.taskId, runId: unknown = identity.runId) {
  return { id: '1', event, data: JSON.stringify({ task_id: taskId, run_id: runId }) }
}

function mount(runId = identity.runId) {
  const log = createRunLogResource({ ...identity, runId })
  const unsubscribe = log.subscribe(() => {})
  mounted.add(unsubscribe)
  return {
    ...log,
    unmount() {
      unsubscribe()
      mounted.delete(unsubscribe)
    },
  }
}

async function waitIdle(log: ReturnType<typeof mount>) {
  await vi.waitFor(() => expect(log.getSnapshot().log.loading).toBe(false))
}

it('matches progress and finish only for the exact task and numeric run ID', () => {
  expect(matchesRunLogEvent(event('run.finished'), 'task', 13)).toBe(true)
  expect(matchesRunLogEvent(event('run.progress'), 'task', 13)).toBe(true)
  for (const ignored of [
    event('task.updated'),
    event('run.progress', 'other'),
    event('run.finished', 'task', '13'),
    { ...event(), data: '{"run":{"task_id":"task","run_id":13}}' },
    { ...event(), data: 'bad JSON' },
  ])
    expect(matchesRunLogEvent(ignored, 'task', 13)).toBe(false)
})

it('opens one window, navigates history on demand and scans to tail from a known cursor', async () => {
  let total = 777
  const fetchMock = vi.fn<typeof fetch>(async (input) => {
    const { searchParams } = new URL(String(input), 'http://localhost')
    const offset = Number(searchParams.get('offset'))
    const limit = Number(searchParams.get('limit'))
    const end = Math.min(total, offset + limit)
    const body = Array.from({ length: Math.max(0, end - offset) }, (_, index) => ` {"n":${offset + index}} \n`).join('')
    return page(body, Math.max(offset, end), end < total)
  })
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await waitIdle(log)
  expect(fetchMock).toHaveBeenCalledTimes(1)
  expect(log.getSnapshot()).toMatchObject({ mode: 'history', hasMore: true, window: { start: 0 } })
  dispatchStreamEvent(11, event())
  expect(fetchMock).toHaveBeenCalledTimes(1)
  await log.newer()
  expect(log.getSnapshot().window.start).toBe(200)
  const previousRead = log.getSnapshot().window.lines[0]?.raw
  await log.older()
  expect(log.getSnapshot().window.start).toBe(0)
  await log.newer()
  expect(log.getSnapshot().window.lines[0]?.raw).toBe(previousRead)
  await log.live()
  const tail = log.getSnapshot().window
  expect(tail.lines).toHaveLength(RUN_LOG_PAGE_SIZE)
  expect(tail.start).toBe(577)
  expect(windowEnd(tail)).toBe(777)
  expect(log.getSnapshot().mode).toBe('live')
  const offsets = () =>
    fetchMock.mock.calls.map(([url]) => new URL(String(url), 'http://localhost').searchParams.get('offset'))
  expect(offsets()).toEqual(['0', '200', '0', '200', '400', '600'])
  total += 1
  dispatchStreamEvent(11, event('run.finished'))
  await waitIdle(log)
  expect(offsets().at(-1)).toBe('777')
  expect(log.getSnapshot().window.lines.at(-1)?.raw).toBe(' {"n":777} ')
  await log.older()
  const history = log.getSnapshot().window
  total += 1
  dispatchStreamEvent(11, event())
  dispatchStreamEvent(11)
  expect(log.getSnapshot().window).toBe(history)
  expect(offsets().at(-1)).toBe(String(history.start))
  expect(log.getSnapshot().behind).toBe(true)
  await log.live()
  expect(windowEnd(log.getSnapshot().window)).toBe(total)
})

it('coalesces matched events and resync, then discards an in-flight follow if the reader parks', async () => {
  let settleFollow!: (response: Response) => void
  let settleAborted!: (response: Response) => void
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(page('{}\n', 1))
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          settleFollow = resolve
        }),
    )
    .mockResolvedValueOnce(page('{"newer":1}\n', 3))
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          settleAborted = resolve
        }),
    )
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await waitIdle(log)
  dispatchStreamEvent(11, event('run.progress', 'task', 12))
  expect(fetchMock).toHaveBeenCalledTimes(1)
  dispatchStreamEvent(11, event())
  dispatchStreamEvent(11, event('run.finished'))
  dispatchStreamEvent(11)
  expect(fetchMock).toHaveBeenCalledTimes(2)
  settleFollow(page('{"new":1}\n', 2))
  await waitIdle(log)
  expect(fetchMock.mock.calls[2]?.[0]).toContain('offset=2')
  const live = log.getSnapshot().window
  dispatchStreamEvent(11, event())
  log.park()
  expect(fetchMock.mock.calls[3]?.[1]?.signal?.aborted).toBe(true)
  settleAborted(page('{"late":1}\n', 4))
  await waitIdle(log)
  expect(log.getSnapshot()).toMatchObject({ mode: 'history', window: live })
  expect(fetchMock).toHaveBeenCalledTimes(4)
})

it('cancels an explicit scan without replacing history and resumes safely', async () => {
  let settleCanceled!: (response: Response) => void
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(page('{}\n', 1, true))
    .mockResolvedValueOnce(page('{"middle":1}\n', 2, true))
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          settleCanceled = resolve
        }),
    )
    .mockResolvedValueOnce(page('{"middle":1}\n', 2, true))
    .mockResolvedValueOnce(page('{"latest":1}\n', 3))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await waitIdle(log)
  const first = log.getSnapshot().window
  const scan = log.live()
  await vi.waitFor(() => expect(log.getSnapshot().scanOffset).toBe(2))
  expect(log.getSnapshot().window).toBe(first)
  log.cancel()
  settleCanceled(page('{"stale":1}\n', 3))
  await scan
  expect(log.getSnapshot().window).toBe(first)
  expect(log.getSnapshot().scanOffset).toBeUndefined()
  await log.live()
  expect(log.getSnapshot().window.lines.map(({ raw }) => raw)).toEqual(['{}', '{"middle":1}', '{"latest":1}'])
})

it('keeps redacted local diagnostics and safely refetches missing and transient reads', async () => {
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(
      new Response('{"error":{"code":"log_not_found","message":"run log is unavailable"}}', { status: 404 }),
    )
    .mockResolvedValueOnce(page('{}\n', 1))
    .mockResolvedValueOnce(
      new Response('{"error":{"code":"read_error","message":"disk unavailable password=my-password"}}', {
        status: 503,
      }),
    )
    .mockResolvedValueOnce(page('{"recovered":true}\n', 2))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await waitIdle(log)
  expect(log.getSnapshot().log.error).toContain('run log is unavailable')
  dispatchStreamEvent(11, event())
  await waitIdle(log)
  expect(fetchMock.mock.calls[1]?.[0]).toContain('offset=0')
  dispatchStreamEvent(11, event('run.finished'))
  await waitIdle(log)
  expect(log.getSnapshot().log.error).toContain('disk unavailable password=***')
  expect(log.getSnapshot().log.error).not.toContain('my-password')
  expect(windowEnd(log.getSnapshot().window)).toBe(1)
  await log.retry()
  expect(fetchMock.mock.calls[3]?.[0]).toContain('offset=1')
  expect(log.getSnapshot().log).toEqual({ loading: false })
  expect(windowEnd(log.getSnapshot().window)).toBe(2)
})

it('keeps malformed paging out of state and does not retry it on SSE', async () => {
  const fetchMock = vi.fn<typeof fetch>().mockResolvedValueOnce(page('', 0, true))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await waitIdle(log)
  expect(log.getSnapshot().log.error).toContain('invalid paging headers')
  dispatchStreamEvent(11, event())
  expect(fetchMock).toHaveBeenCalledTimes(1)
})

it('drops inactive run raw lines and prompts across switches and ignores their events', async () => {
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(page('{"old":1}\n', 1))
    .mockResolvedValueOnce(new Response('# Old prompt', { headers: { 'Content-Type': 'text/markdown' } }))
    .mockResolvedValueOnce(page('{"new":1}\n', 1))
    .mockResolvedValueOnce(
      new Response('{"error":{"code":"log_not_found","message":"prompt unavailable"}}', { status: 404 }),
    )
    .mockResolvedValueOnce(new Response('# New prompt', { headers: { 'Content-Type': 'text/markdown' } }))
  vi.stubGlobal('fetch', fetchMock)
  const old = mount()
  await waitIdle(old)
  await old.loadPrompt()
  expect(old.getSnapshot().prompt.value).toBe('# Old prompt')
  old.unmount()
  const fresh = mount(14)
  expect(old.getSnapshot().window.lines).toEqual([])
  expect(old.getSnapshot().prompt.value).toBeUndefined()
  await waitIdle(fresh)
  expect(fresh.getSnapshot().window.lines[0]?.raw).toBe('{"new":1}')
  dispatchStreamEvent(11, event())
  expect(fetchMock).toHaveBeenCalledTimes(3)
  await fresh.loadPrompt()
  expect(fresh.getSnapshot().prompt.error).toContain('prompt unavailable')
  expect(fresh.getSnapshot().log.error).toBeUndefined()
  await fresh.loadPrompt(true)
  expect(fresh.getSnapshot().prompt.value).toBe('# New prompt')
})

it('aborts both reads and rejects stale results when the session changes', async () => {
  let settleOld!: (response: Response) => void
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          settleOld = resolve
        }),
    )
    .mockImplementationOnce(() => new Promise(() => {}))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  const prompt = log.loadPrompt()
  useSessionStore.setState({ sessionId: 12, token: null })
  settleOld(page('{"stale":true}\n', 1))
  await prompt
  expect(fetchMock.mock.calls.map(([, options]) => options?.signal?.aborted)).toEqual([true, true])
  expect(log.getSnapshot().window.lines).toEqual([])
  dispatchStreamEvent(11, event())
  expect(fetchMock).toHaveBeenCalledTimes(2)
})
