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
  useCockpitStore,
} from '@/features/cockpit/event-cache'
import { createTasksQueryFn } from '@/features/cockpit/use-tasks'
import { useSessionStore } from '@/session/store'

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
    // Post-resync the cache era is suspended: events buffer only.
    ingestStreamEvent(event('8', 'task.updated', task({ revision: 2, state: 'running' })))
    expect(cachedTasks()[0]).toMatchObject({ state: 'needs_input' })

    commitSnapshot({ tasks: [task({ revision: 2, state: 'running' })], streamCursor: '9' })
    expect(cachedTasks()[0]).toMatchObject({ revision: 2, state: 'running' })
    expect(useCockpitStore.getState().tasksResyncPending).toBe(false)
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
