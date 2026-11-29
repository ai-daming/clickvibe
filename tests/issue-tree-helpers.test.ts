import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import {
  aggregateDirectChildren,
  collectCandidateParents,
  formatAggregate,
  taskForTreeChild,
} from '../src/client/issue-tree.ts'
import {
  buildAdvicePrompt,
  matchAdviceReply,
  newTurnToken,
  normalizeDraft,
  parseAdviceJson,
  toRequestItems,
  TURN_TOKEN_PREFIX,
  validateDraft,
  type DraftItem,
} from '../src/client/sub-issues-draft.ts'
import { BatchSubmitter, generateBatchKey, loadFrozenBatch } from '../src/client/sub-issues-batch.ts'
import { requestSplitAdvice } from '../src/client/ai-split-advice.ts'
import { setClientContext } from '../src/client/dsh-bridge.ts'
import { DaemonApiError } from '../src/client/daemon-client.ts'
import type { DaemonTask } from '../src/client/daemon-client.ts'

function task(partial: Partial<DaemonTask> & { global_task_id: string }): DaemonTask {
  return { node_id: 'n1', local_id: 't', repo: 'o/r', status: 'queued', ...partial }
}

describe('#199 aggregate: exact #194 status mapping per parent', () => {
  it('counts merged (server-verified only), running via classifyLane, waiting_dependency, unknown visible', () => {
    const agg = aggregateDirectChildren([
      { status: 'merged' },
      { status: 'merged' },
      { status: 'merged' },
      { status: 'running' },
      { status: 'spec' }, // spec/review count as running (same mapping as the kanban)
      { status: 'waiting_dependency' },
      { status: 'blocked' }, // attention lane: visible, not merged/running/waiting
      { status: null },
      { status: 'completed' }, // NO alias: never counts as merged
    ])
    assert.deepEqual(agg, { total: 9, merged: 3, running: 2, waiting: 1, unknown: 3 })
    assert.equal(formatAggregate(agg), '3/9 merged · 2 running · 1 waiting · 3 other')
  })

  it('never reports false progress on an empty tree', () => {
    assert.deepEqual(aggregateDirectChildren([]), { total: 0, merged: 0, running: 0, waiting: 0, unknown: 0 })
    assert.equal(formatAggregate(aggregateDirectChildren([{ status: 'queued' }])), '0/1 merged · 1 other')
  })
})

describe('#199 candidate parents from passed tasks', () => {
  it('derives parent refs and own issues referenced as parents', () => {
    const parent = { owner: 'o', repo: 'r', number: 187 }
    const tasks = [
      task({ global_task_id: 'n:a', repo: 'o/r', parent_issue: parent, issue: { owner: 'o', repo: 'r', number: 201 } }),
      task({ global_task_id: 'n:b', repo: 'o/r', issue: parent }), // parent driven as a task
    ]
    const candidates = collectCandidateParents(tasks)
    assert.equal(candidates.length, 1)
    assert.equal(candidates[0].issue.number, 187)
    assert.equal(candidates[0].repo, 'o/r')
  })
})

describe('#199 tree child → local task', () => {
  it('matches by task identity first, then by issue ref', () => {
    const tasks = [task({ global_task_id: 'n:a', issue: { owner: 'o', repo: 'r', number: 201 } })]
    assert.equal(
      taskForTreeChild(tasks, {
        issue: { owner: 'o', repo: 'r', number: 999 },
        task: { node_id: 'n', local_id: 'a', global_task_id: 'n:a' },
      })?.global_task_id,
      'n:a',
    )
    assert.equal(
      taskForTreeChild(tasks, { issue: { owner: 'o', repo: 'r', number: 201 }, task: null })?.global_task_id,
      'n:a',
    )
    assert.equal(taskForTreeChild(tasks, { issue: { owner: 'o', repo: 'r', number: 500 }, task: null }), undefined)
  })
})

function draft(partial: Partial<DraftItem> & { ref: string; title: string }): DraftItem {
  return { body: '', depends_on: [], depends_on_refs: [], ...partial }
}

describe('#199 draft normalization + thorough validation', () => {
  it('trims, dedupes numbers/refs and drops fully blank rows', () => {
    const items = normalizeDraft([
      { ref: ' a ', title: ' A ', body: ' b ', depends_on: [1, 1, 2, 0, -3], depends_on_refs: ['x', 'x', ''] },
      { ref: '', title: '', body: '' },
    ])
    assert.equal(items.length, 1)
    assert.deepEqual(
      [items[0].ref, items[0].title, items[0].depends_on, items[0].depends_on_refs],
      ['a', 'A', [1, 2], ['x']],
    )
  })

  it('rejects empty batch, missing titles/refs and duplicate refs BEFORE any request', () => {
    assert.equal(validateDraft([]).ok, false)
    const dup = validateDraft([draft({ ref: 'a', title: 'A' }), draft({ ref: 'a', title: 'B' })])
    assert.equal(dup.ok, false)
    assert.ok(dup.errors.some((e) => e.includes('重复')))
    assert.equal(validateDraft([draft({ ref: 'a', title: '' })]).ok, false)
    assert.equal(validateDraft([draft({ ref: '', title: 'A' })]).ok, false)
  })

  it('rejects unknown refs, self dependency and cycles', () => {
    const unknown = validateDraft([draft({ ref: 'a', title: 'A', depends_on_refs: ['nope'] })])
    assert.equal(unknown.ok, false)
    assert.ok(unknown.errors.some((e) => e.includes('不在本批次')))
    const self = validateDraft([draft({ ref: 'a', title: 'A', depends_on_refs: ['a'] })])
    assert.equal(self.ok, false)
    assert.ok(self.errors.some((e) => e.includes('自身')))
    const cycle = validateDraft([
      draft({ ref: 'a', title: 'A', depends_on_refs: ['b'] }),
      draft({ ref: 'b', title: 'B', depends_on_refs: ['c'] }),
      draft({ ref: 'c', title: 'C', depends_on_refs: ['a'] }),
    ])
    assert.equal(cycle.ok, false)
    assert.ok(cycle.errors.some((e) => e.includes('循环')))
    // A chain without cycle passes and builds the exact wire payload.
    const ok = validateDraft([draft({ ref: 'a', title: 'A', depends_on_refs: ['b'] }), draft({ ref: 'b', title: 'B' })])
    assert.equal(ok.ok, true)
    assert.deepEqual(toRequestItems(normalizeDraft([draft({ ref: 'a', title: 'A', depends_on_refs: ['b'] })])), [
      { ref: 'a', title: 'A', body: '', depends_on: [], depends_on_refs: ['b'] },
    ])
  })

  it('allows multiple children to share one known numeric prerequisite (fan-in)', () => {
    const shared = validateDraft([
      draft({ ref: 'a', title: 'A', depends_on: [201] }),
      draft({ ref: 'b', title: 'B', depends_on: [201] }),
      draft({ ref: 'c', title: 'C', depends_on: [201, 202] }),
    ])
    assert.deepEqual(shared, { ok: true, errors: [] })
  })
})

describe('#199 AI advice JSON parsing (controlled JSON only)', () => {
  it('parses raw payload and fenced JSON, folding description/acceptance into body', () => {
    const raw = JSON.stringify({
      items: [
        {
          ref: 'item-oauth',
          title: 'feat: OAuth',
          description: '登录改造',
          acceptance: '绿色 CI',
          depends_on_refs: ['item-ci'],
        },
        { title: 'chore: CI', depends_on: [201] },
      ],
    })
    const parsed = parseAdviceJson(raw)
    assert.ok(parsed.ok)
    assert.equal(parsed.items.length, 2)
    assert.match(parsed.items[0].body, /登录改造/)
    assert.match(parsed.items[0].body, /验收：绿色 CI/)
    assert.deepEqual(parsed.items[1].depends_on, [201])
    const fenced = parseAdviceJson(`说明如下：\n\`\`\`json\n${raw}\n\`\`\`\n以上。`)
    assert.ok(fenced.ok)
    assert.equal((fenced as { items: DraftItem[] }).items.length, 2)
  })

  it('rejects non-JSON, missing title, empty items, malformed dep values — never partial application', () => {
    assert.equal(parseAdviceJson('看起来不错').ok, false)
    assert.equal(parseAdviceJson('{"items":[{"body":"no title"}]}').ok, false)
    assert.equal(parseAdviceJson('{"items":[]}').ok, false)
    assert.equal(parseAdviceJson('{"items": "x"}').ok, false)
    // Raw malformed dep values are rejected outright, never silently dropped.
    const badNum = parseAdviceJson('{"items":[{"ref":"a","title":"A","depends_on":[201,"x"]}]}')
    assert.equal(badNum.ok, false)
    assert.match((badNum as { reason: string }).reason, /非法值|无法安全解析/)
    const badRef = parseAdviceJson('{"items":[{"ref":"a","title":"A","depends_on_refs":["b",""]}]}')
    assert.equal(badRef.ok, false)
    const selfDep = parseAdviceJson('{"items":[{"ref":"a","title":"A","depends_on_refs":["a"]}]}')
    assert.equal(selfDep.ok, false)
  })
})

describe('#199 exact in-session correlation of AI advice', () => {
  const token = `${TURN_TOKEN_PREFIX}test-001`
  const promptText = buildAdvicePrompt({ owner: 'o', repo: 'r', number: 187 }, token)
  const adviceJson = JSON.stringify({ items: [{ ref: 'a', title: 'A' }] })

  it('adopts the first confirmed assistant reply after OUR marker turn — no token echo required', () => {
    const entries = [
      { role: 'user', seq: 1, text: '先前的讨论内容' },
      { role: 'assistant', seq: 2, text: '先前无关的回复' },
      { role: 'user', seq: 3, text: promptText },
      // The reply does NOT echo the token: matched by position + qualified JSON.
      { role: 'assistant', seq: 4, text: `\`\`\`json\n${adviceJson}\n\`\`\`` },
    ]
    const matched = matchAdviceReply(entries, token, { maxSeqBefore: 2 })
    assert.ok(matched.ok)
    assert.equal((matched as { items: DraftItem[] }).items[0].ref, 'a')
  })

  it('never adopts an OLDER assistant reply at/below the pre-prompt seq floor', () => {
    const entries = [
      { role: 'assistant', seq: 2, text: adviceJson }, // preexisting advice, NOT ours
      { role: 'user', seq: 3, text: promptText },
    ]
    const res = matchAdviceReply(entries, token, { maxSeqBefore: 2 })
    assert.equal(res.ok, false)
    assert.match((res as { reason: string }).reason, /尚未回复/)
  })

  it('rejects a non-qualified reply after our turn and a newer user turn in between', () => {
    const garbage = [
      { role: 'user', seq: 1, text: promptText },
      { role: 'assistant', seq: 2, text: '不含 JSON 的普通回复' },
    ]
    const res = matchAdviceReply(garbage, token)
    assert.equal(res.ok, false)
    assert.match((res as { reason: string }).reason, /无法解析/)
    const interrupted = [
      { role: 'user', seq: 1, text: promptText },
      { role: 'user', seq: 2, text: '换个话题' },
      { role: 'assistant', seq: 3, text: adviceJson },
    ]
    const res2 = matchAdviceReply(interrupted, token)
    assert.equal(res2.ok, false)
    assert.match((res2 as { reason: string }).reason, /新的用户发言/)
  })

  it('round-trip via mocked SessionFace: prompt(queue) → confirmed reply → parsed rows (old replies ignored)', async () => {
    let prompted = false
    let actualPromptText = ''
    const face = {
      getSnapshot: () => ({
        sessionId: 'dsh-1',
        nodes: prompted
          ? [
              // Preexisting OLD advice (seq 1) must never be adopted.
              { kind: 'assistant', seq: 1, blocks: [{ kind: 'text', text: adviceJson }] },
              // User event echoes the ACTUAL text supplied to face.prompt()
              // (runtime mints a fresh token per request; no module constant).
              { kind: 'user', seq: 2, content: [{ type: 'text', text: actualPromptText }] },
              // OUR reply: no token echo, fenced JSON only.
              { kind: 'assistant', seq: 3, blocks: [{ kind: 'text', text: `\`\`\`json\n${adviceJson}\n\`\`\`` }] },
            ]
          : [],
      }),
      prompt: async (content: Array<{ text: string }>) => {
        actualPromptText = String(content[0]?.text ?? '')
        prompted = true
        return { ok: true }
      },
    }
    const deps = { resolveFace: () => ({ ok: true as const, face }), pollMs: 1, timeoutMs: 1000 }
    const result = await requestSplitAdvice({
      sessionId: 'dsh-1',
      parent: { owner: 'o', repo: 'r', number: 187 },
      deps: { resolveFace: () => ({ ok: true as const, face }), pollMs: 1, timeoutMs: 1000 },
    })
    assert.ok(result.ok)
    assert.equal((result as { items: DraftItem[] }).items[0].ref, 'a')
    assert.ok((result as { token: string }).token.startsWith(TURN_TOKEN_PREFIX))
    // The echoed user event must be the runtime's own prompt text (fresh token).
    assert.ok(actualPromptText.startsWith(TURN_TOKEN_PREFIX) || actualPromptText.includes(TURN_TOKEN_PREFIX))
    assert.ok(actualPromptText.includes('187'))
  })

  it('times out instead of adopting when no new assistant reply lands after our turn', async () => {
    let prompted = false
    let actualPromptText = ''
    const face = {
      getSnapshot: () => ({
        sessionId: 'dsh-1',
        nodes: prompted
          ? [
              { kind: 'assistant', seq: 1, blocks: [{ kind: 'text', text: adviceJson }] },
              // Echo the ACTUAL prompt text; reply never arrives → intended
              // no-reply timeout condition (assistant seq 1 is below the floor).
              { kind: 'user', seq: 2, content: [{ type: 'text', text: actualPromptText }] },
            ]
          : [],
      }),
      prompt: async (content: Array<{ text: string }>) => {
        actualPromptText = String(content[0]?.text ?? '')
        prompted = true
        return { ok: true }
      },
    }
    const result = await requestSplitAdvice({
      sessionId: 'dsh-1',
      parent: { owner: 'o', repo: 'r', number: 187 },
      deps: { resolveFace: () => ({ ok: true as const, face }), pollMs: 1, timeoutMs: 40 },
    })
    assert.equal(result.ok, false)
    assert.match((result as { reason: string }).reason, /超时|尚未/)
  })

  it('refuses to proceed when the snapshot belongs to a different session', async () => {
    const face = {
      getSnapshot: () => ({ sessionId: 'dsh-other', nodes: [] }),
      prompt: async () => ({ ok: true }),
    }
    const result = await requestSplitAdvice({
      sessionId: 'dsh-1',
      parent: { owner: 'o', repo: 'r', number: 187 },
      deps: { resolveFace: () => ({ ok: true as const, face }), pollMs: 1, timeoutMs: 100 },
    })
    assert.equal(result.ok, false)
    assert.match((result as { reason: string }).reason, /归属不匹配/)
  })

  it('default resolve path: setClientContext fake exact session, receiver-dependent prompt, no token echo', async () => {
    let prompted = false
    let lastPromptText = ''
    const face = {
      sessionId: 'dsh-1',
      getSnapshot() {
        if (!prompted) return { sessionId: 'dsh-1', nodes: [] }
        // Reply contains NO echoed token; qualified fenced JSON only.
        return {
          sessionId: 'dsh-1',
          nodes: [
            { kind: 'user', seq: 1, content: [{ type: 'text', text: lastPromptText }] },
            { kind: 'assistant', seq: 2, blocks: [{ kind: 'text', text: `\`\`\`json\n${adviceJson}\n\`\`\`` }] },
          ],
        }
      },
      loadOlder: async () => {},
      // Receiver-dependent: rc.8 prompt uses `this` — a wrapper losing the
      // receiver would return { ok: false } and fail the test.
      prompt(content) {
        if (this !== face) return { ok: false }
        lastPromptText = String(content[0]?.text ?? '')
        prompted = true
        return { ok: true }
      },
    }
    const sessions = { binding: (id: string) => (id === 'dsh-1' ? { session: face } : undefined) }
    setClientContext({ get: (name: string) => (name === 'sessions' ? sessions : undefined) } as never)
    try {
      // NO injected resolveFace: exercises the DEFAULT_ADVICE_DEPS path.
      const result = await requestSplitAdvice({
        sessionId: 'dsh-1',
        parent: { owner: 'o', repo: 'r', number: 187 },
        deps: { pollMs: 1, timeoutMs: 1000 },
      })
      assert.ok(result.ok, (result as { reason?: string }).reason)
      assert.equal((result as { items: DraftItem[] }).items[0].ref, 'a')
      assert.ok(lastPromptText.includes('187'), 'prompt must address the exact parent issue')
    } finally {
      setClientContext(null)
    }
  })

  it('default resolve path fails visibly for a session outside the exact binding', async () => {
    setClientContext({
      get: (name: string) => (name === 'sessions' ? { binding: () => undefined } : undefined),
    } as never)
    try {
      const result = await requestSplitAdvice({
        sessionId: 'dsh-missing',
        parent: { owner: 'o', repo: 'r', number: 187 },
        deps: { pollMs: 1, timeoutMs: 100 },
      })
      assert.equal(result.ok, false)
      assert.match((result as { reason: string }).reason, /无法读取|缺失|binding/)
    } finally {
      setClientContext(null)
    }
  })
})

describe('#199 frozen idempotency key + payload', () => {
  const parent = { owner: 'o', repo: 'r', number: 187 }

  it('generates host-compatible keys', () => {
    assert.match(generateBatchKey(), /^[\w.-]{1,128}$/)
  })

  it('keeps the same key+payload across transient errors; replays identically', async () => {
    const calls: Array<{ key?: string; items: unknown }> = []
    let fail = true
    const submitter = new BatchSubmitter(parent, {
      batchApi: async (_ref, payload, options) => {
        calls.push({ key: options?.idempotencyKey, items: payload.items })
        if (fail) throw new Error('network down')
        return {
          parent_issue: parent,
          created: [],
          pending_verification: [{ ref: 'a', title: 'A', reason: 'github_timeout' }],
        }
      },
    })
    const items = [{ ref: 'a', title: 'A', body: '', depends_on: [], depends_on_refs: [] }]
    const first = await submitter.submit(parent, items)
    assert.equal((first as { kind?: string }).kind, 'transient')
    fail = false
    const second = await submitter.submit(parent, items)
    assert.equal((second as { status?: string }).status, 'partial')
    assert.equal(calls.length, 2)
    assert.equal(calls[0].key, calls[1].key)
    assert.deepEqual(calls[0].items, calls[1].items)
    // Frozen key retained after 202 for exact retry, cleared by caller flow.
    assert.ok(submitter.frozenBatch)
  })

  it('clears the freeze on unambiguous server rejection but keeps the draft editable', async () => {
    const submitter = new BatchSubmitter(parent, {
      batchApi: async () => {
        throw new DaemonApiError(400, 'invalid_request', 'bad refs')
      },
    })
    const result = await submitter.submit(parent, [
      { ref: 'a', title: 'A', body: '', depends_on: [], depends_on_refs: [] },
    ])
    assert.equal((result as { kind?: string }).kind, 'rejected')
    assert.equal(submitter.frozenBatch, null)
  })

  it('keeps the frozen key on a same-key 409 conflict (never auto-rolls)', async () => {
    const calls: Array<{ key?: string }> = []
    const submitter = new BatchSubmitter(parent, {
      batchApi: async (_ref, _payload, options) => {
        calls.push({ key: options?.idempotencyKey })
        throw new DaemonApiError(409, 'idempotency_key_conflict', 'payload mismatch')
      },
    })
    const items = [{ ref: 'a', title: 'A', body: '', depends_on: [], depends_on_refs: [] }]
    const first = await submitter.submit(parent, items)
    assert.equal((first as { kind?: string }).kind, 'transient')
    const frozenAfterFirst = submitter.frozenBatch
    assert.ok(frozenAfterFirst)
    const second = await submitter.submit(parent, items)
    assert.equal((second as { kind?: string }).kind, 'transient')
    // SAME key replayed; freeze never silently rolled.
    assert.equal(calls.length, 2)
    assert.equal(calls[0].key, calls[1].key)
    assert.equal(submitter.frozenBatch, frozenAfterFirst)
  })

  it('loadFrozenBatch tolerates storage corruption', () => {
    assert.equal(loadFrozenBatch(parent), null)
  })
})
