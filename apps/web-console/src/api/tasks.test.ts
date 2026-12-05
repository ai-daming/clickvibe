import { describe, expect, it } from 'vitest'
import { compareCursors, fetchTasks, isCursorString, maxCursor, parseTasksSnapshot } from './tasks'

const TASK = {
  id: 't-abc',
  issue_key: 'ai-daming/clickvibe#269',
  repo: 'ai-daming/clickvibe',
  issue_number: 269,
  title: 'Task cockpit',
  state: 'needs_input',
  depends_on: [],
  steering: [],
  review_rounds: 1,
  ci_repair_rounds: 0,
  revision: 12,
  created_at: '2026-02-10T10:00:00Z',
  updated_at: '2026-02-10T11:30:00Z',
}

function okFetch(body: unknown): typeof fetch {
  return async () => new Response(JSON.stringify(body), { status: 200 })
}

function thrown(fn: () => unknown): unknown {
  try {
    fn()
  } catch (cause: unknown) {
    return cause
  }
  return undefined
}

describe('cursor helpers', () => {
  it('compares int64 cursors exactly as strings', () => {
    expect(isCursorString('0')).toBe(true)
    expect(isCursorString('9223372036854775807')).toBe(true)
    expect(isCursorString('9223372036854775808')).toBe(false)
    expect(isCursorString('-1')).toBe(false)
    expect(isCursorString('1e3')).toBe(false)
    expect(isCursorString('')).toBe(false)
    expect(isCursorString(12)).toBe(false)
    // String ordering alone would say '10' < '9'; padded comparison is exact.
    expect(compareCursors('9', '10')).toBe(-1)
    expect(compareCursors('10', '10')).toBe(0)
    expect(maxCursor('9', '10')).toBe('10')
    expect(maxCursor('10', '9')).toBe('10')
  })
})

describe('parseTasksSnapshot', () => {
  it('normalizes the snapshot and fills omitted optional fields', () => {
    const snapshot = parseTasksSnapshot({ tasks: [TASK], stream_cursor: '12' })
    expect(snapshot.streamCursor).toBe('12')
    expect(snapshot.tasks).toHaveLength(1)
    expect(snapshot.tasks[0]).toMatchObject({ id: 't-abc', revision: 12, branch: '', pr_url: '' })
  })

  it('normalizes a null tasks array (Go nil slice) to an empty list', () => {
    const snapshot = parseTasksSnapshot({ tasks: null, stream_cursor: '0' })
    expect(snapshot.tasks).toEqual([])
    expect(snapshot.streamCursor).toBe('0')
  })

  it('rejects a missing or non-string int64 cursor', () => {
    for (const body of [{ tasks: [] }, { tasks: [], stream_cursor: 'abc' }, { tasks: [], stream_cursor: 12 }]) {
      expect(thrown(() => parseTasksSnapshot(body))).toMatchObject({ kind: 'malformed' })
    }
  })

  it('rejects non-array tasks and task entries missing required fields', () => {
    expect(thrown(() => parseTasksSnapshot({ tasks: {}, stream_cursor: '1' }))).toMatchObject({
      kind: 'malformed',
    })
    expect(thrown(() => parseTasksSnapshot({ tasks: [{ id: 't' }], stream_cursor: '1' }))).toMatchObject({
      kind: 'malformed',
    })
  })
})

describe('fetchTasks', () => {
  it('sends the bearer token to GET /api/v1/tasks and parses the body', async () => {
    let seenPath = ''
    let seenAuth = ''
    const fetchImpl: typeof fetch = async (input, init) => {
      seenPath = String(input)
      seenAuth = new Headers(init?.headers).get('Authorization') ?? ''
      return new Response(JSON.stringify({ tasks: [TASK], stream_cursor: '3' }), { status: 200 })
    }
    const snapshot = await fetchTasks('tok', fetchImpl)
    expect(seenPath).toBe('/api/v1/tasks')
    expect(seenAuth).toBe('Bearer tok')
    expect(snapshot.tasks).toHaveLength(1)
    expect(snapshot.streamCursor).toBe('3')
  })

  it('maps a 401 to an unauthorized failure', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }), { status: 401 })
    await expect(fetchTasks('tok', fetchImpl)).rejects.toMatchObject({ kind: 'unauthorized' })
  })

  it('keeps the daemon error code on a 500', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'internal_error', message: 'boom' } }), { status: 500 })
    await expect(fetchTasks('tok', fetchImpl)).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
    })
  })

  it('maps a network failure to a bounded network cause', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new Error('socket hang up')
    }
    await expect(fetchTasks('tok', fetchImpl)).rejects.toMatchObject({
      kind: 'network',
      cause: 'socket hang up',
    })
  })

  it('surfaces malformed bodies through okFetch-shaped responses', async () => {
    await expect(fetchTasks('tok', okFetch({ tasks: 'nope', stream_cursor: '1' }))).rejects.toMatchObject({
      kind: 'malformed',
    })
  })
})
