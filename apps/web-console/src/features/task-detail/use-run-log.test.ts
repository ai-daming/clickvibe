import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { useSessionStore } from '@/session/store'
import { dispatchStreamEvent } from '@/stream/use-event-stream'
import { createRunLogResource, matchesRunLogEvent, rawRunLogLine } from './use-run-log'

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

function mount() {
  const resource = createRunLogResource(identity)
  const listener = vi.fn<Parameters<typeof resource.subscribe>[0]>()
  const unsubscribe = resource.subscribe(listener)
  mounted.add(unsubscribe)
  return {
    ...resource,
    snapshot: () => listener.mock.lastCall?.[0],
    unmount() {
      unsubscribe()
      mounted.delete(unsubscribe)
    },
  }
}

it('matches only run progress or finish data for the exact task and numeric run ID', () => {
  expect(matchesRunLogEvent(event('run.finished'), 'task', 13)).toBe(true)
  expect(matchesRunLogEvent(event('run.progress'), 'task', 13)).toBe(true)
  for (const ignored of [
    event('task.updated'),
    event('run.progress', 'other'),
    event('run.finished', 'task', '13'),
    {
      ...event(),
      data: '{"run":{"task_id":"task","run_id":13}}',
    },
    { ...event(), data: 'bad JSON' },
  ]) {
    expect(matchesRunLogEvent(ignored, 'task', 13)).toBe(false)
  }
})

it('pages history, then coalesces matching events and resync into one catch-up read', async () => {
  let finishFirst!: (response: Response) => void
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          finishFirst = resolve
        }),
    )
    .mockResolvedValueOnce(page('{}\n', 2))
    .mockResolvedValueOnce(page('{"later":1}\n', 3))
    .mockResolvedValueOnce(page('', 3))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  dispatchStreamEvent(11, event())
  dispatchStreamEvent(11, event('run.finished'))
  dispatchStreamEvent(11)
  dispatchStreamEvent(11, event('run.progress', 'wrong'))
  expect(fetchMock).toHaveBeenCalledTimes(1)
  finishFirst(page('  {"first":1}  \n', 1, true))
  await vi.waitFor(() => expect(log.snapshot()?.count).toBe(3))
  expect(rawRunLogLine(log.snapshot()!.pages, 0)).toBe('  {"first":1}  ')
  expect(rawRunLogLine(log.snapshot()!.pages, 2)).toBe('{"later":1}')
  expect(fetchMock.mock.calls.map(([url]) => new URLSearchParams(String(url).split('?')[1]).get('offset'))).toEqual([
    '0',
    '1',
    '2',
  ])
  dispatchStreamEvent(11, event('run.progress', 'wrong'))
  dispatchStreamEvent(11, event('run.progress', 'task', 12))
  expect(fetchMock).toHaveBeenCalledTimes(3)
  dispatchStreamEvent(11)
  await vi.waitFor(() => expect(log.snapshot()?.log.loading).toBe(false))
  expect(fetchMock.mock.calls[3]?.[0]).toContain('offset=3')
})

it('keeps the last good offset after failure and recovers only on manual retry', async () => {
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(page('{}\n', 1, true))
    .mockResolvedValueOnce(
      new Response('{"error":{"code":"read_error","message":"disk unavailable password=my-password"}}', {
        status: 503,
      }),
    )
    .mockResolvedValueOnce(page('{"recovered":true}\n', 2))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await vi.waitFor(() => expect(log.snapshot()?.log.error).toContain('disk unavailable password=***'))
  expect(log.snapshot()?.log.error).not.toContain('my-password')
  expect(log.snapshot()?.count).toBe(1)
  dispatchStreamEvent(11, event())
  dispatchStreamEvent(11)
  expect(fetchMock).toHaveBeenCalledTimes(2)
  await log.refresh(true)
  expect(log.snapshot()?.log).toEqual({ loading: false })
  expect(log.snapshot()?.count).toBe(2)
  expect(fetchMock.mock.calls[2]?.[0]).toContain('offset=1')
})

it('stops malformed paging even with a queued stream trigger', async () => {
  const fetchMock = vi.fn<typeof fetch>().mockResolvedValue(page('', 0, true))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  dispatchStreamEvent(11, event())
  await vi.waitFor(() => expect(log.snapshot()?.log.error).toContain('invalid paging headers'))
  expect(fetchMock).toHaveBeenCalledTimes(1)
})

it('loads the prompt independently and retries its local error', async () => {
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(page('', 0))
    .mockResolvedValueOnce(
      new Response('{"error":{"code":"log_not_found","message":"run log is unavailable"}}', { status: 404 }),
    )
    .mockResolvedValueOnce(new Response('# Prompt', { headers: { 'Content-Type': 'text/markdown' } }))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  await vi.waitFor(() => expect(log.snapshot()?.log.loading).toBe(false))
  expect(fetchMock).toHaveBeenCalledTimes(1)
  await log.loadPrompt()
  expect(log.snapshot()?.prompt.error).toContain('run log is unavailable')
  expect(log.snapshot()?.log.error).toBeUndefined()
  await log.loadPrompt(true)
  expect(log.snapshot()?.prompt).toEqual({ loading: false, value: '# Prompt' })
  expect(fetchMock.mock.calls[2]?.[0]).toContain('?prompt=true')
})

it('aborts superseded reads and ignores their stale responses', async () => {
  let settleOld!: (response: Response) => void
  const fetchMock = vi
    .fn<typeof fetch>()
    .mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          settleOld = resolve
        }),
    )
    .mockResolvedValueOnce(page('{"fresh":true}\n', 1))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  const oldRequest = fetchMock.mock.calls[0]?.[1]
  log.unmount()
  expect(oldRequest?.signal?.aborted).toBe(true)
  const listener = vi.fn<NonNullable<Parameters<typeof log.subscribe>[0]>>()
  mounted.add(log.subscribe(listener))
  settleOld(page('{"stale":true}\n', 1))
  await vi.waitFor(() => expect(listener.mock.lastCall?.[0].count).toBe(1))
  expect(rawRunLogLine(listener.mock.lastCall![0].pages, 0)).toBe('{"fresh":true}')
})

it('aborts both reads immediately when the session changes', async () => {
  const fetchMock = vi.fn<typeof fetch>(() => new Promise(() => {}))
  vi.stubGlobal('fetch', fetchMock)
  const log = mount()
  const prompt = log.loadPrompt()
  useSessionStore.setState({ sessionId: 12, token: null })
  await prompt
  expect(fetchMock.mock.calls.map(([, options]) => options?.signal?.aborted)).toEqual([true, true])
  dispatchStreamEvent(11, event())
  expect(fetchMock).toHaveBeenCalledTimes(2)
})
