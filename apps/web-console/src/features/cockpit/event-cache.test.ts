import { QueryObserver } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY, type NodeInfo } from '@/api/node'
import { queryClient } from '@/api/query-client'
import { type AttentionRecord, TASKS_KEY, type TaskRecord, type TasksCacheData, type TasksSnapshot } from '@/api/tasks'
import {
  attentionForTask,
  beginTasksRead,
  beginTasksResync,
  ingestStreamEvent,
  mergeTasksData,
  needsAttention,
  setAttentionRecoveryHooks,
  useCockpitStore,
} from '@/features/cockpit/event-cache'
import { createTasksQueryFn } from '@/features/cockpit/use-tasks'
import { useSessionStore } from '@/session/store'

/** Recovery default between tests: bounded, fast, writes nothing. */
const notFoundFetch: typeof fetch = async () =>
  new Response(JSON.stringify({ error: { code: 'not_found', message: 'task not found' } }), { status: 404 })
const instantSleep = async (): Promise<void> => {}

/** Drain pending microtasks/timers (recovery chains are microtask-based). */
async function flush(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 0))
}

function deferred<T>(): { promise: Promise<T>; resolve: (value: T) => void } {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((res) => {
    resolve = res
  })
  return { promise, resolve }
}

function readySession(): number {
  const sessionId = useSessionStore.getState().sessionId + 1
  useSessionStore.setState({
    phase: 'ready',
    sessionId,
    token: 'tok',
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
  return sessionId
}

function task(overrides: Partial<TaskRecord> = {}): TaskRecord {
  return {
    id: 't-abc',
    issue_key: 'ai-daming/clickvibe#269',
    repo: 'ai-daming/clickvibe',
    issue_number: 269,
    title: 'Task cockpit',
    state: 'queued',
    branch: '',
    pr_number: 0,
    pr_url: '',
    created_at: '2026-02-10T10:00:00Z',
    updated_at: '2026-02-10T11:30:00Z',
    revision: 5,
    ...overrides,
  }
}

/** Commit a snapshot the way the real queryFn → structuralSharing path does. */
function commitSnapshot(snapshot: TasksSnapshot): void {
  const ticket = beginTasksRead() // also attaches the session listeners
  const incoming: TasksCacheData = {
    tasks: snapshot.tasks,
    cursor: snapshot.streamCursor,
    epoch: ticket.epoch,
    snapshot: true,
    attentions: {},
  }
  queryClient.setQueryData(TASKS_KEY, mergeTasksData(queryClient.getQueryData<TasksCacheData>(TASKS_KEY), incoming))
}

function cachedData(): TasksCacheData | undefined {
  return queryClient.getQueryData<TasksCacheData>(TASKS_KEY)
}

function getTaskAttention(id: string): AttentionRecord | undefined {
  const cache = cachedData()
  const task = cache?.tasks.find((entry) => entry.id === id)
  const attention = task === undefined ? undefined : attentionForTask(cache?.attentions, task)
  return attention?.status === 'open' ? attention : undefined
}

function cachedTasks(): TaskRecord[] {
  return cachedData()?.tasks ?? []
}

function event(id: string, name: string, payload: unknown): { id: string; event: string; data: string } {
  return { id, event: name, data: JSON.stringify(payload) }
}

const NODE: NodeInfo = {
  node_id: 'qa-node',
  version: '1.2.3',
  healthy: true,
  slots: { used: 1, capacity: 3 },
  draining: false,
  drain_mode: '',
  active_runners: 2,
  unattached_runners: 1,
  repos: ['ai-daming/clickvibe'],
  backends: { codex: true },
}

beforeEach(() => {
  queryClient.clear()
  readySession()
  setAttentionRecoveryHooks({ fetchImpl: notFoundFetch, sleep: instantSleep })
})

describe('snapshot commit and live updates', () => {
  it('commits a snapshot (null tasks normalized) and applies newer task events live', () => {
    commitSnapshot({ tasks: [], streamCursor: '5' })
    expect(cachedTasks()).toEqual([])

    ingestStreamEvent(event('10', 'task.updated', task({ revision: 6, state: 'running' })))
    expect(cachedTasks()).toHaveLength(1)
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'running' })

    // Exact cursor compare: '9' < '10' so id 9 is folded history, and a
    // repeated id 10 is dropped as already-folded.
    ingestStreamEvent(event('9', 'task.updated', task({ revision: 7 })))
    ingestStreamEvent(event('10', 'task.updated', task({ revision: 6, title: 'again' })))
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, title: 'Task cockpit' })

    // SSE folds apply only strictly newer revisions: no regression, no churn.
    ingestStreamEvent(event('11', 'task.updated', task({ revision: 4 })))
    ingestStreamEvent(event('12', 'task.updated', task({ revision: 6, title: 'same-revision' })))
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, title: 'Task cockpit' })
  })

  it('keeps live revisions over a racing snapshot and ignores stale duplicate GETs', () => {
    commitSnapshot({ tasks: [task({ state: 'queued' })], streamCursor: '5' })
    ingestStreamEvent(event('6', 'task.updated', task({ revision: 6, state: 'reviewing' })))

    // Same-era snapshot taken before event 6: the live revision 6 must
    // survive the authoritative commit.
    commitSnapshot({ tasks: [task({ revision: 4, state: 'queued' })], streamCursor: '7' })
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'reviewing' })

    // Same-era stale duplicate GET (lower cursor) never regresses the cache.
    commitSnapshot({ tasks: [task({ revision: 1 })], streamCursor: '3' })
    expect(cachedTasks()[0]).toMatchObject({ revision: 6 })
  })

  it('discards a snapshot whose GET spanned a resync and coalesces one fresh fetch', async () => {
    const sessionId = readySession()
    const gates: Array<(snapshot: { tasks: TaskRecord[]; stream_cursor: string }) => void> = []
    const fetchImpl: typeof fetch = () =>
      new Promise<Response>((resolve) => {
        gates.push((snapshot) => resolve(new Response(JSON.stringify(snapshot), { status: 200 })))
      })
    const observer = new QueryObserver(queryClient, {
      queryKey: TASKS_KEY,
      queryFn: createTasksQueryFn('tok', sessionId, fetchImpl),
      structuralSharing: (oldData: unknown, newData: unknown): TasksCacheData =>
        mergeTasksData(oldData as TasksCacheData | undefined, newData as TasksCacheData),
    })
    const unsubscribe = observer.subscribe(() => {})
    try {
      await vi.waitFor(() => expect(gates.length).toBe(1))

      // First resync: epoch reset, the stale-era tasks GET is cancelled and
      // the active query invalidated. An equal resync cursor coalesces.
      expect(beginTasksResync('42')).toBe(true)
      expect(useCockpitStore.getState().tasksResyncPending).toBe(true)
      expect(beginTasksResync('42')).toBe(false)

      // The recovery fetch lands with a fresh-timeline snapshot; the old
      // (cancelled) request can never commit its higher-revision memory.
      await vi.waitFor(() => expect(gates.length).toBe(2))
      gates[1]!({ tasks: [task({ revision: 1, state: 'queued' })], stream_cursor: '3' })
      await vi.waitFor(() => {
        const cache = cachedData()
        expect(cache?.cursor).toBe('3')
        expect(cache?.tasks[0]).toMatchObject({ revision: 1, state: 'queued' })
      })
      expect(useCockpitStore.getState().tasksResyncPending).toBe(false)
    } finally {
      unsubscribe()
    }
  })

  it('resync drops the overlay and buffers live events until the new snapshot lands', () => {
    commitSnapshot({ tasks: [task({ state: 'needs_input' })], streamCursor: '5' })
    ingestStreamEvent(
      event('6', 'attention.changed', {
        id: 1,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'Please review',
        revision: 5,
      }),
    )
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('Please review')

    expect(beginTasksResync('77')).toBe(true)
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // Pre-gap stale frames below the resync floor can never reappear...
    ingestStreamEvent(
      event('70', 'attention.changed', {
        id: 1,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'stale replay',
        revision: 5,
      }),
    )
    ingestStreamEvent(event('76', 'task.updated', task({ revision: 9, state: 'running' })))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(cachedTasks()[0]).toMatchObject({ state: 'needs_input', revision: 5 })
    // ...while post-gap frames above the floor buffer only (suspended era).
    ingestStreamEvent(event('78', 'task.updated', task({ revision: 2, state: 'running' })))
    expect(cachedTasks()[0]).toMatchObject({ state: 'needs_input' })

    commitSnapshot({ tasks: [task({ revision: 2, state: 'running' })], streamCursor: '79' })
    expect(cachedTasks()[0]).toMatchObject({ revision: 2, state: 'running' })
    expect(useCockpitStore.getState().tasksResyncPending).toBe(false)
  })

  it('blocks lower replays of any kind behind the highest seen SSE id', () => {
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    // A higher task frame raises the global ordered-stream floor without
    // changing the row (same revision)...
    ingestStreamEvent(event('100', 'task.updated', task({ revision: 5, title: 'floor bump' })))
    expect(cachedTasks()[0]).toMatchObject({ revision: 5, title: 'Task cockpit' })
    // ...so a lower attention replay stays blocked even though the task row
    // would match it and the list cursor does not reach this high.
    ingestStreamEvent(
      event('90', 'attention.changed', {
        id: 1,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'replay',
        revision: 5,
      }),
    )
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // Heartbeats and unknown frames raise the floor equally.
    ingestStreamEvent(
      event('130', 'node.heartbeat', {
        node_id: 'qa-node',
        healthy: true,
        ts: new Date().toISOString(),
      }),
    )
    ingestStreamEvent({ id: '120', event: 'run.updated', data: '{"x":1}' })
    ingestStreamEvent(
      event('110', 'attention.changed', {
        id: 2,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'replay',
        revision: 5,
      }),
    )
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // Frames above the floor fold normally.
    ingestStreamEvent(
      event('131', 'attention.changed', {
        id: 3,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'live',
        revision: 5,
      }),
    )
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('live')
  })

  it('buffers events before the first snapshot and folds the exact-cursor suffix at commit', () => {
    ingestStreamEvent(event('3', 'task.updated', task({ revision: 2, title: 'buffered' })))
    expect(cachedTasks()).toEqual([])
    commitSnapshot({ tasks: [task({ revision: 1 })], streamCursor: '2' })
    // id 3 > cursor 2: the buffered suffix replays over the fetched array.
    expect(cachedTasks()[0]).toMatchObject({ revision: 2, title: 'buffered' })
    // Events already inside the snapshot are not double-applied.
    commitSnapshot({ tasks: [task({ revision: 3, title: 'snapshot' })], streamCursor: '4' })
    expect(cachedTasks()[0]).toMatchObject({ revision: 3, title: 'snapshot' })
  })
})

describe('attention overlay', () => {
  function attentionEvent(
    id: string,
    attention: Partial<AttentionRecord> & Pick<AttentionRecord, 'id'>,
    status: 'open' | 'resolved',
  ) {
    return event(id, 'attention.changed', {
      task_id: 't-abc',
      kind: 'needs_input',
      prompt_text: `prompt ${attention.id}`,
      revision: 5,
      status,
      ...attention,
    })
  }

  it('applies matching open attention and tracks exact status incl. resolved tombstones', () => {
    commitSnapshot({ tasks: [task({ state: 'needs_input' })], streamCursor: '5' })
    ingestStreamEvent(attentionEvent('101', { id: 1 }, 'open'))
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('prompt 1')

    // A newer open attention supersedes by id.
    ingestStreamEvent(attentionEvent('103', { id: 3, prompt_text: 'prompt 3' }, 'open'))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 3, status: 'open' })
    // A late resolve of the superseded entry (different id) never clobbers.
    ingestStreamEvent(attentionEvent('104', { id: 1 }, 'resolved'))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 3, status: 'open' })
    // Resolving the exact current entry keeps a resolved tombstone...
    ingestStreamEvent(attentionEvent('105', { id: 3 }, 'resolved'))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 3, status: 'resolved' })
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(needsAttention(cachedTasks()[0]!, cachedData()?.attentions)).toBe(false)
    // ...so an older open attention can never resurrect the queue entry.
    ingestStreamEvent(attentionEvent('106', { id: 2 }, 'open'))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 3, status: 'resolved' })
    expect(getTaskAttention('t-abc')).toBeUndefined()
  })

  it('requires matching state/kind and a live task, and never shows closed work', () => {
    commitSnapshot({ tasks: [task({ state: 'ready_to_merge' })], streamCursor: '5' })
    // needs_input kind on a ready_to_merge task: rejected.
    ingestStreamEvent(attentionEvent('101', { id: 1 }, 'open'))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // Matching ready_to_merge kind applies.
    ingestStreamEvent(attentionEvent('102', { id: 1, kind: 'ready_to_merge' }, 'open'))
    expect(getTaskAttention('t-abc')).toBeDefined()

    commitSnapshot({ tasks: [task({ state: 'reconcile' })], streamCursor: '6' })
    // The overlay was reset with the cache; reconcile_required is the real kind here.
    ingestStreamEvent(attentionEvent('110', { id: 4, kind: 'needs_input' }, 'open'))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    ingestStreamEvent(attentionEvent('111', { id: 4, kind: 'reconcile_required' }, 'open'))
    expect(getTaskAttention('t-abc')).toMatchObject({ id: 4, kind: 'reconcile_required' })

    // Attention ahead of the cached task revision: rejected as out of order.
    ingestStreamEvent(attentionEvent('112', { id: 5, revision: 9 }, 'open'))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 4 })

    // Closed work is never shown, and an unknown task never gets an entry.
    commitSnapshot({ tasks: [task({ state: 'merged' })], streamCursor: '7' })
    ingestStreamEvent(attentionEvent('120', { id: 6 }, 'open'))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    ingestStreamEvent(
      event('130', 'attention.changed', {
        id: 7,
        task_id: 't-unknown',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'stray',
        revision: 1,
      }),
    )
    expect(getTaskAttention('t-unknown')).toBeUndefined()

    // The task leaving the attention states drops any overlay entry.
    commitSnapshot({ tasks: [task({ state: 'needs_input' })], streamCursor: '8' })
    ingestStreamEvent(attentionEvent('140', { id: 8 }, 'open'))
    expect(getTaskAttention('t-abc')).toBeDefined()
    ingestStreamEvent(event('150', 'task.updated', task({ revision: 6, state: 'reviewing' })))
    expect(getTaskAttention('t-abc')).toBeUndefined()
  })
})

describe('node heartbeat merge', () => {
  const iso = (ms: number): string => new Date(ms).toISOString()

  function heartbeat(id: string, ts: string, overrides: Record<string, unknown> = {}) {
    return event(id, 'node.heartbeat', {
      node_id: 'qa-node',
      healthy: true,
      slots: { used: 2, capacity: 0 },
      draining: true,
      drain_mode: 'task',
      ts,
      ...overrides,
    })
  }

  it('patches only validated fresh heartbeats and preserves omitted node fields', async () => {
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    await new Promise((resolve) => setTimeout(resolve, 10))
    const beforeUpdatedAt = queryClient.getQueryState(NODE_INFO_KEY)?.dataUpdatedAt ?? 0

    // Older than the authoritative write: never patched.
    ingestStreamEvent(heartbeat('10', iso(Date.now() - 5000)))
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)?.slots).toEqual({ used: 1, capacity: 3 })

    // Fresh vs dataUpdatedAt and monotonic vs last applied: patch, keeping
    // omitted fields (no fabricated runner counts) and dataUpdatedAt itself.
    const fresh = Date.now()
    ingestStreamEvent(heartbeat('11', iso(fresh)))
    const patched = queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)
    expect(patched).toMatchObject({
      healthy: true,
      draining: true,
      drain_mode: 'task',
      slots: { used: 2, capacity: 0 },
      active_runners: 2,
      unattached_runners: 1,
      version: '1.2.3',
      repos: NODE.repos,
    })
    expect(queryClient.getQueryState(NODE_INFO_KEY)?.dataUpdatedAt).toBe(beforeUpdatedAt)

    // Historical (≤ last applied) and impossible/future timestamps are rejected.
    ingestStreamEvent(heartbeat('12', iso(fresh - 1000)))
    ingestStreamEvent(heartbeat('13', iso(Date.now() + 10 * 60_000)))
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)?.slots).toEqual({ used: 2, capacity: 0 })
  })

  it('refreshes omitted runner counts and leaves the in-flight M1 recovery alone', async () => {
    const sessionId = readySession()
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    let releaseRecovery!: (snapshot: NodeInfo) => void
    let recoverySignal: AbortSignal | undefined
    const fetchNode = vi.fn(({ signal }: { signal: AbortSignal }) => {
      if (fetchNode.mock.calls.length === 1) {
        return Promise.resolve({ ...NODE, active_runners: 5, unattached_runners: 2 })
      }
      recoverySignal = signal
      return new Promise<NodeInfo>((resolve) => {
        releaseRecovery = resolve
      })
    })
    const observer = new QueryObserver(queryClient, {
      queryKey: NODE_INFO_KEY,
      queryFn: fetchNode,
      staleTime: Infinity,
    })
    const unsubscribe = observer.subscribe(() => {})
    try {
      ingestStreamEvent(heartbeat('10', iso(Date.now())))
      await vi.waitFor(() => {
        expect(queryClient.getQueryData(NODE_INFO_KEY)).toMatchObject({ active_runners: 5, unattached_runners: 2 })
      })
      ingestStreamEvent(heartbeat('11', iso(Date.now())))
      expect(fetchNode).toHaveBeenCalledTimes(1)

      expect(useSessionStore.getState().beginResync(sessionId)).toBe(true)
      await vi.waitFor(() => expect(fetchNode).toHaveBeenCalledTimes(2))
      ingestStreamEvent(heartbeat('12', iso(Date.now())))
      expect(fetchNode).toHaveBeenCalledTimes(2)
      expect(recoverySignal?.aborted).toBe(false)
      releaseRecovery({ ...NODE, active_runners: 6 })
      await vi.waitFor(() => expect(useSessionStore.getState().resync).toBeNull())
      expect(queryClient.getQueryData(NODE_INFO_KEY)).toMatchObject({ active_runners: 6 })
    } finally {
      unsubscribe()
    }
  })

  it('falls back to refresh instead of patching on a node identity mismatch', () => {
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    ingestStreamEvent(heartbeat('10', iso(Date.now()), { node_id: 'other-node' }))
    const merged = queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)
    expect(merged?.node_id).toBe('qa-node')
    expect(merged?.slots).toEqual({ used: 1, capacity: 3 })
  })

  it('never patches the node cache while the M1 resync recovery is active', () => {
    const sessionId = readySession()
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    expect(useSessionStore.getState().beginResync(sessionId)).toBe(true)
    ingestStreamEvent(heartbeat('10', iso(Date.now())))
    const merged = queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)
    expect(merged?.draining).toBe(false)
    expect(merged?.slots).toEqual({ used: 1, capacity: 3 })
  })

  it('ignores malformed heartbeat payloads and non-int64 event ids safely', () => {
    queryClient.setQueryData(NODE_INFO_KEY, NODE)
    expect(() =>
      ingestStreamEvent(event('10', 'node.heartbeat', { node_id: 'qa-node', healthy: true, ts: 'not-a-time' })),
    ).not.toThrow()
    ingestStreamEvent(heartbeat('11', iso(Date.now()), { slots: { used: '3', capacity: [] } }))
    expect(() => ingestStreamEvent({ id: 'x', event: 'node.heartbeat', data: '{}' })).not.toThrow()
    expect(() => ingestStreamEvent({ id: '11', event: 'run.updated', data: 'not-json' })).not.toThrow()
    expect(() => ingestStreamEvent({ id: '12', event: 'task.updated', data: '{oops' })).not.toThrow()
    expect(queryClient.getQueryData<NodeInfo>(NODE_INFO_KEY)?.slots).toEqual({ used: 1, capacity: 3 })
  })
})

describe('session guards', () => {
  it('ignores frames once the session is gone', () => {
    commitSnapshot({ tasks: [task()], streamCursor: '5' })
    useSessionStore.getState().logout()
    ingestStreamEvent(event('6', 'task.updated', task({ revision: 9 })))
    expect(queryClient.getQueryData(TASKS_KEY)).toBeUndefined() // cleared by logout
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(useCockpitStore.getState().tasksResyncPending).toBe(false)
  })

  it('refuses resync handling outside a ready session', () => {
    useSessionStore.getState().logout()
    expect(beginTasksResync('1')).toBe(false)
  })

  it('expires the session on a tasks 401 and treats aborts as deliberate', async () => {
    const sessionId = readySession()
    const unauthorizedFetch: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }), { status: 401 })
    const queryFn = createTasksQueryFn('tok', sessionId, unauthorizedFetch)
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toMatchObject({ kind: 'unauthorized' })
    expect(useSessionStore.getState().phase).toBe('anonymous')

    // Late 401 from a superseded session never expires the new one.
    const stillReady = readySession()
    const stale = createTasksQueryFn('tok', stillReady - 1, unauthorizedFetch)
    await expect(stale({ signal: new AbortController().signal })).rejects.toMatchObject({ kind: 'unauthorized' })
    expect(useSessionStore.getState().phase).toBe('ready')

    // A caller abort is deliberate cancellation, not expiry.
    const abortedController = new AbortController()
    abortedController.abort()
    const aborted = createTasksQueryFn('tok', stillReady, unauthorizedFetch)
    await expect(aborted({ signal: abortedController.signal })).rejects.toMatchObject({ name: 'AbortError' })
    expect(useSessionStore.getState().phase).toBe('ready')
  })
})

describe('attention prompts survive the snapshot handoff (snapshot cursor covers task rows only)', () => {
  const openPrompt = {
    id: 1,
    task_id: 't-abc',
    kind: 'needs_input',
    status: 'open',
    prompt_text: 'Choose the target branch',
    revision: 5,
  }

  it('replays a buffered attention frame covered by the snapshot cursor at commit', () => {
    // SSE first: the frame arrives while the cache era is suspended...
    ingestStreamEvent(event('42', 'attention.changed', openPrompt))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // ...then a snapshot whose cursor covers event 42 commits. The cursor
    // covers task rows only, so the buffered attention frame still replays.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '42' })
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch')
    // A re-delivery of the exact same frame id is a no-op, not a duplicate.
    ingestStreamEvent(event('42', 'attention.changed', openPrompt))
    expect(Object.keys(cachedData()?.attentions ?? {})).toEqual(['t-abc'])
  })

  it('folds an attention frame that arrives after a snapshot already covered it', () => {
    // Snapshot first, SSE replay after: the frame sits below the snapshot
    // cursor yet was never part of the fetched rows, so it must still apply.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '42' })
    ingestStreamEvent(event('42', 'attention.changed', openPrompt))
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch')

    // Malformed and unknown frames never poison the attention cursor.
    ingestStreamEvent({ id: '43', event: 'attention.changed', data: '{oops' })
    ingestStreamEvent({ id: '44', event: 'run.updated', data: '{"x":1}' })
    ingestStreamEvent(event('45', 'attention.changed', { ...openPrompt, id: 2, prompt_text: 'newer prompt' }))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 2, status: 'open' })
    // Stale revisions stay rejected: monotonic task rows gate the overlay.
    ingestStreamEvent(event('46', 'attention.changed', { ...openPrompt, id: 3, revision: 4 }))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 2 })
  })

  it('replays ordered open→resolve history under the snapshot cursor into a tombstone', () => {
    // Both frames land below the eventual snapshot cursor while suspended;
    // the buffer keeps only the superseding newest (resolved) per task.
    ingestStreamEvent(event('40', 'attention.changed', openPrompt))
    ingestStreamEvent(event('41', 'attention.changed', { ...openPrompt, status: 'resolved' }))
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '41' })
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 1, status: 'resolved' })
    expect(needsAttention(cachedTasks()[0]!, cachedData()?.attentions)).toBe(false)
    // A late replay of the older open frame can never resurrect the queue.
    ingestStreamEvent(event('39', 'attention.changed', openPrompt))
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 1, status: 'resolved' })
  })

  it('resolves live frames into tombstones that survive later snapshot commits', () => {
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '30' })
    ingestStreamEvent(event('31', 'attention.changed', openPrompt))
    ingestStreamEvent(event('32', 'attention.changed', { ...openPrompt, status: 'resolved' }))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // The next commit replays the buffered pair (idempotent) and the
    // tombstone still blocks resurrection.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '40' })
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 1, status: 'resolved' })
    expect(needsAttention(cachedTasks()[0]!, cachedData()?.attentions)).toBe(false)
  })

  it('keeps the real query pipeline (queryFn → structuralSharing) handoff-safe', async () => {
    const sessionId = useSessionStore.getState().sessionId
    const observer = new QueryObserver(queryClient, {
      queryKey: TASKS_KEY,
      queryFn: createTasksQueryFn('tok', sessionId, async () =>
        Response.json({ tasks: [task({ state: 'needs_input', revision: 5 })], stream_cursor: '42' }),
      ),
      structuralSharing: (oldData: unknown, newData: unknown): TasksCacheData =>
        mergeTasksData(oldData as TasksCacheData | undefined, newData as TasksCacheData),
    })
    const unsubscribe = observer.subscribe(() => {})
    try {
      await observer.refetch()
      expect(cachedTasks()[0]).toMatchObject({ state: 'needs_input' })
      // The snapshot covered event 42; its replay still restores the prompt.
      ingestStreamEvent(event('42', 'attention.changed', openPrompt))
      expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch')
    } finally {
      unsubscribe()
    }
  })
})

describe('scoped attention recovery via GET /api/v1/tasks/{id}', () => {
  const openPrompt = {
    id: 1,
    task_id: 't-abc',
    kind: 'needs_input',
    status: 'open',
    prompt_text: 'Choose the target branch',
    revision: 5,
  }

  function detailBody(id: string, state: string, attention: unknown): unknown {
    return { ...task({ id, state }), attention }
  }

  function promptFor(id: string, state: string): Record<string, unknown> {
    const kind =
      state === 'ready_to_merge' ? 'ready_to_merge' : state === 'reconcile' ? 'reconcile_required' : 'needs_input'
    return { id: 9, task_id: id, kind, status: 'open', prompt_text: `prompt-${id}`, revision: 5 }
  }

  it('recovers unknown prompts after the initial load snapshot, two at a time', async () => {
    const requested: string[] = []
    let inFlight = 0
    let maxInFlight = 0
    const gates: Array<() => void> = []
    const states: Record<string, string> = {
      't-a': 'needs_input',
      't-b': 'ready_to_merge',
      't-c': 'reconcile',
    }
    const recoveryFetch: typeof fetch = (input) => {
      const id = decodeURIComponent(String(input).split('/').pop() ?? '')
      requested.push(id)
      inFlight += 1
      maxInFlight = Math.max(maxInFlight, inFlight)
      return new Promise<Response>((resolve) => {
        gates.push(() => {
          inFlight -= 1
          resolve(
            new Response(
              JSON.stringify(detailBody(id, states[id] ?? 'needs_input', promptFor(id, states[id] ?? 'needs_input'))),
              { status: 200 },
            ),
          )
        })
      })
    }
    setAttentionRecoveryHooks({ fetchImpl: recoveryFetch, sleep: instantSleep })
    commitSnapshot({
      tasks: [
        task({ id: 't-a', state: 'needs_input' }),
        task({ id: 't-b', state: 'ready_to_merge', updated_at: '2026-02-10T09:00:00Z' }),
        task({ id: 't-c', state: 'reconcile', updated_at: '2026-02-10T08:00:00Z' }),
        task({ id: 't-run', state: 'running' }),
      ],
      streamCursor: '10',
    })
    // Only the attention-state tasks lacking a prompt are fetched, at most
    // two at a time; the running task is never touched.
    await vi.waitFor(() => expect(requested).toHaveLength(2))
    expect(maxInFlight).toBe(2)
    expect(requested.every((id) => Object.hasOwn(states, id))).toBe(true)
    gates.splice(0).forEach((release) => {
      release()
    })
    await vi.waitFor(() => expect(requested).toHaveLength(3))
    gates.splice(0).forEach((release) => {
      release()
    })
    await vi.waitFor(() => {
      expect(getTaskAttention('t-a')?.prompt_text).toBe('prompt-t-a')
      expect(getTaskAttention('t-b')?.prompt_text).toBe('prompt-t-b')
      expect(getTaskAttention('t-c')?.prompt_text).toBe('prompt-t-c')
    })
    expect(requested).not.toContain('t-run')
  })

  it('recovers the prompt lost to a genuine retention gap after resync', async () => {
    const recoveryFetch: typeof fetch = async () =>
      new Response(
        JSON.stringify(
          detailBody('t-abc', 'needs_input', {
            id: 1,
            task_id: 't-abc',
            kind: 'needs_input',
            status: 'open',
            prompt_text: 'Choose the target branch',
            revision: 5,
          }),
        ),
        { status: 200 },
      )
    let detailCalls = 0
    const countingFetch: typeof fetch = async (input) => {
      detailCalls += 1
      return recoveryFetch(input)
    }
    setAttentionRecoveryHooks({ fetchImpl: countingFetch, sleep: instantSleep })

    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    ingestStreamEvent(
      event('6', 'attention.changed', {
        id: 1,
        task_id: 't-abc',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'Choose the target branch',
        revision: 5,
      }),
    )
    expect(getTaskAttention('t-abc')).toBeDefined()

    // Retention gap: events after 6 are gone for good, the resync clears the
    // overlay, and the fresh snapshot alone cannot carry the prompt.
    expect(beginTasksResync('100')).toBe(true)
    expect(getTaskAttention('t-abc')).toBeUndefined()
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '100' })
    await vi.waitFor(() => expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch'))
    expect(useCockpitStore.getState().tasksResyncPending).toBe(false)

    // The prompt is known now: further commits fetch nothing.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '101' })
    await flush()
    expect(detailCalls).toBe(1)
  })

  it('keeps a slow recovered detail from racing the stream or resurrecting resolved prompts', async () => {
    const gate = deferred<Response>()
    const signals: Array<AbortSignal | null | undefined> = []
    const slowFetch: typeof fetch = (_input, init) => {
      signals.push(init?.signal)
      return gate.promise
    }
    setAttentionRecoveryHooks({ fetchImpl: slowFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(signals).toHaveLength(1))

    // While the detail GET is in flight the stream resolves the attention and
    // advances the task (revision 6, reviewing).
    ingestStreamEvent(event('6', 'attention.changed', openPrompt))
    ingestStreamEvent(event('7', 'attention.changed', { ...openPrompt, status: 'resolved' }))
    ingestStreamEvent(
      event('8', 'task.updated', task({ revision: 6, state: 'reviewing', updated_at: '2026-02-10T12:00:00Z' })),
    )
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'reviewing' })

    // The stale authoritative pair (revision 5, still open) lands last...
    gate.resolve(new Response(JSON.stringify(detailBody('t-abc', 'needs_input', openPrompt)), { status: 200 }))
    await flush()
    // ...and must change nothing: the row stays revision 6 and the resolved
    // prompt never comes back.
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'reviewing' })
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(needsAttention(cachedTasks()[0]!, cachedData()?.attentions)).toBe(false)
  })

  it('rechecks pending revision/state before the queued attempt and skips stale work', async () => {
    let calls = 0
    const countingFetch: typeof fetch = async () => {
      calls += 1
      return new Response(JSON.stringify(detailBody('t-abc', 'needs_input', openPrompt)), { status: 200 })
    }
    setAttentionRecoveryHooks({ fetchImpl: countingFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    // The task advances before the queued attempt starts (microtask): the
    // recheck voids it and no GET is issued.
    ingestStreamEvent(event('6', 'task.updated', task({ revision: 6, state: 'reviewing' })))
    await flush()
    expect(calls).toBe(0)
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'reviewing' })
  })

  it('rechecks pending work before retries and voids attempts that raced the stream', async () => {
    let calls = 0
    const failingThenHanging: typeof fetch = async () => {
      calls += 1
      if (calls === 1) throw new TypeError('fetch failed')
      return new Promise<Response>(() => {}) // never settles; must never be reached
    }
    setAttentionRecoveryHooks({
      fetchImpl: failingThenHanging,
      sleep: async () => {
        // While the abortable backoff runs, the stream advances the task.
        ingestStreamEvent(event('6', 'task.updated', task({ revision: 6, state: 'reviewing' })))
      },
    })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await flush()
    // The retry recheck sees the advanced task and stops without a second
    // GET or any stale apply.
    expect(calls).toBe(1)
    expect(cachedTasks()[0]).toMatchObject({ revision: 6, state: 'reviewing' })
  })

  it('discards a detail answered after a newer snapshot and lets the rerun re-ask', async () => {
    let calls = 0
    const gate = deferred<Response>()
    const firstGated: typeof fetch = async () => {
      calls += 1
      if (calls === 1) return gate.promise
      return new Response(JSON.stringify(detailBody('t-abc', 'needs_input', openPrompt)), { status: 200 })
    }
    setAttentionRecoveryHooks({ fetchImpl: firstGated, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(calls).toBe(1))
    // A newer snapshot commits while the stale GET is in flight; the rerun
    // pass it schedules must issue the fresh authoritative request.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '9' })
    gate.resolve(new Response(JSON.stringify(detailBody('t-abc', 'needs_input', null)), { status: 200 }))
    await vi.waitFor(() => expect(calls).toBe(2))
    await vi.waitFor(() => expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch'))
  })

  it('discards a detail that raced a stream answer and keeps the stream result', async () => {
    const gate = deferred<Response>()
    const signals: Array<AbortSignal | null | undefined> = []
    const slowFetch: typeof fetch = (_input, init) => {
      signals.push(init?.signal)
      return gate.promise
    }
    setAttentionRecoveryHooks({ fetchImpl: slowFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(signals).toHaveLength(1))
    // The stream delivers the prompt while the detail GET is in flight.
    ingestStreamEvent(event('6', 'attention.changed', { ...openPrompt, id: 7, prompt_text: 'from stream' }))
    // The (newer-id) detail answer lands last and must be voided by the
    // arrived attention — not overwrite the stream result via supersedes.
    gate.resolve(
      new Response(
        JSON.stringify(detailBody('t-abc', 'needs_input', { ...openPrompt, id: 9, prompt_text: 'from detail' })),
        { status: 200 },
      ),
    )
    await flush()
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('from stream')
    expect(cachedData()?.attentions['t-abc']).toMatchObject({ id: 7 })
  })

  it('records an authoritative null verdict and blocks only subsumed historical replays', async () => {
    let calls = 0
    const nullFetch: typeof fetch = async () => {
      calls += 1
      return new Response(JSON.stringify(detailBody('t-abc', 'needs_input', null)), { status: 200 })
    }
    setAttentionRecoveryHooks({ fetchImpl: nullFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '50' })
    await vi.waitFor(() => expect(calls).toBe(1))
    expect(getTaskAttention('t-abc')).toBeUndefined()

    // A historical open replay covered by the captured list cursor (id ≤ 50)
    // can never overwrite the authoritative null...
    ingestStreamEvent(event('30', 'attention.changed', { ...openPrompt, prompt_text: 'historical' }))
    expect(getTaskAttention('t-abc')).toBeUndefined()
    // ...and the verdict answers the still-missing prompt: re-asking the
    // same cursor commits nothing.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '50' })
    await flush()
    expect(calls).toBe(1)

    // A genuinely newer stream event still applies normally.
    ingestStreamEvent(event('60', 'attention.changed', { ...openPrompt, id: 2, prompt_text: 'fresh' }))
    expect(getTaskAttention('t-abc')?.prompt_text).toBe('fresh')
  })

  it('never fabricates prompts from authoritative null or 404 details', async () => {
    let calls = 0
    const failingFetch: typeof fetch = async () => {
      calls += 1
      if (calls === 1) return new Response(JSON.stringify(detailBody('t-abc', 'needs_input', null)), { status: 200 })
      return new Response(JSON.stringify({ error: { code: 'not_found', message: 'task not found' } }), { status: 404 })
    }
    setAttentionRecoveryHooks({ fetchImpl: failingFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(calls).toBe(1))
    expect(getTaskAttention('t-abc')).toBeUndefined()

    // The still-missing prompt retries on the next snapshot commit; the 404
    // is final (no retry storm) and the session stays alive.
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '6' })
    await vi.waitFor(() => expect(calls).toBe(2))
    await flush()
    expect(getTaskAttention('t-abc')).toBeUndefined()
    expect(useSessionStore.getState().phase).toBe('ready')
  })

  it('retries transient failures with backoff and succeeds', async () => {
    const delays: number[] = []
    let calls = 0
    const flakyFetch: typeof fetch = async () => {
      calls += 1
      if (calls < 3) throw new TypeError('fetch failed')
      return new Response(
        JSON.stringify(
          detailBody('t-abc', 'needs_input', {
            id: 1,
            task_id: 't-abc',
            kind: 'needs_input',
            status: 'open',
            prompt_text: 'Choose the target branch',
            revision: 5,
          }),
        ),
        { status: 200 },
      )
    }
    setAttentionRecoveryHooks({
      fetchImpl: flakyFetch,
      sleep: async (ms) => {
        delays.push(ms)
      },
    })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(getTaskAttention('t-abc')?.prompt_text).toBe('Choose the target branch'))
    expect(calls).toBe(3)
    expect(delays).toEqual([250, 250])
  })

  it('gives up after three attempts on a persistent 500 and reruns on the next commit', async () => {
    let calls = 0
    const failingFetch: typeof fetch = async () => {
      calls += 1
      return new Response(JSON.stringify({ error: { code: 'internal_error', message: 'boom' } }), { status: 500 })
    }
    setAttentionRecoveryHooks({ fetchImpl: failingFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(calls).toBe(3))
    expect(getTaskAttention('t-abc')).toBeUndefined()

    // The next snapshot commit starts a fresh bounded pass (3 more tries).
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '6' })
    await vi.waitFor(() => expect(calls).toBe(6))
    expect(useSessionStore.getState().phase).toBe('ready')
  })

  it('expires the session on a detail 401 and stops without retrying', async () => {
    let calls = 0
    const unauthorizedFetch: typeof fetch = async () => {
      calls += 1
      return new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }), { status: 401 })
    }
    setAttentionRecoveryHooks({ fetchImpl: unauthorizedFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(useSessionStore.getState().phase).toBe('anonymous'))
    expect(calls).toBe(1)
  })

  it('aborts in-flight detail fetches when the session changes and ignores late responses', async () => {
    const gate = deferred<Response>()
    const signals: Array<AbortSignal | null | undefined> = []
    const hangingFetch: typeof fetch = (_input, init) => {
      signals.push(init?.signal)
      return gate.promise
    }
    setAttentionRecoveryHooks({ fetchImpl: hangingFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(signals).toHaveLength(1))

    useSessionStore.getState().logout()
    // Production closeSession always moves the session id (internal ++sequence);
    // the fixture's synthetic sessionId would collide with it, so mirror the
    // teardown's id change to fire the cockpit session-change listener.
    useSessionStore.setState({ sessionId: useSessionStore.getState().sessionId + 1 })
    expect(signals[0]?.aborted).toBe(true)
    gate.resolve(
      new Response(
        JSON.stringify(
          detailBody('t-abc', 'needs_input', {
            id: 1,
            task_id: 't-abc',
            kind: 'needs_input',
            status: 'open',
            prompt_text: 'late prompt',
            revision: 5,
          }),
        ),
        { status: 200 },
      ),
    )
    await flush()
    // The logout cleared the cache; the late authoritative pair must not
    // resurrect anything and must not throw.
    expect(queryClient.getQueryData(TASKS_KEY)).toBeUndefined()
  })

  it('fetches nothing for known prompts, heartbeats or unrelated frames', async () => {
    let calls = 0
    const countingFetch: typeof fetch = async () => {
      calls += 1
      return new Response(
        JSON.stringify(
          detailBody('t-abc', 'needs_input', {
            id: 1,
            task_id: 't-abc',
            kind: 'needs_input',
            status: 'open',
            prompt_text: 'Choose the target branch',
            revision: 5,
          }),
        ),
        { status: 200 },
      )
    }
    setAttentionRecoveryHooks({ fetchImpl: countingFetch, sleep: instantSleep })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '5' })
    await vi.waitFor(() => expect(calls).toBe(1))
    await vi.waitFor(() => expect(getTaskAttention('t-abc')).toBeDefined())

    // Heartbeats, unrelated frames and refresh commits trigger no details.
    ingestStreamEvent(event('6', 'node.heartbeat', { node_id: 'qa-node', healthy: true, ts: new Date().toISOString() }))
    ingestStreamEvent({ id: '7', event: 'run.updated', data: '{"x":1}' })
    commitSnapshot({ tasks: [task({ state: 'needs_input', revision: 5 })], streamCursor: '8' })
    await flush()
    expect(calls).toBe(1)
  })
})
