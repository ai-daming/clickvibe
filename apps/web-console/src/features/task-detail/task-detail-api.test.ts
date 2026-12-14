import { QueryClient } from '@tanstack/react-query'
import { afterEach, describe, expect, it } from 'vitest'
import { useSessionStore } from '@/session/store'
import {
  createActionIdempotencyKey,
  createTaskActorsQueryFn,
  createTaskDetailQueryFn,
  fetchApprovalPaths,
  fetchTaskActors,
  fetchTaskDetail,
  invalidateTaskQueries,
  postTaskAction,
  type TaskActorsData,
  taskActorsKey,
  taskDetailKey,
} from './task-detail-api'
import { planTaskActions, type TaskDetailData, toControlSnapshot } from './task-detail-model'

const TOKEN = 'secret-token-value'

const DETAIL: TaskDetailData = {
  id: 't-abc',
  issue_key: 'ai-daming/clickvibe#270',
  repo: 'ai-daming/clickvibe',
  issue_number: 270,
  title: 'Task detail page',
  state: 'needs_input',
  depends_on: [],
  steering: [],
  review_rounds: 1,
  base_drift_rounds: 0,
  ci_repair_rounds: 0,
  consecutive_design_trips: 0,
  created_at: '2026-02-10T08:00:00Z',
  updated_at: '2026-02-10T09:30:00Z',
  revision: 11,
  attention: {
    id: 42,
    task_id: 't-abc',
    kind: 'needs_input',
    revision: 11,
    prompt_text: 'Question?',
    status: 'open',
    external_refs: {},
    created_at: '2026-02-10T09:00:00Z',
  },
  runs: [
    {
      id: 12,
      task_id: 't-abc',
      status: 'running',
      backend: 'codex',
      model: 'gpt-5',
      session_id: 's3',
      pid: 4242,
      attempt: 2,
      target_files: [],
      changed_files: ['src/x.ts'],
      tokens_in: 900,
      tokens_out: 120,
      duration_ms: 0,
      started_at: '2026-02-10T09:20:00Z',
      role: 'reviewer',
    },
  ],
}

const ACTORS: TaskActorsData = {
  task_id: 't-abc',
  actors: [],
  mailbox: [],
}

interface CapturedRequest {
  path: string
  init: RequestInit
}

function fetchOnce(response: Response | ((call: CapturedRequest) => Response)): {
  fetchImpl: typeof fetch
  calls: CapturedRequest[]
} {
  const calls: CapturedRequest[] = []
  const fetchImpl: typeof fetch = async (input, init) => {
    const call = { path: String(input), init: init ?? {} }
    calls.push(call)
    return typeof response === 'function' ? response(call) : response
  }
  return { fetchImpl, calls }
}

const jsonResponse = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })

afterEach(() => {
  useSessionStore.setState({
    phase: 'anonymous',
    sessionId: 0,
    notice: null,
    bootError: null,
    loginBusy: false,
    resync: null,
  })
})

// ---------------------------------------------------------------------------
// Reads
// ---------------------------------------------------------------------------

describe('fetchTaskDetail', () => {
  it('normalizes the external_wait overlay and degrades a malformed one to absent', async () => {
    const WAIT = {
      phase: 'review',
      class: 'retryable',
      reason: 'review wait: transient reviewer outage',
      attempts: 2,
      first_failed_at: '2026-02-10T09:00:00Z',
      next_attempt_at: '2026-02-10T09:05:00Z',
    }
    const { fetchImpl } = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued', external_wait: WAIT }))
    await expect(fetchTaskDetail(DETAIL.id, fetchImpl)).resolves.toMatchObject({ state: 'queued', external_wait: WAIT })
    const dropped = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued', external_wait: 'review' }))
    await expect(fetchTaskDetail(DETAIL.id, dropped.fetchImpl)).resolves.toMatchObject({
      state: 'queued',
      external_wait: undefined,
    })
    // Omitted overlay: exactly the pre-#454 shape.
    const omitted = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued' }))
    await expect(fetchTaskDetail(DETAIL.id, omitted.fetchImpl)).resolves.toMatchObject({
      state: 'queued',
      external_wait: undefined,
    })
  })

  it('carries the partial_delivery record and degrades a malformed one to absent', async () => {
    const PARTIAL = {
      turn_id: 12,
      deferred: ['真实机构验收'],
      remaining: '- [ ] 真实第二家机构全链路端到端验收',
    }
    const kept = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'merged', partial_delivery: PARTIAL }))
    await expect(fetchTaskDetail(DETAIL.id, kept.fetchImpl)).resolves.toMatchObject({
      state: 'merged',
      partial_delivery: PARTIAL,
    })
    const dropped = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'merged', partial_delivery: { turn_id: '12' } }))
    await expect(fetchTaskDetail(DETAIL.id, dropped.fetchImpl)).resolves.toMatchObject({
      state: 'merged',
      partial_delivery: undefined,
    })
    // Omitted record: exactly the ordinary-delivery shape.
    const omitted = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'merged' }))
    await expect(fetchTaskDetail(DETAIL.id, omitted.fetchImpl)).resolves.toMatchObject({
      state: 'merged',
      partial_delivery: undefined,
    })
  })

  it('carries the delivery_history rounds and degrades a malformed one to absent', async () => {
    const HISTORY = [
      {
        round: 1,
        pr_number: 279,
        pr_url: 'https://github.com/ai-daming/clickvibe/pull/279',
        remaining: '- [ ] 真实第二家机构全链路端到端验收',
        deferred: ['真实机构验收'],
        merged_at: '2026-02-10T08:00:00Z',
      },
    ]
    const kept = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued', delivery_history: HISTORY }))
    await expect(fetchTaskDetail(DETAIL.id, kept.fetchImpl)).resolves.toMatchObject({
      state: 'queued',
      delivery_history: HISTORY,
    })
    const dropped = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued', delivery_history: [{ round: 0 }] }))
    await expect(fetchTaskDetail(DETAIL.id, dropped.fetchImpl)).resolves.toMatchObject({
      state: 'queued',
      delivery_history: undefined,
    })
    // Omitted history: exactly the pre-history snapshot shape.
    const omitted = fetchOnce(jsonResponse(200, { ...DETAIL, state: 'queued' }))
    await expect(fetchTaskDetail(DETAIL.id, omitted.fetchImpl)).resolves.toMatchObject({
      state: 'queued',
      delivery_history: undefined,
    })
  })

  it.each([
    {
      branch: 'work/270',
      base_branch: 'release/requested',
      effective_base_branch: 'release/v2',
      marker: 'release/[REDACTED]',
    },
    { branch: null, base_branch: { name: 'release/requested' }, effective_base_branch: 'release/v2', marker: false },
    { branch: undefined, base_branch: undefined, effective_base_branch: undefined, marker: undefined },
  ])('retains approval actions and preserves valid branch evidence for %j', async ({ marker, ...branches }) => {
    const paths = { paths: ['deploy/config.yaml'], total: 1 }
    const { fetchImpl, calls } = fetchOnce(
      jsonResponse(200, {
        ...DETAIL,
        ...branches,
        state: 'ready_to_merge',
        reviewed_sha: 'reviewed-commit',
        attention: {
          ...DETAIL.attention,
          kind: 'ready_to_merge',
          prompt_text: 'Persisted approval reason',
          external_refs: { protected_branch: marker },
          protected_paths: paths,
        },
      }),
    )
    const detail = await fetchTaskDetail(DETAIL.id, fetchImpl)

    expect(detail.branch).toBe(branches.branch ?? undefined)
    expect(detail.base_branch).toBe(typeof branches.base_branch === 'string' ? branches.base_branch : undefined)
    expect(detail.effective_base_branch).toBe(branches.effective_base_branch)
    expect(detail.attention?.external_refs).toEqual(marker ? { protected_branch: marker } : {})
    expect(detail.attention?.prompt_text).toBe('Persisted approval reason')
    expect(detail.attention?.protected_paths).toEqual(paths)
    expect(planTaskActions(toControlSnapshot(detail)).map(({ id, enabled }) => [id, enabled])).toEqual([
      ['reply', true],
      ['approve_merge', true],
      ['cancel', true],
    ])
    expect(calls).toHaveLength(1)
  })

  it('blanks self-targeting declarations while preserving approval eligibility (F6)', async () => {
    const approvalBody = (branches: Record<string, unknown>) => ({
      ...DETAIL,
      ...branches,
      state: 'ready_to_merge',
      reviewed_sha: 'reviewed-commit',
      default_base_branch: 'release/v2',
      attention: {
        ...DETAIL.attention,
        kind: 'ready_to_merge',
        prompt_text: 'Persisted approval reason',
        external_refs: { protected_branch: 'release/v2' },
      },
    })
    for (const branches of [
      { branch: 'clickvibe/issue-270', base_branch: 'clickvibe/issue-270' },
      { branch: 'work/270', base_branch: 'work/270' },
    ]) {
      const { fetchImpl } = fetchOnce(jsonResponse(200, approvalBody(branches)))
      const detail = await fetchTaskDetail(DETAIL.id, fetchImpl)
      // The false declaration renders as none; the plain default survives.
      expect(detail.base_branch).toBe('')
      expect(detail.branch).toBe(branches.branch)
      expect(detail.default_base_branch).toBe('release/v2')
      // Merge eligibility never depends on the blanked declaration.
      expect(planTaskActions(toControlSnapshot(detail)).map(({ id, enabled }) => [id, enabled])).toEqual([
        ['reply', true],
        ['approve_merge', true],
        ['cancel', true],
      ])
    }
    // A different task's branch stays a valid explicit declaration.
    const { fetchImpl } = fetchOnce(
      jsonResponse(200, approvalBody({ branch: 'work/270', base_branch: 'clickvibe/issue-271' })),
    )
    const detail = await fetchTaskDetail(DETAIL.id, fetchImpl)
    expect(detail.base_branch).toBe('clickvibe/issue-271')
  })

  it('carries the snapshot default and keeps glob evidence out of the parsed refs', async () => {
    const { fetchImpl } = fetchOnce(
      jsonResponse(200, {
        ...DETAIL,
        state: 'ready_to_merge',
        reviewed_sha: 'reviewed-commit',
        default_base_branch: 'release/v2',
        attention: {
          ...DETAIL.attention,
          kind: 'ready_to_merge',
          prompt_text: 'Persisted approval reason',
          external_refs: { protected_branch: 'release/*', pause_cause_v2: 'kept' },
        },
      }),
    )
    const detail = await fetchTaskDetail(DETAIL.id, fetchImpl)
    expect(detail.default_base_branch).toBe('release/v2')
    expect(detail.attention?.external_refs).toEqual({ pause_cause_v2: 'kept' })
  })

  it('binds review takeover to the authoritative bound target even when the default matches', async () => {
    // The display fallback must not feed the takeover guard: an unmatched
    // effective binding stays forbidden while the projected default equals
    // the reviewed base branch; a matched binding stays offered.
    const takeover = {
      id: 7,
      task_id: DETAIL.id,
      kind: 'review_takeover',
      revision: DETAIL.revision,
      prompt_text: 'Independent review requested.',
      status: 'open',
      external_refs: {},
      created_at: '2026-02-10T09:00:00Z',
      review_takeover: {
        pr_number: 354,
        candidate_sha: 'candidate',
        base_sha: 'baseline',
        base_branch: 'release/v2',
        issue_digest: 'digest',
        run_id: 9,
        reason: 'Review interrupted',
        requirements: null,
      },
    }
    const base = {
      ...DETAIL,
      state: 'needs_input',
      pr_number: 354,
      reviewed_sha: undefined,
      reviewed_base_sha: 'baseline',
      pending_effect: '',
      runs: [],
    }
    for (const [effective_base_branch, offered] of [
      ['release/other', false],
      ['release/v2', true],
      [undefined, true],
    ] as const) {
      const { fetchImpl } = fetchOnce(
        jsonResponse(200, {
          ...base,
          effective_base_branch,
          default_base_branch: 'release/v2',
          attention: takeover,
        }),
      )
      const detail = await fetchTaskDetail(DETAIL.id, fetchImpl)
      expect(detail.default_base_branch).toBe('release/v2')
      expect(planTaskActions(toControlSnapshot(detail, true)).some((action) => action.id === 'review_takeover')).toBe(
        offered,
      )
    }
  })

  it('GETs the absolute task path over the same-origin cookie transport', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, DETAIL))
    const detail = await fetchTaskDetail('t-abc', fetchImpl)
    expect(detail).toEqual(DETAIL)
    expect(calls).toHaveLength(1)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t-abc')
    const headers = new Headers(calls[0]?.init.headers)
    expect(calls[0]?.init.credentials).toBe('same-origin')
    expect(headers.get('Authorization')).toBeNull()
    expect(calls[0]?.init.method).toBe('GET')
  })

  it('URL-encodes the task id', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { ...DETAIL, id: 't/1' }))
    await fetchTaskDetail('t/1', fetchImpl)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t%2F1')
  })

  it('maps daemon errors onto bounded failures', async () => {
    const { fetchImpl } = fetchOnce(jsonResponse(500, { error: { code: 'internal_error', message: 'internal error' } }))
    await expect(fetchTaskDetail('t-abc', fetchImpl)).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
    })
  })

  it('rejects malformed snapshots instead of leaking raw bodies', async () => {
    const { fetchImpl } = fetchOnce(jsonResponse(200, { id: 't-abc' }))
    await expect(fetchTaskDetail('t-abc', fetchImpl)).rejects.toMatchObject({ kind: 'malformed', status: 200 })
  })

  it('accepts runs without unused private fields (session_id, pid)', async () => {
    const lean = {
      ...DETAIL,
      runs: [
        {
          id: 7,
          task_id: 't-abc',
          status: 'done',
          backend: 'codex',
          target_files: [],
          changed_files: ['a.ts'],
          started_at: '2026-02-10T08:00:00Z',
        },
      ],
    }
    const { fetchImpl } = fetchOnce(jsonResponse(200, lean))
    await expect(fetchTaskDetail('t-abc', fetchImpl)).resolves.toMatchObject({ runs: [{ id: 7 }] })
  })

  it('accepts a null attention and legacy actor-turn runs', async () => {
    const legacy: TaskDetailData = { ...DETAIL, attention: null }
    const { fetchImpl } = fetchOnce(jsonResponse(200, legacy))
    await expect(fetchTaskDetail('t-abc', fetchImpl)).resolves.toMatchObject({ attention: null })
  })
})

describe('fetchTaskActors', () => {
  it('GETs the actors endpoint and validates the envelope', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, ACTORS))
    const data = await fetchTaskActors('t-abc', fetchImpl)
    expect(data).toEqual(ACTORS)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t-abc/actors')
  })

  it('rejects malformed envelopes', async () => {
    const { fetchImpl } = fetchOnce(jsonResponse(200, { actors: 'nope' }))
    await expect(fetchTaskActors('t-abc', fetchImpl)).rejects.toMatchObject({ kind: 'malformed' })
  })
})

describe('fetchApprovalPaths', () => {
  it('GETs the authenticated encoded task path with the attention revision and keeps path strings byte-exact', async () => {
    // Leading/trailing/duplicate redacted strings must survive verbatim.
    const paths = ['  /repo/lead trailing  ', '/repo/with  spaces.ts', '/repo/with  spaces.ts']
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { paths, total: paths.length }))
    const data = await fetchApprovalPaths('t/1', 7, fetchImpl)
    expect(data).toEqual({ paths, total: paths.length })
    expect(calls).toHaveLength(1)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t%2F1/approval-paths/7')
    expect(calls[0]?.init.method).toBe('GET')
    expect(calls[0]?.init.credentials).toBe('same-origin')
    const headers = new Headers(calls[0]?.init.headers)
    expect(headers.get('Authorization')).toBeNull()
    expect(headers.get('Idempotency-Key')).toBeNull()
  })

  it('redacts secrets from a server failure and stays a single attempt', async () => {
    const leak = `paths unavailable for cookie=${TOKEN} via https://user:pass@host/x`
    const { fetchImpl, calls } = fetchOnce(jsonResponse(500, { error: { code: 'internal_error', message: leak } }))
    await expect(fetchApprovalPaths('t-abc', 7, fetchImpl)).rejects.toMatchObject({
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: 'paths unavailable for cookie=*** via https://***@host/x',
    })
    expect(calls).toHaveLength(1)
  })

  it('surfaces a missing or expired cookie without retrying', async () => {
    const message = 'missing or invalid web session'
    const { fetchImpl, calls } = fetchOnce(jsonResponse(401, { error: { code: 'unauthorized', message } }))
    await expect(fetchApprovalPaths('t-abc', 7, fetchImpl)).rejects.toMatchObject({
      kind: 'unauthorized',
      code: 'unauthorized',
      message,
    })
    expect(calls).toHaveLength(1)
  })

  it('rejects a partial response from the unpaged endpoint', async () => {
    const { fetchImpl } = fetchOnce(jsonResponse(200, { paths: ['deploy/first.yaml'], total: 2 }))
    await expect(fetchApprovalPaths('t-abc', 7, fetchImpl)).rejects.toMatchObject({
      kind: 'malformed',
      status: 200,
    })
  })
})

// ---------------------------------------------------------------------------
// Writes: single attempt, idempotency key, redacted bounded failures
// ---------------------------------------------------------------------------

describe('postTaskAction', () => {
  it('keeps an unreadable success ambiguous and redacts the cause without replaying', async () => {
    const body = new ReadableStream({
      start(controller) {
        controller.error(new Error(`response interrupted for Bearer ${TOKEN}`))
      },
    })
    const { fetchImpl, calls } = fetchOnce(new Response(body, { status: 200 }))
    const failure = await postTaskAction({
      taskId: 't-abc',
      endpoint: 'cancel',
      body: '{}',
      idempotencyKey: 'key-1',
      fetchImpl,
    }).catch((error: unknown) => error)
    expect(failure).toMatchObject({ kind: 'malformed', status: 200, message: 'response interrupted for Bearer ***' })
    expect(calls).toHaveLength(1)
  })

  it('POSTs reply to the direct endpoint with the Idempotency-Key header and exact body', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: DETAIL }))
    const task = await postTaskAction({
      taskId: 't-abc',
      endpoint: 'reply',
      body: JSON.stringify({ text: 'hi', attention_id: 42, revision: 11 }),
      idempotencyKey: 'key-1',
      fetchImpl,
    })
    expect(task.id).toBe('t-abc')
    expect(calls).toHaveLength(1)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t-abc/reply')
    const headers = new Headers(calls[0]?.init.headers)
    expect(headers.get('Idempotency-Key')).toBe('key-1')
    expect(headers.get('Content-Type')).toBe('application/json')
    // Cookie transport: same-origin credentials, never a Bearer header.
    expect(calls[0]?.init.credentials).toBe('same-origin')
    expect(headers.get('Authorization')).toBeNull()
    expect(calls[0]?.init.body).toBe(JSON.stringify({ text: 'hi', attention_id: 42, revision: 11 }))
  })

  it.each([
    ['approve_merge', '/api/v1/tasks/t-abc/actions/approve_merge'],
    ['resume', '/api/v1/tasks/t-abc/actions/resume'],
    ['resolve_unmerged', '/api/v1/tasks/t-abc/actions/resolve_unmerged'],
    ['cancel', '/api/v1/tasks/t-abc/actions/cancel'],
    ['continue', '/api/v1/tasks/t-abc/actions/continue'],
  ])('routes %s through /actions/', async (endpoint, path) => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: DETAIL }))
    await postTaskAction({ taskId: 't-abc', endpoint, body: '{}', idempotencyKey: 'k', fetchImpl })
    expect(calls[0]?.path).toBe(path)
  })

  it('POSTs the continue action once with the idempotency header and an empty JSON body', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: { ...DETAIL, state: 'queued' } }))
    const task = await postTaskAction({
      taskId: 't-abc',
      endpoint: 'continue',
      body: '{}',
      idempotencyKey: 'continue-key',
      fetchImpl,
    })
    expect(task.id).toBe('t-abc')
    expect(calls).toHaveLength(1)
    expect(calls[0]?.path).toBe('/api/v1/tasks/t-abc/actions/continue')
    expect(calls[0]?.init.method).toBe('POST')
    const headers = new Headers(calls[0]?.init.headers)
    expect(headers.get('Idempotency-Key')).toBe('continue-key')
    expect(headers.get('Content-Type')).toBe('application/json')
    expect(calls[0]?.init.body).toBe('{}')
    // Cookie transport: same-origin credentials, never a Bearer header.
    expect(calls[0]?.init.credentials).toBe('same-origin')
    expect(headers.get('Authorization')).toBeNull()
  })

  it('surfaces the typed 409 continue_unavailable refusal verbatim after a single attempt', async () => {
    const message = 'Only a merged partial delivery can start another round; this task is queued.'
    const { fetchImpl, calls } = fetchOnce(jsonResponse(409, { error: { code: 'continue_unavailable', message } }))
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'continue', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({ kind: 'server', status: 409, code: 'continue_unavailable', message })
    expect(calls).toHaveLength(1)
  })

  it('steer stays on the direct endpoint', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: DETAIL }))
    await postTaskAction({
      taskId: 't-abc',
      endpoint: 'steer',
      body: '{}',
      idempotencyKey: 'k',
      fetchImpl,
    })
    expect(calls[0]?.path).toBe('/api/v1/tasks/t-abc/steer')
  })

  it('rejects unknown endpoints before touching the network', async () => {
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: DETAIL }))
    await expect(
      postTaskAction({
        taskId: 't-abc',
        endpoint: 'approve',
        body: '{}',
        idempotencyKey: 'k',
        fetchImpl,
      }),
    ).rejects.toMatchObject({ kind: 'malformed', status: 400 })
    expect(calls).toHaveLength(0)
  })

  it('surfaces a 409 as a definitive bounded conflict and NEVER retries (one attempt)', async () => {
    const { fetchImpl, calls } = fetchOnce(
      jsonResponse(409, { error: { code: 'conflict', message: 'state or configuration changed' } }),
    )
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'cancel', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({
      kind: 'server',
      status: 409,
      code: 'conflict',
      message: 'state or configuration changed',
    })
    expect(calls).toHaveLength(1)
  })

  it('surfaces a 500 without retrying — exactly one attempt', async () => {
    const { fetchImpl, calls } = fetchOnce(
      jsonResponse(500, { error: { code: 'internal_error', message: 'internal error' } }),
    )
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'resume', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({ kind: 'server', status: 500 })
    expect(calls).toHaveLength(1)
  })

  it('redacts secrets from error messages before they leave the module', async () => {
    const leak = `boom Bearer ${TOKEN} and https://user:pass@host/x`
    const { fetchImpl } = fetchOnce(jsonResponse(500, { error: { code: 'internal_error', message: leak } }))
    const failure = (await postTaskAction({
      taskId: 't-abc',
      endpoint: 'cancel',
      body: '{}',
      idempotencyKey: 'k',
      fetchImpl,
    }).catch((error: unknown) => error)) as { kind: string; message: string }
    expect(failure.kind).toBe('server')
    expect(failure.message).not.toContain(TOKEN)
    expect(failure.message).not.toContain('user:pass@host')
  })

  it('redacts credentials from network failure causes', async () => {
    const fetchImpl: typeof fetch = async () => {
      throw new TypeError(`Failed to fetch with Bearer ${TOKEN}`)
    }
    const failure = (await postTaskAction({
      taskId: 't-abc',
      endpoint: 'cancel',
      body: '{}',
      idempotencyKey: 'k',
      fetchImpl,
    }).catch((error: unknown) => error)) as { kind: string; cause: string }
    expect(failure.kind).toBe('network')
    expect(failure.cause).not.toContain(TOKEN)
    expect(failure.cause).toContain('***')
  })

  it('treats an unreadable 2xx body as ambiguous malformed, not success', async () => {
    const { fetchImpl } = fetchOnce(new Response('<html>', { status: 200 }))
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'cancel', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({ kind: 'malformed', status: 200 })
  })

  it('maps a null JSON envelope onto malformed instead of crashing', async () => {
    const { fetchImpl } = fetchOnce(
      new Response('null', { status: 200, headers: { 'Content-Type': 'application/json' } }),
    )
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'cancel', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({ kind: 'malformed', status: 200 })
  })

  it('maps an array JSON envelope onto malformed', async () => {
    const { fetchImpl } = fetchOnce(new Response('[]', { status: 200 }))
    await expect(
      postTaskAction({ taskId: 't-abc', endpoint: 'cancel', body: '{}', idempotencyKey: 'k', fetchImpl }),
    ).rejects.toMatchObject({ kind: 'malformed', status: 200 })
  })

  it('does not resend after an abort (caller owns cancellation)', async () => {
    const controller = new AbortController()
    controller.abort()
    const { fetchImpl, calls } = fetchOnce(jsonResponse(200, { task: DETAIL }))
    await expect(
      postTaskAction({
        taskId: 't-abc',
        endpoint: 'cancel',
        body: '{}',
        idempotencyKey: 'k',
        fetchImpl,
        signal: controller.signal,
      }),
    ).rejects.toBeDefined()
    expect(calls).toHaveLength(0)
  })
})

// ---------------------------------------------------------------------------
// Query keys + session-guarded query functions
// ---------------------------------------------------------------------------

describe('query keys', () => {
  it('scopes keys per task and invalidates both queries', () => {
    expect(taskDetailKey('t-1')).toEqual(['tasks', 't-1', 'detail'])
    expect(taskActorsKey('t-1')).toEqual(['tasks', 't-1', 'actors'])
    const cache = new QueryClient()
    cache.setQueryData(taskDetailKey('t-1'), DETAIL)
    cache.setQueryData(taskActorsKey('t-1'), ACTORS)
    invalidateTaskQueries(cache, 't-1')
    expect(cache.getQueryState(taskDetailKey('t-1'))?.isInvalidated).toBe(true)
    expect(cache.getQueryState(taskActorsKey('t-1'))?.isInvalidated).toBe(true)
    expect(cache.getQueryState(taskDetailKey('t-2'))).toBeUndefined()
  })
})

describe('session-guarded query functions', () => {
  it('expire the session on a surviving 401', async () => {
    useSessionStore.setState({ phase: 'ready', sessionId: 3 })
    const queryFn = createTaskDetailQueryFn(3, 't-abc', fetchOnce(jsonResponse(401, {})).fetchImpl)
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toBeTruthy()
    expect(useSessionStore.getState().phase).toBe('anonymous')
  })

  it('keep the session on non-401 failures', async () => {
    useSessionStore.setState({ phase: 'ready', sessionId: 3 })
    const queryFn = createTaskActorsQueryFn(
      3,
      't-abc',
      fetchOnce(jsonResponse(500, { error: { code: 'internal_error', message: 'internal error' } })).fetchImpl,
    )
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toBeTruthy()
    expect(useSessionStore.getState().phase).toBe('ready')
  })

  it('never expire a superseded session (captured sessionId guard)', async () => {
    useSessionStore.setState({ phase: 'ready', sessionId: 4 })
    const queryFn = createTaskDetailQueryFn(3, 't-abc', fetchOnce(jsonResponse(401, {})).fetchImpl)
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toBeTruthy()
    expect(useSessionStore.getState().phase).toBe('ready')
    expect(useSessionStore.getState().sessionId).toBe(4)
  })

  it('never expire when the session phase is not ready', async () => {
    useSessionStore.setState({ phase: 'anonymous', sessionId: 5 })
    const queryFn = createTaskActorsQueryFn(5, 't-abc', fetchOnce(jsonResponse(401, {})).fetchImpl)
    await expect(queryFn({ signal: new AbortController().signal })).rejects.toBeTruthy()
    expect(useSessionStore.getState().phase).toBe('anonymous')
    expect(useSessionStore.getState().sessionId).toBe(5)
  })

  it('do not fire expiry from an aborted request', async () => {
    useSessionStore.setState({ phase: 'ready', sessionId: 3 })
    const controller = new AbortController()
    controller.abort()
    const queryFn = createTaskDetailQueryFn(3, 't-abc', fetchOnce(jsonResponse(401, {})).fetchImpl)
    await expect(queryFn({ signal: controller.signal })).rejects.toBeTruthy()
    expect(useSessionStore.getState().phase).toBe('ready')
    expect(useSessionStore.getState().sessionId).toBe(3)
  })

  it('return the validated snapshot on success', async () => {
    useSessionStore.setState({ phase: 'ready', sessionId: 3 })
    const queryFn = createTaskDetailQueryFn(3, 't-abc', fetchOnce(jsonResponse(200, DETAIL)).fetchImpl)
    await expect(queryFn({ signal: new AbortController().signal })).resolves.toMatchObject({ id: 't-abc' })
    expect(useSessionStore.getState().phase).toBe('ready')
  })
})

describe('createActionIdempotencyKey', () => {
  const originalCrypto = globalThis.crypto

  afterEach(() => {
    Object.defineProperty(globalThis, 'crypto', { value: originalCrypto, configurable: true })
  })

  it('falls back to a secure v4 UUID via crypto.getRandomValues when randomUUID is unavailable (HTTP)', () => {
    const withoutRandomUUID = {
      getRandomValues(array: Uint8Array): Uint8Array {
        // Deterministic bytes still exercise version/variant masking.
        array.fill(0)
        return array
      },
    }
    Object.defineProperty(globalThis, 'crypto', { value: withoutRandomUUID, configurable: true })
    const key = createActionIdempotencyKey()
    expect(key).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/)
  })

  it('produces distinct keys on repeated calls', () => {
    expect(createActionIdempotencyKey()).not.toBe(createActionIdempotencyKey())
  })
})

it.each([
  [409, 'review_stale'],
  [403, 'review_forbidden'],
])('surfaces a bounded review takeover HTTP %i rejection after a single cookie write', async (status, code) => {
  const { fetchImpl, calls } = fetchOnce(
    new Response(
      JSON.stringify({ error: { code, message: 'Review rejected\nAuthorization: Bearer secret-token-value' } }),
      { status },
    ),
  )
  await expect(
    postTaskAction({
      taskId: 't/1',
      endpoint: 'review_takeover',
      body: '{}',
      idempotencyKey: 'takeover-key',
      fetchImpl,
    }),
  ).rejects.toEqual(
    expect.objectContaining({
      kind: 'server',
      status,
      code,
      message: 'Review rejected Authorization: Bearer ***',
    }),
  )
  expect(calls).toHaveLength(1)
  expect(calls[0]?.path).toBe('/api/v1/tasks/t%2F1/actions/review_takeover')
  expect(calls[0]?.init.credentials).toBe('same-origin')
  expect(new Headers(calls[0]?.init.headers).get('Idempotency-Key')).toBe('takeover-key')
  expect(new Headers(calls[0]?.init.headers).has('Authorization')).toBe(false)
})
