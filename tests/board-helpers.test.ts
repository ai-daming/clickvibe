import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { DaemonSnapshot, DaemonTask } from '../src/client/daemon-client.ts'
import {
  applyWaveEvent,
  classifyLane,
  collectAttention,
  collectingIntakes,
  countAttention,
  dedupeTasks,
  groupByLane,
  latestActivity,
  MAX_ACTIVITY_PER_TASK,
  pruneWaveActivity,
  pruneWaveActivityForNode,
  taskDuration,
  type WaveStoreState,
} from '../src/client/board.ts'
import { apiDaemonTaskAction, apiDaemonTaskGet, apiDaemonTaskReply } from '../src/client/daemon-client.ts'

function task(partial: Partial<DaemonTask> & { global_task_id: string }): DaemonTask {
  return { node_id: 'n1', local_id: 't', repo: 'o/r', status: 'queued', ...partial }
}

function snapshot(nodes: Partial<DaemonSnapshot['nodes'][number]>[]): DaemonSnapshot {
  return {
    nodes: nodes.map((n) => ({ node_id: 'n', ok: true, ...n })) as DaemonSnapshot['nodes'],
    stream_cursors: {},
    generated_at: '',
  }
}

describe('lane classification (#194 four lanes)', () => {
  it('maps documented statuses to the four explicit lanes + terminal', () => {
    assert.equal(classifyLane('awaiting_reply'), 'attention')
    assert.equal(classifyLane('blocked'), 'attention')
    assert.equal(classifyLane('ready_to_merge'), 'attention')
    assert.equal(classifyLane('reconcile'), 'attention')
    assert.equal(classifyLane('unknown'), 'attention')
    assert.equal(classifyLane('running'), 'running')
    // spec/review in progress count as Running.
    assert.equal(classifyLane('spec'), 'running')
    assert.equal(classifyLane('review'), 'running')
    assert.equal(classifyLane('queued'), 'queued')
    assert.equal(classifyLane('waiting_dependency'), 'queued')
    assert.equal(classifyLane('merged'), 'merged')
    // No 'completed' alias: merged only after GitHub-side verified merge.
    assert.equal(classifyLane('completed'), 'terminal')
    // Terminal / future unknown never count as merged or running.
    assert.equal(classifyLane('failed'), 'terminal')
    assert.equal(classifyLane('cancelled'), 'terminal')
    assert.equal(classifyLane('some_future_status'), 'terminal')
    // Prototype names must not resolve through the record.
    assert.equal(classifyLane('toString'), 'terminal')
    assert.equal(classifyLane('constructor'), 'terminal')
  })

  it('groups tasks per lane', () => {
    const board = groupByLane([
      task({ global_task_id: 'n:a', status: 'running' }),
      task({ global_task_id: 'n:b', status: 'ready_to_merge' }),
      task({ global_task_id: 'n:c', status: 'waiting_dependency' }),
      task({ global_task_id: 'n:d', status: 'merged' }),
      task({ global_task_id: 'n:e', status: 'failed' }),
    ])
    assert.deepEqual(Object.fromEntries(Object.entries(board).map(([k, v]) => [k, v.map((t) => t.global_task_id)])), {
      attention: ['n:b'],
      running: ['n:a'],
      queued: ['n:c'],
      merged: ['n:d'],
      terminal: ['n:e'],
    })
  })
})

describe('attention collection and counting (single source for lane + badge)', () => {
  it('uses server attention[] and derives per-task attention without double counting', () => {
    const snap = snapshot([
      {
        node_id: 'n1',
        tasks: [
          task({ global_task_id: 'n1:t1', status: 'running' }),
          task({ global_task_id: 'n1:t2', status: 'awaiting_reply', question: { question_id: '9', question: 'Q?' } }),
        ],
        attention: [{ task: 'n1:t2', level: 'awaiting_reply', reason: 'server knows', since: '2026-02-14T08:15:00Z' }],
      },
      {
        node_id: 'n2',
        tasks: [
          task({ node_id: 'n2', global_task_id: 'n2:t2', status: 'awaiting_reply' }), // distinct node, same local id
          task({ node_id: 'n2', global_task_id: 'n2:t3', status: 'ready_to_merge' }),
        ],
      },
    ])
    const items = collectAttention(snap)
    // Dedupe by global task id; n1:t2 + n2:t2 stay distinct.
    assert.deepEqual(
      items.map((i) => `${i.globalTaskId}:${i.level}`),
      ['n1:t2:awaiting_reply', 'n2:t2:awaiting_reply', 'n2:t3:ready_to_merge'],
    )
    // Server summary reason wins over derived.
    assert.equal(items.find((i) => i.globalTaskId === 'n1:t2')?.reason, 'server knows')
    const count = countAttention(snap)
    assert.equal(count.tasks, 3)
    assert.equal(count.intakes, 0)
    assert.equal(count.total, 3)
  })

  it('ignores server attention entries for absent/expired task IDs and still counts status fallbacks', () => {
    const snap = snapshot([
      {
        node_id: 'n1',
        tasks: [task({ global_task_id: 'n1:t1', status: 'running' })],
        attention: [
          // Task not visible in the snapshot: dropped, not counted.
          { task: 'n1:expired', level: 'ready_to_merge', reason: 'stale entry', since: '2026-02-14T08:00:00Z' },
        ],
      },
    ])
    assert.deepEqual(collectAttention(snap), [])
    assert.equal(countAttention(snap).tasks, 0)
  })

  it('renders server-attention tasks in Attention even when their generic status class is elsewhere', () => {
    const snap = snapshot([
      {
        node_id: 'n1',
        tasks: [task({ global_task_id: 'n1:t1', status: 'running' })],
        attention: [{ task: 'n1:t1', level: 'blocked', reason: 'server says blocked', since: '2026-02-14T08:00:00Z' }],
      },
    ])
    const attention = collectAttention(snap)
    assert.equal(attention.length, 1)
    assert.equal(attention[0].globalTaskId, 'n1:t1')
    assert.equal(attention[0].derived, false)
    const tasks = dedupeTasks(snap)
    assert.equal(tasks.filter((t) => attention.some((a) => a.globalTaskId === t.global_task_id)).length, 1)
  })

  it('counts collecting intakes separately and never double-counts against tasks', () => {
    const snap = snapshot([
      {
        node_id: 'n1',
        tasks: [task({ global_task_id: 'n1:t1', status: 'running' })],
        intakes: [
          { id: 'i1', repo: 'o/r', status: 'collecting', created_at: '2026-02-14T08:00:00Z' },
          { id: 'i2', repo: 'o/r', status: 'promoted', created_at: '2026-02-14T08:01:00Z' },
        ],
      },
    ])
    const intakes = collectingIntakes(snap)
    assert.equal(intakes.length, 1)
    assert.equal(intakes[0].id, 'i1')
    const count = countAttention(snap)
    assert.deepEqual(
      { tasks: count.tasks, intakes: count.intakes, total: count.total },
      { tasks: 0, intakes: 1, total: 1 },
    )
  })

  it('treats unknown task status as attention-derived, not running', () => {
    const snap = snapshot([{ node_id: 'n1', tasks: [task({ global_task_id: 'n1:t9', status: 'unknown' })] }])
    assert.equal(countAttention(snap).tasks, 1)
    assert.equal(groupByLane(dedupeTasks(snap)).attention.length, 1)
    assert.equal(groupByLane(dedupeTasks(snap)).running.length, 0)
  })
})

describe('wave activity store (bounded, live-SSE only)', () => {
  const evt = (turn: number) => ({
    task: 'n1:t1',
    wave: 1,
    turn,
    file: `f${turn}.ts`,
    bash: 'echo hi',
    tokens: { input: turn, output: turn * 2 },
  })

  it('appends bounded activity per task and rejects malformed events', () => {
    let state: WaveStoreState = { activity: new Map() }
    for (let i = 0; i < MAX_ACTIVITY_PER_TASK + 10; i++) {
      state = applyWaveEvent(state, 'n1', evt(i))
    }
    const list = state.activity.get('n1:t1') ?? []
    assert.equal(list.length, MAX_ACTIVITY_PER_TASK)
    assert.equal(list[list.length - 1].turn, MAX_ACTIVITY_PER_TASK + 9)
    assert.equal(latestActivity(state, 'n1:t1')?.file, 'f39.ts')
    // Malformed payloads are ignored.
    assert.equal(applyWaveEvent(state, 'n1', { nope: 1 }), state)
    assert.equal(applyWaveEvent(state, 'n1', { task: 'n1:t1' }), state)
    assert.equal(applyWaveEvent(state, 'n1', null), state)
  })

  it('prunes activity for removed tasks on authoritative snapshot apply', () => {
    let state: WaveStoreState = { activity: new Map() }
    state = applyWaveEvent(state, 'n1', evt(1))
    state = applyWaveEvent(state, 'n1', { ...evt(2), task: 'n2:gone' })
    const snap = snapshot([{ node_id: 'n1', tasks: [task({ global_task_id: 'n1:t1', status: 'running' })] }])
    const pruned = pruneWaveActivity(state, snap)
    assert.deepEqual([...pruned.activity.keys()], ['n1:t1'])
    // Idempotent prune returns the same state shape with live ids kept.
    assert.equal(pruneWaveActivity(pruned, snap), pruned)
  })

  it('records the origin node and drops payloads whose task prefix mismatches the stream node', () => {
    // Matching origin: payload id prefix equals the delivering node.
    const state = applyWaveEvent({ activity: new Map() }, 'edge-node-x', { ...evt(3), task: 'edge-node-x:t-77' })
    assert.equal(state.activity.get('edge-node-x:t-77')?.[0].node_id, 'edge-node-x')
    // Mismatch: event delivered over n2's stream but task belongs to n1.
    const wrongNode = applyWaveEvent({ activity: new Map() }, 'n2', evt(4))
    assert.equal(wrongNode.activity.size, 0)
  })

  it('drops events missing required wave/turn/token fields instead of fabricating zeros', () => {
    const base = { task: 'n1:t1', file: 'f.ts' }
    const start: WaveStoreState = { activity: new Map() }
    assert.equal(applyWaveEvent(start, 'n1', { ...base, wave: 1 }).activity.size, 0) // no turn/tokens
    assert.equal(applyWaveEvent(start, 'n1', { ...base, wave: 1, turn: 2 }).activity.size, 0) // no tokens
    assert.equal(applyWaveEvent(start, 'n1', { ...base, wave: 1, turn: 2, tokens: { input: 3 } }).activity.size, 0)
    assert.equal(
      applyWaveEvent(start, 'n1', { ...base, wave: 1, turn: -1, tokens: { input: 3, output: 4 } }).activity.size,
      0,
    )
    const ok = applyWaveEvent(start, 'n1', { ...base, wave: 0, turn: 0, tokens: { input: 0, output: 0 } })
    assert.equal(ok.activity.get('n1:t1')?.[0].tokens.input, 0) // explicit zeros are valid data
  })

  it('keeps duration_ms only when supplied as a finite number', () => {
    let state: WaveStoreState = { activity: new Map() }
    state = applyWaveEvent(state, 'n1', { ...evt(1), duration_ms: 1250 })
    assert.equal(state.activity.get('n1:t1')?.[0].duration_ms, 1250)
    state = applyWaveEvent(state, 'n1', evt(2))
    assert.equal(state.activity.get('n1:t1')?.[1].duration_ms, undefined)
  })

  it('resync / offline pruning drops only that node activity', () => {
    let state: WaveStoreState = { activity: new Map() }
    state = applyWaveEvent(state, 'n1', evt(1))
    state = applyWaveEvent(state, 'n1', { ...evt(2), task: 'n1:t2' })
    state = applyWaveEvent(state, 'n2', { ...evt(3), task: 'n2:t1' })
    const pruned = pruneWaveActivityForNode(state, 'n1')
    assert.deepEqual([...pruned.activity.keys()], ['n2:t1'])
    // Authoritative snapshot apply still prunes by live task set.
    const snap = snapshot([
      { node_id: 'n2', tasks: [task({ node_id: 'n2', global_task_id: 'n2:t1', status: 'running' })] },
    ])
    assert.deepEqual([...pruneWaveActivity(pruned, snap).activity.keys()], ['n2:t1'])
  })
})

// ---------------------------------------------------------------------------
// API op bodies against the real daemon-client (stubbed same-origin fetch)
// ---------------------------------------------------------------------------

interface CapturedRequest {
  path: string
  init: RequestInit
}

function withFetchStub(handler: (body: Record<string, unknown>, init: RequestInit) => unknown): {
  requests: CapturedRequest[]
  restore: () => void
} {
  const requests: CapturedRequest[] = []
  const original = globalThis.fetch
  globalThis.fetch = (async (path: RequestInfo | URL, init?: RequestInit) => {
    const body = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>
    requests.push({ path: String(path), init: (init ?? {}) as RequestInit })
    return { ok: true, status: 200, json: async () => handler(body, (init ?? {}) as RequestInit) } as Response
  }) as typeof fetch
  return { requests, restore: () => (globalThis.fetch = original) }
}

const TASK_REF = {
  global_task_id: 'fusion-node-a:t-44',
  node_id: 'fusion-node-a',
  local_id: 't-44',
  repo: 'clickvibe/fusion',
}

describe('daemon-client op bodies', () => {
  it('task_action posts owner/repo, global id, action and the idempotency key header', async () => {
    const stub = withFetchStub(() => ({ task: TASK_REF.global_task_id, action: 'cancel', accepted: true }))
    try {
      await apiDaemonTaskAction(TASK_REF, 'cancel', { note: 'hold', idempotencyKey: 'cv194-cancel-42' })
      assert.equal(stub.requests.length, 1)
      const req = stub.requests[0]
      assert.equal(req.path, '/clickvibe/api/daemon/request')
      assert.equal(req.init.method, 'POST')
      assert.equal(req.init.headers['idempotency-key'], 'cv194-cancel-42')
      const body = JSON.parse(String(req.init.body)) as Record<string, unknown>
      assert.equal(body.op, 'task_action')
      assert.equal(body.global_task_id, 'fusion-node-a:t-44')
      assert.equal(body.owner, 'clickvibe')
      assert.equal(body.repo, 'fusion')
      assert.equal(body.action, 'cancel')
      assert.deepEqual(body.payload, { note: 'hold' })
    } finally {
      stub.restore()
    }
  })

  it('task_reply posts the typed question id, answer and the raw spec revision for the CAS', async () => {
    const stub = withFetchStub(() => ({ task: TASK_REF.global_task_id, action: 'reply', accepted: true }))
    try {
      await apiDaemonTaskReply(
        TASK_REF,
        { question_id: '9', answer: '用方案 A', specRevision: 7 },
        { idempotencyKey: 'cv194-reply-9' },
      )
      const body = JSON.parse(String(stub.requests[0].init.body)) as Record<string, unknown>
      assert.equal(body.op, 'task_reply')
      assert.equal(body.owner, 'clickvibe')
      assert.equal(body.repo, 'fusion')
      const payload = body.payload as Record<string, unknown>
      assert.equal(payload.question_id, '9')
      assert.equal(payload.answer, '用方案 A')
      // CAS refers to the raw contract SPEC revision, not the outer revision.
      assert.equal(payload.revision, 7)
      assert.equal(stub.requests[0].init.headers['idempotency-key'], 'cv194-reply-9')
    } finally {
      stub.restore()
    }
  })

  it('task_get posts the validated op with owner/repo derived from the repo ref', async () => {
    const stub = withFetchStub(() => ({
      global_task_id: TASK_REF.global_task_id,
      repo: TASK_REF.repo,
      status: 'running',
      revision: 5,
    }))
    try {
      await apiDaemonTaskGet(TASK_REF)
      const body = JSON.parse(String(stub.requests[0].init.body)) as Record<string, unknown>
      assert.equal(body.op, 'task_get')
      assert.equal(body.global_task_id, 'fusion-node-a:t-44')
      assert.equal(body.owner, 'clickvibe')
      assert.equal(body.repo, 'fusion')
    } finally {
      stub.restore()
    }
  })

  it('rejects idempotency keys with characters outside the host-side format', async () => {
    await assert.rejects(() => apiDaemonTaskAction(TASK_REF, 'resume', { idempotencyKey: 'bad key/space' }))
  })
})

describe('duration derivation', () => {
  it('derives duration only when timeline + updated_at are present and ordered', () => {
    assert.equal(taskDuration({ global_task_id: 'x', status: 'running' }), null)
    const t = task({
      global_task_id: 'x',
      status: 'running',
      timeline: [{ phase: 'intake', event: 'start', ts: '2026-02-14T08:00:00Z' }],
      updated_at: '2026-02-14T08:30:00Z',
    })
    assert.equal(taskDuration(t), '30 分钟')
  })
})
