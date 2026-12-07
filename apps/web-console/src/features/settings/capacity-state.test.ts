import { QueryObserver } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { saveNodeCapacity } from '@/api/node-controls'
import { queryClient } from '@/api/query-client'
import { knownCapacityKey } from '@/features/node/known-capacity'
import { MAX_DIAGNOSTIC_CHARS, toSingleLine } from '@/lib/api-error'
import { useSessionStore } from '@/session/store'
import { type CapacityState, capacityEditorOptions, reconcileCapacityState, saveCapacityState } from './capacity-state'

const token = 'private-console-token'
let session = { sessionId: 1 }

function nodeInfo(overrides: Partial<NodeInfo> = {}): NodeInfo {
  return {
    node_id: 'fixture',
    version: '1',
    healthy: true,
    slots: { used: 0, capacity: 3 },
    draining: false,
    drain_mode: '',
    active_runners: 0,
    unattached_runners: 0,
    repos: [],
    backends: {},
    ...overrides,
  }
}

function seedNode(overrides: Partial<NodeInfo> = {}) {
  queryClient.setQueryData<NodeInfo>(NODE_INFO_KEY, nodeInfo(overrides))
}

function getState(sessionId = session.sessionId) {
  return queryClient.getQueryData<CapacityState>(capacityEditorOptions(sessionId).queryKey)
}

function save(value = '7') {
  return saveCapacityState(queryClient, session, value, (capacity) => saveNodeCapacity({}, capacity))
}

function check() {
  return reconcileCapacityState(queryClient, session, new AbortController().signal)
}

function observe() {
  return new QueryObserver<CapacityState>(queryClient, capacityEditorOptions(session.sessionId))
}

function methods() {
  return fetchMock.mock.calls.map(([, init]) => init?.method)
}

function capacityResponse(capacity = 7) {
  return Response.json({ max_concurrent_tasks: capacity, etag: '"c1"' })
}

function errorResponse(status: number, text: string) {
  return Response.json({ error: { code: 'fixture', message: `${text}\n token=${token}` } }, { status })
}

function promiseResponse() {
  let release!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => {
    release = resolve
  })
  return { pending, release }
}

function expectBoundedSingleLine(text: string | undefined) {
  expect(text).toBeDefined()
  expect(text).toBe(toSingleLine(text ?? ''))
  expect(text?.split('\n')).toHaveLength(1)
  expect(text).not.toMatch(/[\p{Cc}\p{Cf}]/u)
  expect(text?.length).toBeLessThanOrEqual(MAX_DIAGNOSTIC_CHARS)
}

const DRAINING_READBACK =
  'The node is draining, so the effective capacity is 0 and the configured limit is hidden. Check again after undraining.'

let fetchMock: ReturnType<typeof vi.fn<typeof globalThis.fetch>>

beforeEach(() => {
  session = { sessionId: 1 }
  useSessionStore.setState({ phase: 'ready', ...session })
  seedNode()
  fetchMock = vi.fn<typeof globalThis.fetch>()
  vi.stubGlobal('fetch', fetchMock)
})

afterEach(() => {
  useSessionStore.getState().expire()
  queryClient.clear()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

describe('session node capacity state', () => {
  it('submits the latest cached edit before the form has rendered it', async () => {
    queryClient.setQueryData<CapacityState>(capacityEditorOptions(session.sessionId).queryKey, { draft: '5' })
    fetchMock.mockResolvedValueOnce(capacityResponse(5))

    await save('3')

    expect(methods()).toEqual(['PUT'])
    expect(fetchMock.mock.calls[0]?.[1]?.body).toBe(JSON.stringify({ max_concurrent_tasks: 5 }))
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)?.slots.capacity).toBe(5)
  })

  it('settles a held PUT after leaving, gates further PUTs behind readback, and reports a matching observation without claiming a commit', async () => {
    const { pending, release } = promiseResponse()
    fetchMock
      .mockReturnValueOnce(pending)
      .mockResolvedValueOnce(Response.json(nodeInfo({ slots: { used: 2, capacity: 7 } })))
    const leave = observe().subscribe(() => {})

    const saving = save('7')
    leave() // Navigate to Stats: the route unmounts while the PUT is still held.
    const blocked = save('7') // A save attempt from the returned page must not start a second PUT.
    await blocked
    expect(getState()?.saving).toBe(true)
    release(errorResponse(500, 'Reply failed'))
    await saving

    const returning = observe()
    const leaveAgain = returning.subscribe(() => {})
    const state = returning.getCurrentResult().data
    expect(state?.draft).toBe('7')
    expect(state?.saving).toBeUndefined()
    expect(state?.needsCheck).toBe(true)
    expect(state?.requested).toBe(7)
    const write = state?.notice
    expect(write?.error).toBe(true)
    expect(write?.text).toContain('HTTP 500')
    expect(write?.text).toContain('Reply failed token=***')
    expect(write?.text).not.toContain(token)
    expect(write?.text).toContain('The save outcome is uncertain.')
    expectBoundedSingleLine(write?.text)

    // While the outcome awaits readback, the helper rejects every further PUT.
    await save('7')
    expect(methods()).toEqual(['PUT'])

    // Explicit GET node/info reconciliation: the observed effective capacity matches.
    await check()
    expect(methods()).toEqual(['PUT', 'GET'])
    expect(new Headers(fetchMock.mock.calls[1]?.[1]?.headers).get('Authorization')).toBeNull()
    const resolved = returning.getCurrentResult().data
    expect(resolved?.draft).toBeUndefined()
    expect(resolved?.needsCheck).toBeUndefined()
    expect(resolved?.requested).toBeUndefined()
    expect(resolved?.notice).toEqual(write)
    expect(resolved?.readback).toEqual({
      error: false,
      text: 'The observed effective capacity of 7 matches the submitted value.',
    })
    // The observation must not imply that this particular PUT committed.
    expect(resolved?.readback?.text).not.toContain('saved')
    expect(queryClient.getQueryData<number>(knownCapacityKey(session.sessionId))).toBe(7)
    const info = queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)
    expect(info?.draining).toBe(false)
    expect(info?.slots.capacity).toBe(7)

    // The review is resolved: a deliberate save may start a new PUT.
    fetchMock.mockResolvedValueOnce(capacityResponse(7))
    await save('7')
    expect(methods()).toEqual(['PUT', 'GET', 'PUT'])
    expect(returning.getCurrentResult().data?.notice).toEqual({ error: false, text: 'Node capacity saved.' })
    leaveAgain()
  })

  it('does not settle a held PUT into a new login or restore its draft across sessions', async () => {
    const { pending, release } = promiseResponse()
    fetchMock
      .mockReturnValueOnce(pending)
      .mockResolvedValueOnce(Response.json({ id: 1, username: 'admin', role: 'admin' }))
    const leave = observe().subscribe(() => {})
    const saving = save('7')
    const oldId = session.sessionId
    useSessionStore.getState().expire()
    expect(getState(oldId)).toBeUndefined()
    expect(await useSessionStore.getState().login('admin', token)).toBe(true)
    session = { sessionId: useSessionStore.getState().sessionId }
    expect(session.sessionId).not.toBe(oldId)

    // The stale PUT actually committed server-side, but it belongs to the dead session.
    release(capacityResponse(7))
    await saving
    expect(getState(oldId)).toBeUndefined()
    expect(getState()).toBeUndefined()
    expect(queryClient.getQueryData<number>(knownCapacityKey(session.sessionId))).toBeUndefined()
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)).toBeUndefined()
    expect(methods()).toEqual(['PUT', 'POST'])
    leave()
  })

  it('clears the draft and publishes the saved capacity on a clean acknowledged success', async () => {
    fetchMock.mockResolvedValueOnce(capacityResponse(7))
    const leave = observe().subscribe(() => {})
    await save('7')
    expect(methods()).toEqual(['PUT'])
    const key = new Headers(fetchMock.mock.calls[0]?.[1]?.headers).get('Idempotency-Key')
    expect(key).toMatch(/^[\da-f-]{32,36}$/)
    expect(getState()).toEqual({ notice: { error: false, text: 'Node capacity saved.' } })
    expect(queryClient.getQueryData<number>(knownCapacityKey(session.sessionId))).toBe(7)
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)?.slots.capacity).toBe(7)
    leave()
  })

  it('retains the draft and a definite HTTP 400 diagnostic without gating or readback', async () => {
    fetchMock.mockResolvedValueOnce(errorResponse(400, 'Rejected limit'))
    const leave = observe().subscribe(() => {})
    queryClient.setQueryData<CapacityState>(capacityEditorOptions(session.sessionId).queryKey, { draft: '7' })
    await save()
    const state = getState()
    expect(state?.draft).toBe('7')
    expect(state?.needsCheck).toBeUndefined()
    expect(state?.requested).toBeUndefined()
    expect(state?.notice?.error).toBe(true)
    expect(state?.notice?.text).toContain('HTTP 400')
    expect(state?.notice?.text).toContain('Rejected limit token=***')
    expect(state?.notice?.text).not.toContain(token)
    expectBoundedSingleLine(state?.notice?.text)
    // Definite rejection: a corrected save is not gated behind a readback.
    fetchMock.mockResolvedValueOnce(capacityResponse(7))
    await save('7')
    expect(methods()).toEqual(['PUT', 'PUT'])
    expect(getState()).toEqual({ notice: { error: false, text: 'Node capacity saved.' } })
    leave()
  })

  it('requires read-back after the PUT deadline expires and refuses further PUTs until then', async () => {
    vi.useFakeTimers()
    fetchMock.mockReturnValueOnce(new Promise<Response>(() => {}))
    const leave = observe().subscribe(() => {})
    const saving = save('7')
    await vi.advanceTimersByTimeAsync(10_000)
    await saving
    const state = getState()
    expect(state?.draft).toBe('7')
    expect(state?.needsCheck).toBe(true)
    expect(state?.requested).toBe(7)
    expect(state?.notice?.text).toContain('timed out after 10s')
    expect(state?.notice?.text).toContain('The save outcome is uncertain.')
    expectBoundedSingleLine(state?.notice?.text)
    await save('7')
    expect(methods()).toEqual(['PUT'])
    leave()
  })

  it('releases the save block on a fresh mismatch, retains the draft and write diagnostic, and reports only the observed effective capacity', async () => {
    fetchMock.mockResolvedValueOnce(errorResponse(500, 'Reply failed')).mockResolvedValueOnce(Response.json(nodeInfo()))
    const leave = observe().subscribe(() => {})
    await save('7')
    const write = getState()?.notice
    await check()
    const state = getState()
    expect(state?.draft).toBe('7')
    expect(state?.needsCheck).toBeUndefined()
    expect(state?.requested).toBeUndefined()
    expect(state?.notice).toEqual(write)
    expect(write?.text).toContain('HTTP 500')
    expect(state?.readback).toEqual({
      error: true,
      text: 'The observed effective capacity is 3. You submitted 7. Review the draft before saving again.',
    })
    expect(state?.readback?.text).not.toContain('did not take effect')
    expect(state?.readback?.text).not.toContain('configured limit')
    expectBoundedSingleLine(state?.readback?.text)
    // Deliberate save is possible again after the released mismatch.
    fetchMock.mockResolvedValueOnce(capacityResponse(7))
    await save('7')
    expect(methods()).toEqual(['PUT', 'GET', 'PUT'])
    expect(getState()).toEqual({ notice: { error: false, text: 'Node capacity saved.' } })
    leave()
  })

  it('keeps the block, draft, and write diagnostic for a draining readback with separate check-again feedback', async () => {
    fetchMock
      .mockResolvedValueOnce(errorResponse(500, 'Reply failed'))
      .mockResolvedValueOnce(
        Response.json(nodeInfo({ draining: true, drain_mode: 'stage', slots: { used: 1, capacity: 0 } })),
      )
    const leave = observe().subscribe(() => {})
    await save('7')
    const write = getState()?.notice
    await check()
    const state = getState()
    expect(state?.draft).toBe('7')
    expect(state?.needsCheck).toBe(true)
    expect(state?.requested).toBe(7)
    expect(state?.notice).toEqual(write)
    expect(state?.readback).toEqual({ error: true, text: DRAINING_READBACK })
    // No prediction that the submitted limit takes effect after undraining.
    expect(state?.readback?.text).not.toContain('takes effect')
    expect(state?.readback?.text).not.toContain('7')
    expectBoundedSingleLine(state?.readback?.text)
    await save('7')
    expect(methods()).toEqual(['PUT', 'GET'])
    leave()
  })

  it('keeps the block, draft, and write diagnostic when the readback read fails, with separate redacted feedback', async () => {
    fetchMock
      .mockResolvedValueOnce(errorResponse(500, 'Reply failed'))
      .mockResolvedValueOnce(errorResponse(500, 'Read failed'))
    const leave = observe().subscribe(() => {})
    await save('7')
    const write = getState()?.notice
    await check()
    const state = getState()
    expect(state?.draft).toBe('7')
    expect(state?.needsCheck).toBe(true)
    expect(state?.requested).toBe(7)
    expect(state?.notice).toEqual(write)
    expect(state?.readback?.error).toBe(true)
    expect(state?.readback?.text).toContain('Check effective capacity failed (HTTP 500)')
    expect(state?.readback?.text).toContain('Read failed token=***')
    expect(state?.readback?.text).not.toContain(token)
    expect(state?.readback?.text).toContain('Check again to review the observed effective capacity.')
    expectBoundedSingleLine(state?.readback?.text)
    await save('7')
    expect(methods()).toEqual(['PUT', 'GET'])
    leave()
  })

  it('keeps the draft, pending result, diagnostics, and gating across node snapshot updates (heartbeat merges)', async () => {
    fetchMock.mockResolvedValueOnce(errorResponse(500, 'Reply failed'))
    const leave = observe().subscribe(() => {})
    await save('7')
    expect(getState()?.draft).toBe('7')
    // A node heartbeat merges into the cached snapshot without touching the session's form state.
    queryClient.setQueryData<NodeInfo>(NODE_INFO_KEY, nodeInfo({ slots: { used: 1, capacity: 3 } }))
    const state = getState()
    expect(state).toMatchObject({ draft: '7', needsCheck: true, requested: 7 })
    expect(state?.notice?.text).toContain('HTTP 500')
    expect(methods()).toEqual(['PUT'])
    leave()
  })

  it('rejects a non-positive or fractional limit without starting a PUT', async () => {
    const leave = observe().subscribe(() => {})
    await save('0')
    await save('-2')
    await save('2.5')
    expect(fetchMock).not.toHaveBeenCalled()
    expect(getState()?.notice?.text).toContain('Enter a positive whole number for maximum concurrent tasks.')
    expect(getState()?.draft).toBeUndefined()
    leave()
  })
})
