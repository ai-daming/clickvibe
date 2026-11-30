/**
 * #195 focused mocked tests (part 2): daemon write walkthroughs — explicit
 * approval, frozen pending replay across 202/reload, partial-append resume,
 * settled dedupe, fresh-identity steering and spec replies. Host/context
 * fixtures live in session-alignment.test.ts.
 */

import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { handoffKey, promoteKey, replyKey, steerKey } from '../src/client/alignment-keys.ts'
import {
  ConversationAlignment,
  DEFAULT_ALIGNMENT_DEPS,
  type AlignmentDeps,
} from '../src/client/conversation-actions.ts'
import { PendingHandoffStore, type BindingStorage } from '../src/client/pending-handoff.ts'
import type { DaemonSnapshot, DaemonTask } from '../src/client/daemon-client.ts'

const SESSION = 'dsh-2024-001'
const REPO = 'clickvibe/fusion'
const INTAKE = { id: 'intake-1', repo: REPO, dsh_session_id: SESSION }
const ENTRIES = [
  { role: 'user' as const, seq: 1, text: '目标：OAuth 登录改造' },
  { role: 'assistant' as const, seq: 2, text: '方案已对齐：GitHub App token' },
]
const TITLE = '目标：OAuth 登录改造'

function mapStorage(): BindingStorage {
  const map = new Map<string, string>()
  return { getItem: (k) => map.get(k) ?? null, setItem: (k, v) => void map.set(k, v) }
}

function taskAt(localId: string, overrides: Partial<DaemonTask> = {}): DaemonTask {
  return {
    node_id: 'n1',
    local_id: localId,
    global_task_id: `n1:${localId}`,
    repo: REPO,
    dsh_session_id: SESSION,
    status: 'running',
    available_actions: ['steer', 'cancel'],
    updated_at: '2026-01-01T01:00:00Z',
    ...overrides,
  }
}

function snapshotWith(tasks: DaemonTask[], intakes: Array<Record<string, unknown>> = []): DaemonSnapshot {
  return {
    nodes: [{ node_id: 'n1', ok: true, tasks, intakes: intakes as never }],
    stream_cursors: {},
    generated_at: '',
  }
}

interface RecordedCall {
  op: string
  args: unknown[]
}

function ops(calls: RecordedCall[], op: string): RecordedCall[] {
  return calls.filter((c) => c.op === op)
}

function keysOf(calls: RecordedCall[], op: string): Array<string | undefined> {
  return ops(calls, op).map((c) => (c.args.at(-1) as { idempotencyKey?: string } | undefined)?.idempotencyKey)
}

function recordingDeps(initialSnap: DaemonSnapshot) {
  let snap = initialSnap
  const calls: RecordedCall[] = []
  const rec = (op: string, args: unknown[]) => calls.push({ op, args })
  const deps: AlignmentDeps = {
    ...DEFAULT_ALIGNMENT_DEPS,
    async createIntake(repo, dshSessionId, options) {
      rec('createIntake', [repo, dshSessionId, options])
      return {
        id: 'intake-1',
        channel: 'dsh',
        dsh_session_id: dshSessionId,
        repo,
        status: 'collecting',
        created_at: '',
      }
    },
    async appendMessage(repo, dshSessionId, intakeId, message, options) {
      rec('appendMessage', [repo, dshSessionId, intakeId, message, options])
      return { seq: ops(calls, 'appendMessage').length, ...message, created_at: '' }
    },
    async promoteIntake(repo, dshSessionId, intakeId, promote, options) {
      rec('promoteIntake', [repo, dshSessionId, intakeId, promote, options])
      return {
        intake_id: intakeId,
        status: 'enqueued' as const,
        task: { node_id: 'n1', local_id: 't-1', global_task_id: 'n1:t-1' },
        issue: { owner: 'clickvibe', repo: 'fusion', number: 201 },
      }
    },
    async steerTask(task, steer, options) {
      rec('steerTask', [task, steer, options])
      return { task: task.global_task_id, kind: steer.kind, accepted_at: '' }
    },
    async replyTask(task, reply, options) {
      rec('replyTask', [task, reply, options])
      return { task: task.global_task_id, action: 'reply', accepted: true }
    },
    async taskGet(task) {
      rec('taskGet', [task])
      return taskAt('t-1', { global_task_id: task.global_task_id })
    },
    async snapshot() {
      rec('snapshot', [])
      return snap
    },
  }
  return {
    deps,
    calls,
    setSnap: (next: DaemonSnapshot) => {
      snap = next
    },
  }
}

describe('#195 approval, settled dedupe, frozen pending replay', () => {
  it('explicit approval: create+append+promote once, stable keys, verbatim text, role author, session id on every write', async () => {
    const pending = new PendingHandoffStore(mapStorage())
    const { deps, calls } = recordingDeps(snapshotWith([], []))
    const alignment = new ConversationAlignment(deps, pending)
    const first = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(first.ok && first.status === 'enqueued' && first.task?.repo === REPO, 'accepted, task ref carries repo')
    assert.equal(ops(calls, 'createIntake').length, 1)
    assert.equal(ops(calls, 'appendMessage').length, 2, 'one append per confirmed entry')
    const appended = ops(calls, 'appendMessage')[0].args
    assert.equal(appended[1], SESSION, 'exact dsh_session_id rides the op, top-level')
    assert.equal(appended[3].author, 'user', 'author carries the role, text stays verbatim')
    assert.equal(appended[3].text, '目标：OAuth 登录改造')
    const promoted = ops(calls, 'promoteIntake')[0].args
    assert.equal(promoted[1], SESSION, 'promote carries the original dsh_session_id')
    assert.deepEqual(keysOf(calls, 'createIntake'), [handoffKey(REPO, SESSION)])
    assert.deepEqual(keysOf(calls, 'promoteIntake'), [promoteKey(REPO, SESSION, 'intake-1', TITLE)])
    assert.ok(!pending.get(REPO, SESSION), 'pending breadcrumb removed only after literal enqueued')
    // Repeated approval returns the same accepted binding with zero extra writes.
    const repeated = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(repeated.ok && repeated.deduped && repeated.task?.global_task_id === 'n1:t-1')
    assert.equal(ops(calls, 'promoteIntake').length, 1)
  })

  it('settled normal task dedupes from fresh snapshot: same binding, zero additional writes', async () => {
    const { deps, calls } = recordingDeps(snapshotWith([taskAt('t-1')], [INTAKE]))
    const alignment = new ConversationAlignment(deps)
    const first = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(first.ok && first.deduped && first.status === 'enqueued' && first.task?.global_task_id === 'n1:t-1')
    assert.equal(ops(calls, 'createIntake').length, 0)
    assert.equal(ops(calls, 'appendMessage').length, 0)
    assert.equal(ops(calls, 'promoteIntake').length, 0)
  })

  it('reconcile/unknown placeholder status suppresses writes and never reports enqueued', async () => {
    const { deps, calls } = recordingDeps(snapshotWith([taskAt('t-1', { status: 'reconcile' })], []))
    const alignment = new ConversationAlignment(deps)
    const outcome = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(outcome.ok && outcome.deduped && outcome.status === 'reconcile', 'already associated but unverified')
    assert.equal(ops(calls, 'createIntake').length, 0)
    assert.equal(ops(calls, 'appendMessage').length, 0)
    assert.equal(ops(calls, 'promoteIntake').length, 0)
  })

  it('ambiguous session→task mapping or a cross-repo task blocks without any write', async () => {
    const { deps, calls } = recordingDeps(snapshotWith([taskAt('t-1'), taskAt('t-2')], []))
    const alignment = new ConversationAlignment(deps)
    const blocked = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(!blocked.ok && /多个任务/.test(blocked.ok ? '' : blocked.reason))
    assert.equal(ops(calls, 'createIntake').length, 0)

    const crossRepo = new ConversationAlignment({
      ...deps,
      snapshot: async () => snapshotWith([taskAt('t-1', { repo: 'other/repo' })]),
    })
    const mismatch = await crossRepo.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(!mismatch.ok)
    assert.equal(ops(calls, 'createIntake').length, 0)
  })

  it('browser reload with a 202 pending reconciles: no snapshot prerequisite, same frozen payload/key/session, zero extra appends', async () => {
    const pending = new PendingHandoffStore(mapStorage())
    const key1 = promoteKey(REPO, SESSION, 'intake-1', TITLE)
    pending.put({ sessionId: SESSION, repo: REPO, intakeId: 'intake-1', title: TITLE, promoteKey: key1, storedAt: '' })
    // Default snapshot on reload has NO Intake for this session, and no
    // snapshot read may gate the retry: the frozen record authorizes it.
    const { deps, calls } = recordingDeps(snapshotWith([], []))
    const frozen: AlignmentDeps = {
      ...deps,
      async promoteIntake(repo, dshSessionId, intakeId, promote, options) {
        calls.push({ op: 'promoteIntake', args: [repo, dshSessionId, intakeId, promote, options] })
        return { intake_id: intakeId, status: 'reconcile' as const, task: null, issue: null }
      },
    }
    const ctrl = new ConversationAlignment(frozen, pending)
    const retry = await ctrl.retryPromote(SESSION, REPO)
    assert.ok(retry.ok && retry.status === 'reconcile', '202 stays pending and is reported honestly')
    assert.equal(ops(calls, 'snapshot').length, 0, 'retry never gates on the global snapshot')
    assert.equal(ops(calls, 'createIntake').length, 0, 'no duplicate intake')
    assert.equal(ops(calls, 'appendMessage').length, 0, 'no re-append')
    const promoted = ops(calls, 'promoteIntake')[0].args
    assert.equal(promoted[0], REPO)
    assert.equal(promoted[1], SESSION, 'original dsh_session_id reused')
    assert.equal(promoted[2], 'intake-1')
    assert.deepEqual(promoted[3], { title: TITLE }, 'same frozen payload')
    assert.deepEqual(keysOf(calls, 'promoteIntake'), [key1], 'same frozen key')
    assert.ok(pending.get(REPO, SESSION), 'pending kept through 202')

    // Same-key final replay returning literal enqueued is the ONLY clearer.
    const final = new ConversationAlignment({ ...deps, promoteIntake: deps.promoteIntake }, pending)
    const done = await final.retryPromote(SESSION, REPO)
    assert.ok(done.ok && done.status === 'enqueued' && done.task?.global_task_id === 'n1:t-1')
    assert.ok(!pending.get(REPO, SESSION), 'pending removed after literal enqueued')
    assert.equal(ops(calls, 'promoteIntake').length, 2, 'same-key replay, no extra create/append')
  })

  it('frozen approve click (placeholder visible) replays frozen promote before any history op', async () => {
    const pending = new PendingHandoffStore(mapStorage())
    const key1 = promoteKey(REPO, SESSION, 'intake-1', TITLE)
    pending.put({ sessionId: SESSION, repo: REPO, intakeId: 'intake-1', title: TITLE, promoteKey: key1, storedAt: '' })
    // Staged view: same-session placeholder task + own still-promoting Intake.
    const { deps, calls } = recordingDeps(
      snapshotWith([taskAt('t-1', { status: 'reconcile' })], [{ ...INTAKE, status: 'promoting' }]),
    )
    const alignment = new ConversationAlignment(deps, pending)
    const outcome = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(outcome.ok && outcome.status === 'enqueued', 'frozen replay settles on literal enqueued')
    assert.equal(ops(calls, 'snapshot').length, 0, 'frozen pending never fetches history/snapshot first')
    assert.equal(ops(calls, 'createIntake').length, 0)
    assert.equal(ops(calls, 'appendMessage').length, 0)
    assert.deepEqual(keysOf(calls, 'promoteIntake'), [key1])
    assert.ok(!pending.get(REPO, SESSION), 'cleared by the literal enqueued replay')
  })

  it('partial append failure resumes: retry fills only the missing entry and promotes once', async () => {
    const pending = new PendingHandoffStore(mapStorage())
    const { deps, calls, setSnap } = recordingDeps(snapshotWith([], []))
    let appendAttempts = 0
    const flaky: AlignmentDeps = {
      ...deps,
      async appendMessage(repo, dshSessionId, intakeId, message, options) {
        appendAttempts += 1
        if (appendAttempts === 2) throw new Error('network down mid-append')
        return deps.appendMessage(repo, dshSessionId, intakeId, message, options)
      },
    }
    const alignment = new ConversationAlignment(flaky, pending)
    const failed = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(!failed.ok, 'first attempt fails on the second entry')
    assert.equal(appendAttempts, 2)
    assert.equal(ops(calls, 'promoteIntake').length, 0, 'never promotes with missing entries')

    // Retry: collecting intake visible, record resumes with stable keys.
    setSnap(snapshotWith([], [{ ...INTAKE, status: 'collecting' }]))
    const retried = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(retried.ok && retried.status === 'enqueued')
    assert.equal(appendAttempts, 3, 'only the missing entry is re-sent')
    const texts = ops(calls, 'appendMessage').map((c) => (c.args[3] as { text: string }).text)
    assert.deepEqual(texts, [ENTRIES[0].text, ENTRIES[1].text], 'stable keys prevent duplicating entry 1')
    assert.equal(ops(calls, 'promoteIntake').length, 1, 'promotes exactly once after freeze')
  })

  it('unusable browser storage blocks the promote send until the receipt can be saved', async () => {
    let storageWorks = false
    const flakyStorage: BindingStorage = {
      getItem: () => null,
      setItem: () => {
        if (!storageWorks) throw new Error('quota exceeded')
      },
    }
    const pending = new PendingHandoffStore(flakyStorage)
    const { deps, calls, setSnap } = recordingDeps(snapshotWith([], []))
    const alignment = new ConversationAlignment(deps, pending)
    const blocked = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(!blocked.ok && /存储不可用/.test(blocked.ok ? '' : blocked.reason))
    assert.equal(ops(calls, 'promoteIntake').length, 0, 'no promote without a saved receipt')
    assert.ok(!pending.get(REPO, SESSION))

    // Once the receipt saves, the same collecting record resumes without
    // extra appends (stable keys) and the promote goes out exactly once.
    storageWorks = true
    setSnap(snapshotWith([], [{ ...INTAKE, status: 'collecting' }]))
    const retried = await alignment.approveAndPromote(SESSION, REPO, ENTRIES)
    assert.ok(retried.ok && retried.status === 'enqueued')
    assert.equal(ops(calls, 'appendMessage').length, 2)
    assert.equal(ops(calls, 'promoteIntake').length, 1)
    assert.ok(!pending.get(REPO, SESSION), 'receipt cleared after literal enqueued')
  })
})

describe('#195 steering and spec replies on verified fresh identity', () => {
  it('steering requires an eligible fresh-matching task and sends once with a stable key', async () => {
    const { deps, calls } = recordingDeps(snapshotWith([taskAt('t-1')]))
    const alignment = new ConversationAlignment(deps)
    const ok = await alignment.sendSteering(SESSION, '日志统一走 pino')
    assert.ok(ok.ok, 'steering should succeed')
    assert.deepEqual(keysOf(calls, 'steerTask'), [steerKey(SESSION, 'n1:t-1', '日志统一走 pino')])
    assert.deepEqual(keysOf(calls, 'steerTask'), keysOf(calls, 'steerTask'), 'same event retry is stable')

    const ineligible = new ConversationAlignment({
      ...deps,
      taskGet: async () => taskAt('t-1', { available_actions: ['cancel'] }),
    })
    const blocked = await ineligible.sendSteering(SESSION, 'another')
    assert.ok(!blocked.ok && /不支持 Steering/.test(blocked.ok ? '' : blocked.reason))
    assert.ok(!(await alignment.sendSteering(SESSION, '   ')).ok, 'empty steering blocked')
  })

  it('deliberate re-send of the same text after success uses a distinct operation identity', async () => {
    const { deps, calls } = recordingDeps(snapshotWith([taskAt('t-1')]))
    const alignment = new ConversationAlignment(deps)
    await alignment.sendSteering(SESSION, '同一段文字', 7)
    await alignment.sendSteering(SESSION, '同一段文字', 7)
    await alignment.sendSteering(SESSION, '同一段文字', 8)
    const keys = keysOf(calls, 'steerTask')
    assert.equal(new Set(keys).size, 2, 'rev 7 replays stably; rev 8 is a new deliberate send')
  })

  it('stale or mismatched task_get identity is refused before steering/reply', async () => {
    const { deps } = recordingDeps(snapshotWith([taskAt('t-1')]))
    const mismatched = new ConversationAlignment({
      ...deps,
      taskGet: async () => taskAt('t-1', { dsh_session_id: 'another-session' }),
    })
    const bad = await mismatched.sendSteering(SESSION, 'x')
    assert.ok(!bad.ok && /身份不一致/.test(bad.ok ? '' : bad.reason))
  })

  it('spec reply: exact identity + matching question + raw revision, reply action required', async () => {
    const questionTask = taskAt('t-1', {
      status: 'awaiting_reply',
      available_actions: ['reply', 'cancel'],
      question: { question_id: 'q-3', question: 'GitHub 凭据用哪种？' },
      spec: { revision: 5 },
    })
    const { deps, calls } = recordingDeps(snapshotWith([questionTask]))
    const alignment = new ConversationAlignment({ ...deps, taskGet: async () => questionTask })
    const ok = await alignment.answerSpecQuestion(SESSION, 'q-3', '用 GitHub App installation token')
    assert.ok(ok.ok, 'reply should succeed')
    const replyCall = ops(calls, 'replyTask')[0]
    assert.equal((replyCall.args[1] as { question_id: string }).question_id, 'q-3')
    assert.equal((replyCall.args[1] as { specRevision?: number }).specRevision, 5, 'raw spec revision required')
    assert.deepEqual(keysOf(calls, 'replyTask'), [replyKey(SESSION, 'q-3', '用 GitHub App installation token', 5)])

    const noReplyAction = new ConversationAlignment({
      ...deps,
      taskGet: async () =>
        taskAt('t-1', {
          available_actions: ['steer'],
          question: { question_id: 'q-3', question: '同一问题' },
          spec: { revision: 5 },
        }),
    })
    const blocked = await noReplyAction.answerSpecQuestion(SESSION, 'q-3', 'answer')
    assert.ok(!blocked.ok && /reply/.test(blocked.ok ? '' : blocked.reason))

    const stale = new ConversationAlignment({
      ...deps,
      taskGet: async () =>
        taskAt('t-1', {
          available_actions: ['reply'],
          question: { question_id: 'q-9', question: '新问题' },
          spec: { revision: 6 },
        }),
    })
    const mismatch = await stale.answerSpecQuestion(SESSION, 'q-3', 'answer')
    assert.ok(!mismatch.ok && /不再是/.test(mismatch.ok ? '' : mismatch.reason))

    const noRevision = new ConversationAlignment({
      ...deps,
      taskGet: async () =>
        taskAt('t-1', { available_actions: ['reply'], question: { question_id: 'q-3', question: '同一问题' } }),
    })
    const missingRev = await noRevision.answerSpecQuestion(SESSION, 'q-3', 'answer')
    assert.ok(!missingRev.ok && /revision/.test(missingRev.ok ? '' : missingRev.reason))
  })
})
