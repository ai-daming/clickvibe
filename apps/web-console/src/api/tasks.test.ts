import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  compareCursors,
  fetchTaskDetail,
  fetchTasks,
  isCursorString,
  maxCursor,
  parseTaskDetail,
  parseTaskRecord,
  parseTasksSnapshot,
  taskDetailPath,
} from './tasks'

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

const ATTENTION = {
  id: 3,
  task_id: TASK.id,
  kind: 'needs_input',
  status: 'open',
  prompt_text: 'Choose the target branch',
  revision: 12,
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

  it('keeps a valid bound branch without promoting invalid or omitted declarations', () => {
    const tasks = [null, ['release/v1'], ' ', 'release//v1', 'refs/heads/release', 'bad..name', undefined, ''].map(
      (base_branch) => ({ ...TASK, base_branch, effective_base_branch: 'release/v2' }),
    )
    const snapshot = parseTasksSnapshot({ tasks, stream_cursor: '12' })
    expect(snapshot.tasks.map((task) => task.effective_base_branch)).toEqual(tasks.map(() => 'release/v2'))
    expect(snapshot.tasks.map((task) => task.base_branch)).toEqual([
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      '',
    ])
    expect(snapshot.tasks.every((task) => task.id === TASK.id && task.state === TASK.state)).toBe(true)
  })

  it('blanks a self-targeting declaration and keeps a different-task declaration (F6)', () => {
    // Queued rows have no bound branch yet: the deterministic
    // clickvibe/issue-<n> name must still defeat the declaration, and the
    // projected default stays readable for the plain display.
    const queued = {
      ...TASK,
      state: 'queued',
      branch: '',
      base_branch: 'clickvibe/issue-269',
      default_base_branch: 'release/v2',
      effective_base_branch: undefined,
    }
    const tasks = [
      { ...TASK, branch: 'work/269', base_branch: 'work/269' },
      queued,
      { ...TASK, branch: 'work/269', base_branch: 'clickvibe/issue-271' },
      { ...TASK, branch: 'work/269', base_branch: 'release/requested' },
    ].map((task) => parseTaskRecord(task))
    expect(tasks.map((task) => task?.base_branch)).toEqual(['', '', 'clickvibe/issue-271', 'release/requested'])
    expect(parseTaskRecord(queued)).toMatchObject({
      branch: '',
      base_branch: '',
      default_base_branch: 'release/v2',
      effective_base_branch: undefined,
    })
    const snapshot = parseTasksSnapshot({ tasks: [queued], stream_cursor: '12' })
    expect(snapshot.tasks[0]).toMatchObject({ base_branch: '', default_base_branch: 'release/v2' })
  })

  it('carries a valid snapshot default and degrades safely on invalid or empty projections', () => {
    const tasks = ['release/v2', 'main', '', 'release/*', 'refs/heads/release', 42, null, undefined].map(
      (default_base_branch) => ({ ...TASK, default_base_branch, base_branch: '', effective_base_branch: undefined }),
    )
    const snapshot = parseTasksSnapshot({ tasks, stream_cursor: '12' })
    expect(snapshot.tasks.map((task) => task.default_base_branch)).toEqual([
      'release/v2',
      'main',
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
      undefined,
    ])
    // An authoritative empty default never invents a target.
    expect(snapshot.tasks[2]).toMatchObject({ id: TASK.id, effective_base_branch: undefined })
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

describe('external_wait overlay (issue #454 client compatibility)', () => {
  const WAIT = {
    phase: 'review',
    class: 'retryable',
    reason: 'review wait: transient reviewer outage',
    attempts: 2,
    first_failed_at: '2026-02-10T09:00:00Z',
    next_attempt_at: '2026-02-10T09:05:00Z',
  }

  it('parses a queued task that carries the overlay from a snapshot or task.updated SSE frame', () => {
    // The list snapshot and the task.updated SSE payload share parseTaskRecord:
    // one validated record covers both transports.
    const queued = { ...TASK, state: 'queued', branch: '', external_wait: WAIT }
    expect(parseTaskRecord(queued)).toMatchObject({ state: 'queued', external_wait: WAIT })
    expect(parseTasksSnapshot({ tasks: [queued], stream_cursor: '12' }).tasks[0]).toMatchObject({
      external_wait: WAIT,
    })
  })

  it('keeps the omitted-overlay shape exactly as today', () => {
    for (const external_wait of [undefined, null]) {
      expect(parseTaskRecord({ ...TASK, state: 'queued', external_wait })?.external_wait).toBeUndefined()
    }
    expect(parseTaskRecord({ ...TASK })?.external_wait).toBeUndefined()
  })

  it('drops a malformed overlay without rejecting the task', () => {
    const malformed = ['review', 42, [], { ...WAIT, attempts: '2' }, { ...WAIT, phase: '' }, { phase: 'review' }]
    for (const external_wait of malformed) {
      const task = parseTaskRecord({ ...TASK, state: 'queued', external_wait })
      expect(task).toBeDefined()
      expect(task?.external_wait).toBeUndefined()
      expect(task?.state).toBe('queued')
    }
  })
})

describe('partial_delivery record (issue #478 client compatibility)', () => {
  const PARTIAL = {
    turn_id: 12,
    deferred: ['真实机构验收'],
    remaining: '- [ ] 真实第二家机构全链路端到端验收\n- [ ] 礼玥实际环境核心流程回归',
  }

  it('parses a merged task that carries the record from a snapshot or task.updated SSE frame', () => {
    // The list snapshot and the task.updated SSE payload share parseTaskRecord:
    // one validated record covers both transports.
    const merged = { ...TASK, state: 'merged', partial_delivery: PARTIAL }
    expect(parseTaskRecord(merged)).toMatchObject({ state: 'merged', partial_delivery: PARTIAL })
    expect(parseTasksSnapshot({ tasks: [merged], stream_cursor: '12' }).tasks[0]).toMatchObject({
      partial_delivery: PARTIAL,
    })
  })

  it('keeps the record on a non-merged task (decision recorded, delivery not yet made)', () => {
    expect(parseTaskRecord({ ...TASK, state: 'ready_to_merge', partial_delivery: { turn_id: 4 } })).toMatchObject({
      state: 'ready_to_merge',
      partial_delivery: { turn_id: 4 },
    })
  })

  it('keeps the omitted-record shape exactly as today', () => {
    for (const partial_delivery of [undefined, null]) {
      expect(parseTaskRecord({ ...TASK, partial_delivery })?.partial_delivery).toBeUndefined()
    }
    expect(parseTaskRecord({ ...TASK })?.partial_delivery).toBeUndefined()
  })

  it('drops a malformed record without rejecting the task', () => {
    const malformed = [
      12,
      'partial',
      [],
      { turn_id: '12' },
      { turn_id: 0 },
      { turn_id: 1.5 },
      { turn_id: 12, deferred: '真实机构验收' },
      { turn_id: 12, deferred: [42] },
      { turn_id: 12, deferred: [''] },
      { turn_id: 12, remaining: 42 },
    ]
    for (const partial_delivery of malformed) {
      const task = parseTaskRecord({ ...TASK, state: 'merged', partial_delivery })
      expect(task).toBeDefined()
      expect(task?.partial_delivery).toBeUndefined()
      expect(task?.state).toBe('merged')
    }
  })

  it('keeps an empty deferred list and hides an empty remaining string', () => {
    expect(
      parseTaskRecord({ ...TASK, state: 'merged', partial_delivery: { turn_id: 3, deferred: [], remaining: '' } }),
    ).toMatchObject({ partial_delivery: { turn_id: 3, deferred: [], remaining: undefined } })
  })
})

describe('fetchTasks', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('GETs /api/v1/tasks over the same-origin cookie transport and parses the body', async () => {
    let seenPath = ''
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (input, init) => {
      seenPath = String(input)
      capturedInit = init
      return new Response(JSON.stringify({ tasks: [TASK], stream_cursor: '3' }), { status: 200 })
    }
    const snapshot = await fetchTasks(fetchImpl)
    expect(seenPath).toBe('/api/v1/tasks')
    expect(capturedInit).toMatchObject({ credentials: 'same-origin' })
    expect(new Headers(capturedInit?.headers).get('Authorization')).toBeNull()
    expect(snapshot.tasks).toHaveLength(1)
    expect(snapshot.streamCursor).toBe('3')
  })

  it('accepts a task list response that takes 12 seconds', async () => {
    vi.useFakeTimers()
    const fetchImpl: typeof fetch = () =>
      new Promise<Response>((resolve) => {
        setTimeout(() => resolve(Response.json({ tasks: [TASK], stream_cursor: '3' })), 12_000)
      })
    const result = fetchTasks(fetchImpl).catch((error: unknown) => error)

    await vi.advanceTimersByTimeAsync(12_000)
    expect(await result).toMatchObject({ streamCursor: '3' })
  })

  it.each(['headers', 'body'] as const)('reports a 30-second deadline for a stalled task list %s', async (phase) => {
    vi.useFakeTimers()
    let signal: AbortSignal | null | undefined
    const fetchImpl: typeof fetch = (_input, init) => {
      signal = init?.signal
      if (phase === 'headers') return new Promise<Response>(() => {})
      return Promise.resolve(new Response(new ReadableStream<Uint8Array>()))
    }
    const result = fetchTasks(fetchImpl).catch((error: unknown) => error)

    await vi.advanceTimersByTimeAsync(29_999)
    expect(signal?.aborted).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    expect(await result).toMatchObject({ kind: 'network', cause: 'timed out after 30s (request deadline)' })
    expect(signal?.aborted).toBe(true)
  })

  it('maps a 401 to an unauthorized failure', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }), { status: 401 })
    await expect(fetchTasks(fetchImpl)).rejects.toMatchObject({ kind: 'unauthorized' })
  })

  it('keeps the daemon error code on a 500', async () => {
    const fetchImpl: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'internal_error', message: 'boom' } }), { status: 500 })
    await expect(fetchTasks(fetchImpl)).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
    })
  })

  it('maps a network failure to a bounded network cause', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new Error('socket hang up')
    }
    await expect(fetchTasks(fetchImpl)).rejects.toMatchObject({
      kind: 'network',
      cause: 'socket hang up',
    })
  })

  it('surfaces malformed bodies through okFetch-shaped responses', async () => {
    await expect(fetchTasks(okFetch({ tasks: 'nope', stream_cursor: '1' }))).rejects.toMatchObject({
      kind: 'malformed',
    })
  })
})

describe('flattened task detail (attention recovery source)', () => {
  it('parses task fields plus the open attention and escapes the path', async () => {
    let seenPath = ''
    let capturedInit: RequestInit | undefined
    const fetchImpl: typeof fetch = async (input, init) => {
      seenPath = String(input)
      capturedInit = init
      return new Response(JSON.stringify({ ...TASK, runs: [], run_tree: [], attention: ATTENTION }), { status: 200 })
    }
    const detail = await fetchTaskDetail('t-abc', fetchImpl)
    expect(seenPath).toBe('/api/v1/tasks/t-abc')
    expect(capturedInit).toMatchObject({ credentials: 'same-origin' })
    expect(new Headers(capturedInit?.headers).get('Authorization')).toBeNull()
    expect(detail.task).toMatchObject({ id: 't-abc', state: 'needs_input', revision: 12 })
    expect(detail.attention).toMatchObject({ id: 3, status: 'open', prompt_text: 'Choose the target branch' })
    expect(taskDetailPath('t/x y')).toBe('/api/v1/tasks/t%2Fx%20y')
  })

  it('retains approval prompts and normalizes optional protected branch evidence', async () => {
    for (const protected_branch of ['release/[REDACTED]', 'release/*', '', ['release/v2'], undefined]) {
      const detail = await fetchTaskDetail(
        TASK.id,
        okFetch({
          ...TASK,
          state: 'ready_to_merge',
          branch: 'work/269',
          base_branch: null,
          effective_base_branch: 'release/v2',
          attention: {
            ...ATTENTION,
            kind: 'ready_to_merge',
            prompt_text: 'Persisted approval reason',
            external_refs: { protected_branch, prior_ref: 'saved', broken: 1 },
          },
        }),
      )
      expect(detail.task).toMatchObject({ branch: 'work/269', effective_base_branch: 'release/v2' })
      expect(detail.task.base_branch).toBeUndefined()
      expect(detail.attention?.prompt_text).toBe('Persisted approval reason')
      expect(detail.attention?.external_refs).toEqual({
        prior_ref: 'saved',
        ...(protected_branch === 'release/[REDACTED]' && { protected_branch }),
      })
    }
  })

  it('carries the snapshot default through the detail parser and degrades on malformed projections', async () => {
    expect(parseTaskDetail({ ...TASK, default_base_branch: 'main', attention: null }).task).toMatchObject({
      default_base_branch: 'main',
    })
    for (const default_base_branch of ['release/*', '', 42, null]) {
      expect(
        parseTaskDetail({ ...TASK, default_base_branch, attention: null }).task.default_base_branch,
      ).toBeUndefined()
    }
    const detail = await fetchTaskDetail(
      TASK.id,
      okFetch({ ...TASK, default_base_branch: 'release/v2', attention: { ...ATTENTION } }),
    )
    expect(detail.task.default_base_branch).toBe('release/v2')
  })

  it('blanks a self-targeting declaration on the flattened detail GET (F6)', () => {
    const detail = parseTaskDetail({
      ...TASK,
      branch: 'clickvibe/issue-269',
      base_branch: 'clickvibe/issue-269',
      default_base_branch: 'release/v2',
      attention: null,
    })
    expect(detail.task).toMatchObject({
      branch: 'clickvibe/issue-269',
      base_branch: '',
      default_base_branch: 'release/v2',
    })
  })

  it('keeps genuine producer truncation markers and drops implausibly short ones (F7)', async () => {
    const truncation = 'a'.repeat(229) + '/[REDACTED]...'
    for (const [protected_branch, kept] of [
      [truncation, truncation],
      ['release/[REDACTED]', 'release/[REDACTED]'],
      ['release/v2...', undefined],
      ['release/*', undefined],
    ] as const) {
      const detail = await fetchTaskDetail(
        TASK.id,
        okFetch({
          ...TASK,
          state: 'ready_to_merge',
          reviewed_sha: 'reviewed-commit',
          attention: {
            ...ATTENTION,
            kind: 'ready_to_merge',
            prompt_text: 'Persisted approval reason',
            external_refs: { protected_branch, pause_cause_v2: 'kept' },
          },
        }),
      )
      expect(detail.attention?.external_refs).toEqual({
        pause_cause_v2: 'kept',
        ...(kept && { protected_branch: kept }),
      })
      expect(detail.attention?.prompt_text).toBe('Persisted approval reason')
    }
  })

  it('treats an explicit null attention as none and rejects malformed payloads', () => {
    expect(parseTaskDetail({ ...TASK, attention: null })).toEqual({ task: expect.any(Object), attention: null })
    // A missing attention field is malformed, not "no attention".
    for (const body of [{}, { id: 't-abc' }, { ...TASK }]) {
      expect(thrown(() => parseTaskDetail(body))).toMatchObject({ kind: 'malformed' })
    }
  })

  it('rejects non-open, mismatched or future-revision attention payloads', () => {
    for (const attention of [
      { ...ATTENTION, status: 'resolved' },
      { ...ATTENTION, task_id: 't-other' },
      { ...ATTENTION, revision: 13 },
      'open',
    ]) {
      expect(thrown(() => parseTaskDetail({ ...TASK, attention }))).toMatchObject({ kind: 'malformed' })
    }
    // Same-revision open attention is the valid authoritative pair.
    expect(parseTaskDetail({ ...TASK, attention: ATTENTION }).attention).toMatchObject({ status: 'open' })
  })

  it('maps detail failures through the shared failure pipeline', async () => {
    const unauthorized: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }), { status: 401 })
    await expect(fetchTaskDetail('t-abc', unauthorized)).rejects.toMatchObject({ kind: 'unauthorized' })
    const missing: typeof fetch = async () =>
      new Response(JSON.stringify({ error: { code: 'not_found', message: 'task not found' } }), { status: 404 })
    await expect(fetchTaskDetail('t-abc', missing)).rejects.toMatchObject({
      kind: 'server',
      status: 404,
      code: 'not_found',
    })
    const unavailable: typeof fetch = async () =>
      Response.json(
        { error: { code: 'server_error', message: 'Backend offline\nAuthorization: Bearer fixture-secret' } },
        {
          status: 503,
        },
      )
    await expect(fetchTaskDetail('t-abc', unavailable)).rejects.toMatchObject({
      kind: 'server',
      status: 503,
      message: 'Backend offline Authorization: Bearer ***',
    })
  })

  it('rejects a valid detail returned for a different task', async () => {
    const fetchImpl: typeof fetch = async () => Response.json({ ...TASK, attention: null })
    await expect(fetchTaskDetail('t-other', fetchImpl)).rejects.toMatchObject({ kind: 'malformed' })
  })
})
