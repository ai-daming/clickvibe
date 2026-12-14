import { describe, expect, it } from 'vitest'

import { type ApiFailure, MAX_DIAGNOSTIC_CHARS } from '@/lib/api-error'
import {
  activeRunCount,
  actorTurnTotals,
  buildActionRequest,
  buildActorForest,
  type ControlSnapshot,
  describeActionFailure,
  describeActionRecovery,
  describeActorTotals,
  describePendingEffect,
  describeRun,
  describeTurnDuration,
  effectAllowsResolveUnmerged,
  effectAllowsResume,
  formatDuration,
  formatTimestamp,
  formatTokenCount,
  formatTokens,
  heldRetryMatches,
  humanizeTaskState,
  isAmbiguousFailure,
  latestActorRunId,
  matchTaskEvent,
  type PlannedAction,
  parsePendingEffect,
  planTaskActions,
  resolveAttempt,
  retryGuardFromSnapshot,
  runIsActive,
  selectRunId,
  stateBadgeLabel,
  stripLegacyDiagnostic,
  type TaskActor,
  type TaskRun,
  taskStateTone,
  toControlSnapshot,
  validateActionText,
} from './task-detail-model'

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

function snapshot(overrides: Partial<ControlSnapshot> = {}): ControlSnapshot {
  return {
    task: { id: 't-1', state: 'running', revision: 7, pending_effect: '', reviewed_sha: '' },
    attention: null,
    activeRuns: 0,
    ...overrides,
  }
}

function withTask(task: Partial<ControlSnapshot['task']>, base: ControlSnapshot = snapshot()): ControlSnapshot {
  return { ...base, task: { ...base.task, ...task } }
}

function withAttention(attention: ControlSnapshot['attention'], base: ControlSnapshot = snapshot()): ControlSnapshot {
  return { ...base, attention }
}

function attention(kind = 'needs_input', revision = 7, id = 42): NonNullable<ControlSnapshot['attention']> {
  return { id, task_id: 't-1', kind, revision, status: 'open' }
}

/** Producer-shaped overlay of a parked wait (store.ExternalWait JSON). */
const EXTERNAL_WAIT = {
  phase: 'review',
  class: 'waitable',
  reason: 'review wait: transient reviewer outage',
  attempts: 2,
  first_failed_at: '2026-02-10T09:00:00Z',
  next_attempt_at: '2026-02-10T09:05:00Z',
}

function planMap(state: ControlSnapshot): Map<string, PlannedAction> {
  return new Map(planTaskActions(state).map((action) => [action.id, action]))
}

function run(overrides: Partial<TaskRun> = {}): TaskRun {
  return {
    id: 1,
    task_id: 't-1',
    status: 'done',
    backend: 'codex',
    model: 'gpt',
    session_id: 's',
    pid: 0,
    attempt: 1,
    target_files: [],
    changed_files: [],
    tokens_in: 0,
    tokens_out: 0,
    duration_ms: 0,
    started_at: '2026-02-10T08:00:00Z',
    ...overrides,
  }
}

// ---------------------------------------------------------------------------
// Pending-effect journal parsing (mirrors reconcile.Parse)
// ---------------------------------------------------------------------------

describe('parsePendingEffect', () => {
  it('treats the empty record as no effect', () => {
    expect(parsePendingEffect('')).toEqual({ kind: '', identity: '' })
  })

  it('parses every known kind with its identity', () => {
    for (const kind of ['push', 'create_pr', 'update_pr_body', 'merge', 'verify_merge', 'close_issue']) {
      expect(parsePendingEffect(`${kind}:abc-123`)).toEqual({ kind, identity: 'abc-123' })
    }
  })

  it('splits on the first colon only', () => {
    expect(parsePendingEffect('push:a:b:c')).toEqual({ kind: 'push', identity: 'a:b:c' })
  })

  it('marks malformed records invalid: no colon, blank identity, unknown kind', () => {
    expect(parsePendingEffect('nocolon').kind).toBe('invalid')
    expect(parsePendingEffect('merge:').kind).toBe('invalid')
    expect(parsePendingEffect('merge:   ').kind).toBe('invalid')
    expect(parsePendingEffect('mergex:abc').kind).toBe('invalid')
    expect(parsePendingEffect(':abc').kind).toBe('invalid')
  })
})

describe('effect capability helpers (mirrors reconcile.Effect)', () => {
  it.each([
    ['', true],
    ['push:x', true],
    ['merge:x', true],
    ['invalid', false],
  ])('resume allowed for %j → %j', (record, allowed) => {
    expect(effectAllowsResume(parsePendingEffect(record))).toBe(allowed)
  })

  it.each([
    ['merge:x', true],
    ['push:x', false],
    ['verify_merge:x', false],
    ['', false],
    ['invalid', false],
  ])('resolve unmerged only for merge: %j → %j', (record, allowed) => {
    expect(effectAllowsResolveUnmerged(parsePendingEffect(record))).toBe(allowed)
  })

  it('describes known kinds and invalid records', () => {
    expect(describePendingEffect(parsePendingEffect(''))).toBe('')
    expect(describePendingEffect(parsePendingEffect('push:abc'))).toBe('Push pending: abc')
    expect(describePendingEffect(parsePendingEffect('update_pr_body:9'))).toBe('Update PR body pending: 9')
    expect(describePendingEffect(parsePendingEffect('update_github_metadata:9'))).toBe(
      'Update GitHub metadata pending: 9',
    )
    expect(describePendingEffect(parsePendingEffect('weird:x'))).toContain('Unknown pending operation')
  })
})

// ---------------------------------------------------------------------------
// Control policy table (mirrors hitl.Apply)
// ---------------------------------------------------------------------------

describe('planTaskActions state/effect table', () => {
  it('needs_input: reply + attention-bound cancel, both requiring the open needs_input attention', () => {
    const bound = withTask({ state: 'needs_input' }, withAttention(attention('needs_input')))
    const plan = planMap(bound)
    expect([...plan.keys()].sort()).toEqual(['cancel', 'reply'])
    expect(plan.get('reply')?.enabled).toBe(true)
    expect(plan.get('reply')?.endpoint).toBe('reply')
    expect(plan.get('reply')?.requiresText).toBe(true)
    expect(plan.get('reply')?.binding).toBe(true)
    expect(plan.get('cancel')?.enabled).toBe(true)
    expect(plan.get('cancel')?.binding).toBe(true)

    const missing = withTask({ state: 'needs_input' })
    const none = planMap(missing)
    expect(none.get('reply')?.enabled).toBe(false)
    expect(none.get('cancel')?.enabled).toBe(false)
    expect(none.get('reply')?.disabledReason).toBeTruthy()

    const wrongKind = withTask({ state: 'needs_input' }, withAttention(attention('ready_to_merge')))
    expect(planMap(wrongKind).get('reply')?.enabled).toBe(false)
  })

  it('ready_to_merge: rework reply + approve_merge only with reviewed_sha + cancel', () => {
    const base = withTask(
      { state: 'ready_to_merge', reviewed_sha: 'abc1234' },
      withAttention(attention('ready_to_merge')),
    )
    const plan = planMap(base)
    expect([...plan.keys()].sort()).toEqual(['approve_merge', 'cancel', 'reply'])
    expect(plan.get('approve_merge')?.enabled).toBe(true)
    expect(plan.get('approve_merge')?.endpoint).toBe('approve_merge')

    const noSha = planMap(
      withTask({ state: 'ready_to_merge', reviewed_sha: '' }, withAttention(attention('ready_to_merge'))),
    )
    expect(noSha.get('approve_merge')?.enabled).toBe(false)
    expect(noSha.get('approve_merge')?.disabledReason).toContain('reviewed SHA')
    expect(noSha.get('reply')?.enabled).toBe(true)

    const missing = planMap(withTask({ state: 'ready_to_merge', reviewed_sha: 'abc' }))
    expect(missing.get('approve_merge')?.enabled).toBe(false)
    expect(missing.get('cancel')?.enabled).toBe(false)
  })

  it('running: reply + ordinary cancel without pending effect only', () => {
    const clean = planMap(withTask({ state: 'running' }))
    expect([...clean.keys()].sort()).toEqual(['cancel', 'reply'])
    expect(clean.get('reply')?.enabled).toBe(true)
    expect(clean.get('reply')?.endpoint).toBe('reply')
    expect(clean.get('reply')?.requiresText).toBe(true)
    expect(clean.get('reply')?.binding).toBe(false)
    expect(clean.get('cancel')?.enabled).toBe(true)
    expect(clean.get('cancel')?.binding).toBe(false)

    const journaled = planMap(withTask({ state: 'running', pending_effect: 'push:abc' }))
    expect(journaled.get('cancel')?.enabled).toBe(false)
    expect(journaled.get('cancel')?.disabledReason).toContain('pending')
    expect(journaled.get('reply')?.enabled).toBe(true)
  })

  it('reviewing: reply only, no cancel', () => {
    const plan = planMap(withTask({ state: 'reviewing' }))
    expect([...plan.keys()]).toEqual(['reply'])
  })

  it('queued and waiting_deps: ordinary cancel only, blocked by a pending effect', () => {
    for (const state of ['queued', 'waiting_deps'] as const) {
      expect([...planMap(withTask({ state })).keys()]).toEqual(['cancel'])
      const journaled = planMap(withTask({ state, pending_effect: 'merge:x' }))
      expect(journaled.get('cancel')?.enabled).toBe(false)
    }
  })

  it('a genuine queued external wait lifts the journal guard on cancel exactly like the daemon', () => {
    // hitl.Apply's Cancel case (external_wait_cancel_test.go:
    // TestCancelExternalWaitWithUncertainJournal): the parked overlay on the
    // queued row is the client-visible genuine-wait shape, so the cancel
    // stays enabled and the journal rides to the terminal state as evidence.
    const waiting = { ...EXTERNAL_WAIT, phase: 'push' }
    const journaled = planMap(withTask({ state: 'queued', pending_effect: 'push:abc', external_wait: waiting }))
    expect(journaled.get('cancel')?.enabled).toBe(true)
    expect(journaled.get('cancel')?.binding).toBe(false)
    // The lift also holds for an invalid journal record: the daemon's guard
    // keys on PendingEffect != "" without consulting the record's validity.
    const invalid = planMap(withTask({ state: 'queued', pending_effect: 'nocolon', external_wait: waiting }))
    expect(invalid.get('cancel')?.enabled).toBe(true)
  })

  it('the wait-lift never widens: waiting_deps or overlay-less journals keep the conflict', () => {
    // hitl.externalWaitWaiting requires state==queued: waiting_deps keeps
    // the plain guard even with an overlay (a shape admission never parks).
    const deps = planMap(withTask({ state: 'waiting_deps', pending_effect: 'push:abc', external_wait: EXTERNAL_WAIT }))
    expect(deps.get('cancel')?.enabled).toBe(false)
    expect(deps.get('cancel')?.disabledReason).toContain('pending')
    // TestCancelJournalGuardKeepsNonWaitingShapes: queued + journal without
    // the overlay conflicts — ordinary queued behavior stays in force.
    const overlayless = planMap(withTask({ state: 'queued', pending_effect: 'push:abc' }))
    expect(overlayless.get('cancel')?.enabled).toBe(false)
    expect(overlayless.get('cancel')?.disabledReason).toContain('pending')
  })

  it('merging, merged and cancelled offer no writes at all', () => {
    for (const state of ['merging', 'merged', 'cancelled'] as const) {
      expect(planTaskActions(withTask({ state }))).toEqual([])
    }
  })

  interface ReconcileExpectation {
    resume: boolean
    /** true/false = present and enabled/disabled; 'absent' = control not rendered at all. */
    resolve: boolean | 'absent'
    cancel: boolean
  }

  const RECONCILE_TABLE: Array<
    [string, NonNullable<ControlSnapshot['attention']> | null, 0 | 1, ReconcileExpectation]
  > = [
    // effect, attention, activeRuns, expectations
    ['', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['push:abc', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['create_pr:abc', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['update_pr_body:abc', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['merge:abc', attention('reconcile_required'), 0, { resume: true, resolve: true, cancel: true }],
    ['merge:abc', attention('reconcile_required', 99), 0, { resume: true, resolve: true, cancel: true }],
    ['verify_merge:abc', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['close_issue:abc', attention('reconcile_required'), 0, { resume: true, resolve: 'absent', cancel: true }],
    ['bogus:abc', attention('reconcile_required'), 0, { resume: false, resolve: 'absent', cancel: true }],
    ['push:abc', null, 0, { resume: false, resolve: 'absent', cancel: false }],
    ['push:abc', attention('needs_input'), 0, { resume: false, resolve: 'absent', cancel: false }],
    ['push:abc', attention('reconcile_required'), 1, { resume: false, resolve: 'absent', cancel: false }],
    ['merge:abc', attention('reconcile_required'), 1, { resume: false, resolve: false, cancel: false }],
  ]

  it.each(RECONCILE_TABLE)('reconcile %j attention=%j runs=%j', (effect, att, activeRuns, expected) => {
    const state = withTask({ state: 'reconcile', pending_effect: effect }, withAttention(att, snapshot({ activeRuns })))
    const plan = planMap(state)
    const resume = plan.get('resume')
    const resolve = plan.get('resolve_unmerged')
    const cancel = plan.get('cancel')
    expect(resume?.enabled).toBe(expected.resume)
    // No confirm variant is ever planned: plain resume verifies and, for the
    // journaled delivery writes, continues delivery itself.
    expect(plan.has('resume_confirm')).toBe(false)
    expect(resolve === undefined).toBe(expected.resolve === 'absent')
    if (resolve !== undefined) expect(resolve.enabled).toBe(expected.resolve)
    expect(cancel?.enabled).toBe(expected.cancel)
    for (const action of [resume, resolve, cancel]) {
      if (action !== undefined) expect(action.binding).toBe(true)
    }
  })

  it('resume hints mirror the daemon contract per journaled kind', () => {
    const planFor = (effect: string) =>
      planMap(withTask({ state: 'reconcile', pending_effect: effect }, withAttention(attention('reconcile_required'))))
    for (const delivery of ['push:x', 'create_pr:x', 'update_pr_body:x', 'update_github_metadata:x']) {
      expect(planFor(delivery).get('resume')?.hint).toBe(
        'Checks the recorded result and continues delivery when the checks pass.',
      )
    }
    expect(planFor('merge:x').get('resume')?.hint).toBe('Verifies the recorded merge result on GitHub.')
    expect(planFor('merge:x').get('resume')?.hint).not.toContain('replays')
    expect(planFor('verify_merge:x').get('resume')?.hint).toContain('finishes delivery')
    expect(planFor('close_issue:x').get('resume')?.hint).toContain('source-issue closure')
    // No hint anywhere advertises the retired confirm literal or a read-only
    // resume: plain resume verifies and continues delivery itself.
    for (const effect of [
      'push:x',
      'create_pr:x',
      'update_pr_body:x',
      'update_github_metadata:x',
      'merge:x',
      'verify_merge:x',
      'close_issue:x',
    ]) {
      const plan = planFor(effect)
      for (const action of plan.values()) {
        expect(action.hint).not.toContain('--confirm')
        expect(action.hint).not.toContain('read-back')
      }
    }
  })

  it('resolve_unmerged renders on merge journals only with the still-open + unlanded-merge hint', () => {
    const resolve = planMap(
      withTask({ state: 'reconcile', pending_effect: 'merge:x' }, withAttention(attention('reconcile_required'))),
    ).get('resolve_unmerged')!
    expect(resolve.hint).toContain('matching PR is still open')
    expect(resolve.hint).toContain('merge did not land')
    // The daemon checks the merge outcome itself: the hint never claims a
    // prior plain resume is required.
    expect(resolve.hint).not.toContain('resume')
    // Delivery and inspection journals never render the control at all.
    for (const effect of [
      'push:x',
      'create_pr:x',
      'update_pr_body:x',
      'update_github_metadata:x',
      'verify_merge:x',
      'close_issue:x',
      '',
    ]) {
      const plan = planMap(
        withTask({ state: 'reconcile', pending_effect: effect }, withAttention(attention('reconcile_required'))),
      )
      expect(plan.has('resolve_unmerged')).toBe(false)
    }
  })

  it('reconcile cancel disables on active runs and missing attention with actionable reasons', () => {
    const withRuns = planMap(
      withTask(
        { state: 'reconcile', pending_effect: 'merge:x' },
        withAttention(attention('reconcile_required'), snapshot({ activeRuns: 1 })),
      ),
    )
    expect(withRuns.get('cancel')?.disabledReason).toContain('reconciled')
    expect(withRuns.get('resume')?.disabledReason).toContain('reconciled')
    expect(withRuns.get('resolve_unmerged')?.disabledReason).toContain('reconciled')
    const noAttention = planMap(withTask({ state: 'reconcile' }))
    expect(noAttention.get('cancel')?.disabledReason).toContain('attention')
    // Delivery journals never render a resolve_unmerged control at all.
    const push = planMap(
      withTask({ state: 'reconcile', pending_effect: 'push:x' }, withAttention(attention('reconcile_required'))),
    )
    expect(push.has('resolve_unmerged')).toBe(false)
  })

  it('treats a non-open or foreign attention as not live for binding actions', () => {
    const resolved = planMap(withTask({ state: 'needs_input' }, withAttention({ ...attention(), status: 'resolved' })))
    expect(resolved.get('reply')?.enabled).toBe(false)
    expect(resolved.get('reply')?.disabledReason).toContain('no longer open')

    const foreign = planMap(withTask({ state: 'needs_input' }, withAttention({ ...attention(), task_id: 't-other' })))
    expect(foreign.get('cancel')?.enabled).toBe(false)
    expect(foreign.get('cancel')?.disabledReason).toContain('no longer open')
  })
})

// ---------------------------------------------------------------------------
// Continue on merged partial deliveries (hitl.Apply's Continue case)
// ---------------------------------------------------------------------------

describe('planTaskActions continue on merged partial deliveries (issue #478 second half)', () => {
  const PARTIAL = { turn_id: 12, deferred: ['真实机构验收'], remaining: '- [ ] 剩余验收事项' }

  it('offers continue exactly for a merged task carrying the partial-delivery record', () => {
    const plan = planMap(withTask({ state: 'merged', partial_delivery: PARTIAL }))
    expect([...plan.keys()]).toEqual(['continue'])
    const action = plan.get('continue')!
    expect(action.endpoint).toBe('continue')
    expect(action.enabled).toBe(true)
    expect(action.disabledReason).toBeNull()
    expect(action.binding).toBe(false)
    expect(action.requiresText).toBe(false)
    expect(action.hint).toContain('same Issue')
    expect(action.hint).toContain('every declared evidence required again')
  })

  it('offers continue for no other state, even with the record present', () => {
    for (const state of [
      'waiting_deps',
      'queued',
      'running',
      'needs_input',
      'reviewing',
      'ready_to_merge',
      'merging',
      'reconcile',
      'cancelled',
    ] as const) {
      const ids = planTaskActions(withTask({ state, partial_delivery: PARTIAL })).map((action) => action.id)
      expect(ids).not.toContain('continue')
    }
    // A merged task without the record accepts no writes at all.
    expect(planTaskActions(withTask({ state: 'merged' }))).toEqual([])
  })

  it('builds the empty-body unbound request through the ordinary byte-stable path', () => {
    const state = withTask({ state: 'merged', partial_delivery: PARTIAL })
    const action = planMap(state).get('continue')!
    expect(buildActionRequest(action, state, 'ignored text')).toEqual({ endpoint: 'continue', body: '{}' })
  })
})

// ---------------------------------------------------------------------------
// Request building
// ---------------------------------------------------------------------------

describe('buildActionRequest', () => {
  const needsInput = withTask({ state: 'needs_input' }, withAttention(attention('needs_input', 11, 42)))

  it('reply sends text plus the live attention id and attention revision', () => {
    const reply = planMap(needsInput).get('reply')!
    const request = buildActionRequest(reply, needsInput, '  ship it  ')
    expect(request.endpoint).toBe('reply')
    expect(JSON.parse(request.body)).toEqual({ attention_id: 42, revision: 11, text: 'ship it' })
  })

  it('running reply sends text without attention binding', () => {
    const steer = planMap(withTask({ state: 'running', revision: 7 })).get('reply')!
    const request = buildActionRequest(steer, withTask({ state: 'running' }), 'focus on tests')
    expect(request.endpoint).toBe('reply')
    expect(JSON.parse(request.body)).toEqual({ text: 'focus on tests' })
  })

  it('approve_merge binds to the attention', () => {
    const state = withTask(
      { state: 'ready_to_merge', reviewed_sha: 'abc' },
      withAttention(attention('ready_to_merge', 4, 9)),
    )
    const approve = planMap(state).get('approve_merge')!
    expect(JSON.parse(buildActionRequest(approve, state, '').body)).toEqual({ attention_id: 9, revision: 4 })
  })

  it('plain resume binds to the attention without any text', () => {
    const state = withTask(
      { state: 'reconcile', pending_effect: 'merge:x' },
      withAttention(attention('reconcile_required', 3, 5)),
    )
    const resume = planMap(state).get('resume')!
    const request = buildActionRequest(resume, state, 'ignored')
    expect(request.endpoint).toBe('resume')
    expect(JSON.parse(request.body)).toEqual({ attention_id: 5, revision: 3 })
  })

  it('delivery-write plain resume also binds to the attention without any text', () => {
    const state = withTask(
      { state: 'reconcile', pending_effect: 'push:x' },
      withAttention(attention('reconcile_required', 7, 5)),
    )
    const resume = planMap(state).get('resume')!
    const request = buildActionRequest(resume, state, '  ')
    expect(request.endpoint).toBe('resume')
    expect(JSON.parse(request.body)).toEqual({ attention_id: 5, revision: 7 })
  })

  it('resolve_unmerged binds without text', () => {
    const state = withTask(
      { state: 'reconcile', pending_effect: 'merge:x' },
      withAttention(attention('reconcile_required', 6, 8)),
    )
    const resolve = planMap(state).get('resolve_unmerged')!
    expect(JSON.parse(buildActionRequest(resolve, state, '').body)).toEqual({ attention_id: 8, revision: 6 })
  })

  it('attention-bound cancel binds; ordinary cancel sends NEITHER revision NOR attention_id', () => {
    const cancelBound = planMap(needsInput).get('cancel')!
    expect(JSON.parse(buildActionRequest(cancelBound, needsInput, '').body)).toEqual({ attention_id: 42, revision: 11 })

    const ordinary = withTask({ state: 'queued' })
    const cancel = planMap(ordinary).get('cancel')!
    const request = buildActionRequest(cancel, ordinary, '')
    expect(request.endpoint).toBe('cancel')
    expect(request.body).toBe('{}')
  })

  it('serializes the same intent to byte-identical bodies (idempotent replays)', () => {
    const reply = planMap(needsInput).get('reply')!
    expect(buildActionRequest(reply, needsInput, 'hi').body).toBe(buildActionRequest(reply, needsInput, 'hi').body)
  })

  it('rejects invalid text before anything reaches the wire', () => {
    const reply = planMap(needsInput).get('reply')!
    expect(() => buildActionRequest(reply, needsInput, '   ')).toThrow()
  })
})

describe('validateActionText', () => {
  it('requires non-empty trimmed text for text actions', () => {
    const steer = planMap(withTask({ state: 'running' })).get('reply')!
    expect(validateActionText(steer, '   ')).toEqual({ ok: false, reason: expect.stringContaining('non-empty') })
    expect(validateActionText(steer, ' hi ')).toEqual({ ok: true, value: 'hi' })
  })

  it('ignores text on immediate actions', () => {
    const cancel = planMap(withTask({ state: 'queued' })).get('cancel')!
    expect(validateActionText(cancel, '')).toEqual({ ok: true, value: '' })
  })
})

// ---------------------------------------------------------------------------
// SSE matching by payload
// ---------------------------------------------------------------------------

describe('matchTaskEvent', () => {
  const taskId = 't-abc'

  it('matches task.updated by payload id', () => {
    expect(
      matchTaskEvent({ event: 'task.updated', data: JSON.stringify({ id: taskId, state: 'running' }) }, taskId),
    ).toBe('detail+actors')
    expect(matchTaskEvent({ event: 'task.updated', data: JSON.stringify({ id: 'other' }) }, taskId)).toBeNull()
  })

  it('matches attention.changed by payload task_id', () => {
    expect(
      matchTaskEvent(
        { event: 'attention.changed', data: JSON.stringify({ task_id: taskId, kind: 'needs_input' }) },
        taskId,
      ),
    ).toBe('detail')
    expect(
      matchTaskEvent({ event: 'attention.changed', data: JSON.stringify({ task_id: 'other' }) }, taskId),
    ).toBeNull()
  })

  it.each(['run.started', 'run.resumed', 'run.finished'])('matches %s by payload task_id for both queries', (event) => {
    expect(matchTaskEvent({ event, data: JSON.stringify({ task_id: taskId, run_id: 3 }) }, taskId)).toBe(
      'detail+actors',
    )
    expect(matchTaskEvent({ event, data: JSON.stringify({ task_id: 'other' }) }, taskId)).toBeNull()
  })

  it('never refreshes on run.progress even for this task (log progress)', () => {
    expect(
      matchTaskEvent(
        { event: 'run.progress', data: JSON.stringify({ task_id: taskId, run_id: 3, type: 'bash' }) },
        taskId,
      ),
    ).toBeNull()
  })

  it('returns before parsing for log progress and unrelated events (early-out on event type)', () => {
    // Even deliberately malformed payloads on skipped event types must be
    // ignored via the type check alone.
    expect(matchTaskEvent({ event: 'run.progress', data: '{not json' }, taskId)).toBeNull()
    expect(matchTaskEvent({ event: 'node.heartbeat', data: '{not json' }, taskId)).toBeNull()
  })

  it('ignores node heartbeat and unknown events', () => {
    expect(matchTaskEvent({ event: 'node.heartbeat', data: JSON.stringify({ ts: 1 }) }, taskId)).toBeNull()
    expect(matchTaskEvent({ event: 'something.else', data: JSON.stringify({ task_id: taskId }) }, taskId)).toBeNull()
  })

  it('survives malformed or empty payloads', () => {
    expect(matchTaskEvent({ event: 'run.started', data: 'not json' }, taskId)).toBeNull()
    expect(matchTaskEvent({ event: 'run.started', data: '' }, taskId)).toBeNull()
    expect(matchTaskEvent({ event: 'run.started', data: '"just a string"' }, taskId)).toBeNull()
    expect(matchTaskEvent({ event: 'run.started', data: JSON.stringify({}) }, taskId)).toBeNull()
  })
})

// ---------------------------------------------------------------------------
// Run selection over the shared runs namespace
// ---------------------------------------------------------------------------

describe('selectRunId and activeRunCount', () => {
  const runs = [
    run({ id: 3, status: 'done' }),
    run({ id: 9, status: 'interrupted', actor_id: 'a-1' }),
    run({ id: 12, status: 'running' }),
  ]

  it('keeps a still-present selection through refreshes (legacy ids included)', () => {
    expect(selectRunId(runs, 9)).toBe(9)
    expect(selectRunId(runs, 12)).toBe(12)
  })

  it('falls back to the newest run when the selection vanished', () => {
    expect(selectRunId(runs, 4)).toBe(12)
    expect(selectRunId(runs, null)).toBe(12)
  })

  it('returns null without runs', () => {
    expect(selectRunId([], 3)).toBeNull()
  })

  it('counts active runs with store semantics (starting/running only)', () => {
    expect(activeRunCount(runs)).toBe(1)
    expect(activeRunCount([run({ status: 'starting' }), run({ status: 'running' }), run({ status: 'aborted' })])).toBe(
      2,
    )
    expect(activeRunCount([])).toBe(0)
  })

  it('toControlSnapshot derives activeRuns and bindings', () => {
    const detail = {
      id: 't-1',
      state: 'reconcile',
      revision: 7,
      pending_effect: 'push:x',
      reviewed_sha: 'abc',
      attention: attention('reconcile_required'),
      runs,
    }
    const control = toControlSnapshot(detail)
    expect(control.task.pending_effect).toBe('push:x')
    expect(control.task.reviewed_sha).toBe('abc')
    expect(control.activeRuns).toBe(1)
    expect(control.attention?.id).toBe(42)
    // The overlay rides onto the policy snapshot so the plan can mirror the
    // daemon's wait-lifted cancel guard; absent stays absent.
    expect(control.task.external_wait).toBeUndefined()
    const waiting = toControlSnapshot({ ...detail, state: 'queued', external_wait: EXTERNAL_WAIT })
    expect(waiting.task.external_wait).toEqual(EXTERNAL_WAIT)
  })
})

// ---------------------------------------------------------------------------
// Actor → turn association over the shared run ID namespace
// ---------------------------------------------------------------------------

describe('latestActorRunId', () => {
  const runs = [
    run({ id: 3, status: 'done', actor_id: '' }),
    run({ id: 9, status: 'interrupted', actor_id: 'a-1' }),
    run({ id: 12, status: 'done' }), // task run without an actor_id field
    run({ id: 15, status: 'done', actor_id: 'a-1' }),
    run({ id: 20, status: 'running', actor_id: 'a-2' }),
  ]

  it('associates an actor with its newest turn by actor_id, never by position', () => {
    expect(latestActorRunId(runs, 'a-1')).toBe(15)
    expect(latestActorRunId(runs, 'a-2')).toBe(20)
  })

  it('ignores task runs with empty or absent actor_id', () => {
    expect(latestActorRunId(runs, '')).toBeNull()
  })

  it('returns null for an unknown actor or empty run list', () => {
    expect(latestActorRunId(runs, 'a-9')).toBeNull()
    expect(latestActorRunId([], 'a-1')).toBeNull()
  })

  it('finds a single turn regardless of list order', () => {
    const reversed = [...runs].reverse()
    expect(latestActorRunId(reversed, 'a-1')).toBe(15)
  })
})

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

describe('formatting helpers', () => {
  it.each([
    [0, '0ms'],
    [750, '750ms'],
    [999, '999ms'],
    [1000, '1.0s'],
    [12_400, '12.4s'],
    [61_000, '1m 01s'],
    [252_000, '4m 12s'],
    [3_600_000, '1h 00m'],
    [3_661_000, '1h 01m'],
    [176_400_000, '2d 01h'],
    [-5, '—'],
  ])('formats duration %i → %s', (ms, expected) => {
    expect(formatDuration(ms)).toBe(expected)
  })

  it.each([
    [0, '0'],
    [999, '999'],
    [1000, '1.0k'],
    [12_345, '12k'],
    [123_456, '123k'],
    [1_234_567, '1.2m'],
  ])('formats token counts %i → %s', (count, expected) => {
    expect(formatTokenCount(count)).toBe(expected)
  })

  it('renders missing or non-finite token counts as —', () => {
    expect(formatTokenCount(Number.NaN)).toBe('—')
    expect(formatTokenCount(Number.POSITIVE_INFINITY)).toBe('—')
    expect(formatTokens(Number.NaN, 340)).toBe('— in / 340 out')
    expect(formatTokens(1200, Number.NaN)).toBe('1.2k in / — out')
  })

  it('formats token pairs', () => {
    expect(formatTokens(1200, 340)).toBe('1.2k in / 340 out')
    expect(formatTokens(0, 0)).toBe('0 in / 0 out')
  })

  it('formats UTC timestamps deterministically and hides zero times', () => {
    expect(formatTimestamp('2026-02-10T09:30:07.123456Z')).toBe('2026-02-10 09:30 UTC')
    expect(formatTimestamp('0001-01-01T00:00:00Z')).toBe('—')
    expect(formatTimestamp('')).toBe('—')
  })

  it('describes runs for selectors', () => {
    expect(describeRun(run({ id: 12, role: 'reviewer', status: 'running' }))).toBe('#12 · reviewer · running')
    expect(describeRun(run({ id: 3, role: '', stage: 'wave', status: 'done' }))).toBe('#3 · wave · done')
  })

  it('humanizes states and tones', () => {
    expect(humanizeTaskState('needs_input')).toBe('Needs input')
    expect(humanizeTaskState('waiting_deps')).toBe('Waiting for dependencies')
    expect(taskStateTone('reconcile')).toBe('attention')
    expect(taskStateTone('merged')).toBe('done')
    expect(taskStateTone('cancelled')).toBe('cancelled')
    expect(taskStateTone('mystery')).toBe('unknown')
  })
})

describe('stateBadgeLabel (partial delivery, issue #478)', () => {
  it('labels a merged task carrying the record as a merged partial delivery, never plain Merged', () => {
    expect(stateBadgeLabel('merged', { turn_id: 12 })).toBe('Merged · 部分交付')
    expect(
      stateBadgeLabel('merged', {
        turn_id: 12,
        deferred: ['真实机构验收'],
        remaining: '- [ ] 真实第二家机构全链路端到端验收',
      }),
    ).toBe('Merged · 部分交付')
  })

  it('keeps the ordinary labels for a merged task without the record and non-merged states', () => {
    expect(stateBadgeLabel('merged', undefined)).toBe('Merged')
    expect(stateBadgeLabel('ready_to_merge', { turn_id: 3 })).toBe('Ready to merge')
    expect(stateBadgeLabel('needs_input', { turn_id: 3, deferred: ['真实机构验收'] })).toBe('Needs input')
    expect(stateBadgeLabel('cancelled', { turn_id: 3 })).toBe('Cancelled')
  })
})

// ---------------------------------------------------------------------------
// Failure diagnostics + ambiguous retry guard
// ---------------------------------------------------------------------------

describe('isAmbiguousFailure', () => {
  it.each([
    [{ kind: 'network', cause: 'x' }, true],
    [{ kind: 'malformed', status: 200, message: 'x' }, true],
    [{ kind: 'malformed', status: 500, message: 'x' }, true],
    [{ kind: 'malformed', status: 400, message: 'x' }, false],
    [{ kind: 'malformed', status: 409, message: 'x' }, false],
    [{ kind: 'server', status: 500, code: 'internal_error', message: 'x' }, true],
    [{ kind: 'server', status: 409, code: 'conflict', message: 'x' }, false],
    [{ kind: 'server', status: 400, code: 'invalid_request', message: 'x' }, false],
    [{ kind: 'unauthorized' }, false],
  ])('classifies %j → %j', (failure, expected) => {
    expect(isAmbiguousFailure(failure as ApiFailure)).toBe(expected)
  })
})

describe('heldRetryMatches guard', () => {
  const state = withTask(
    { state: 'reconcile', pending_effect: 'push:abc', revision: 7 },
    withAttention(attention('reconcile_required', 7, 42)),
  )
  const guard = retryGuardFromSnapshot(state)

  it('captures task state, revision, attention id/revision/kind/status and pending effect', () => {
    expect(guard).toEqual({
      taskId: 't-1',
      state: 'reconcile',
      revision: 7,
      attentionId: 42,
      attentionRevision: 7,
      attentionKind: 'reconcile_required',
      attentionStatus: 'open',
      pendingEffect: 'push:abc',
    })
    expect(retryGuardFromSnapshot(withTask({ state: 'queued' }))).toEqual({
      taskId: 't-1',
      state: 'queued',
      revision: 7,
      attentionId: null,
      attentionRevision: null,
      attentionKind: null,
      attentionStatus: null,
      pendingEffect: '',
    })
  })

  const held = { key: 'key-1', endpoint: 'resume' as const, body: '{}', text: '', guard }

  it('matches the same endpoint with an unchanged snapshot', () => {
    expect(heldRetryMatches(held, 'resume', state)).toBe(true)
  })

  it('rejects a different endpoint', () => {
    expect(heldRetryMatches(held, 'cancel', state)).toBe(false)
  })

  it.each([
    ['task state changed', withTask({ state: 'merging' }, state)],
    ['task revision changed', withTask({ revision: 8 }, state)],
    ['attention id changed', withAttention(attention('reconcile_required', 7, 43), state)],
    ['attention revision changed', withAttention(attention('reconcile_required', 8, 42), state)],
    ['attention kind changed', withAttention(attention('needs_input', 7, 42), state)],
    [
      'attention status changed',
      withAttention({ ...attention('reconcile_required', 7, 42), status: 'resolved' }, state),
    ],
    ['pending effect changed', withTask({ pending_effect: 'merge:abc' }, state)],
    ['attention cleared', withAttention(null, state)],
  ])('rejects when %s', (_name, changed) => {
    expect(heldRetryMatches(held, 'resume', changed)).toBe(false)
  })
})

describe('describeActionFailure', () => {
  it('frames 409 as a definitive conflict with refresh guidance and the redacted cause, without unconditional retry guidance', () => {
    const text = describeActionFailure('Send reply', {
      kind: 'server',
      status: 409,
      code: 'conflict',
      message: 'state or configuration changed',
    })
    expect(text).toContain('Send reply')
    expect(text).toContain('HTTP 409 conflict')
    expect(text).toContain('state or configuration changed')
    expect(text).toContain('refresh')
    expect(text).not.toContain('retry')
    expect(text).not.toContain('Idempotency-Key')
  })

  it('reports the unknown 500 outcome and leaves retry guidance to snapshot recovery', () => {
    const text = describeActionFailure('Approve merge', {
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: 'internal error',
    })
    expect(text).toContain('HTTP 500 internal_error')
    expect(text).not.toContain('Idempotency-Key')
    expect(text).toContain('unknown')
  })

  it('frames network failures with the bounded cause, never claiming the daemon missed the write', () => {
    const text = describeActionFailure('Cancel task', { kind: 'network', cause: 'timed out after 10s' })
    expect(text).toContain('could not be confirmed')
    expect(text).toContain('timed out after 10s')
    expect(text).toContain('unknown')
    expect(text).not.toContain('Idempotency-Key')
    expect(text).not.toContain('did not reach')
    expect(text).not.toContain('was not applied')
  })

  it('reports the unknown outcome when the success envelope is unreadable', () => {
    const text = describeActionFailure('Resume', {
      kind: 'malformed',
      status: 200,
      message: 'Expected a JSON task envelope.',
    })
    expect(text).toContain('unreadable')
    expect(text).toContain('outcome is unknown')
    expect(text).not.toContain('Idempotency-Key')
  })

  it('handles the session-expired case', () => {
    const text = describeActionFailure('Send steering', { kind: 'unauthorized' })
    expect(text).toContain('Sign in')
  })

  it('stays single-line and bounded even for hostile causes', () => {
    const text = describeActionFailure('Send reply', {
      kind: 'server',
      status: 500,
      code: 'internal_error',
      message: `boom\nsecret-token-value-here ${'x'.repeat(2000)}`,
    })
    expect(text).not.toContain('\n')
    expect(text.length).toBeLessThanOrEqual(MAX_DIAGNOSTIC_CHARS + 4)
  })
})

// ---------------------------------------------------------------------------
// Ambiguous-attempt resolution (same intent + unchanged guard + byte-exact
// request → reuse; edited draft → fresh; changed guard → blocked, zero POST)
// ---------------------------------------------------------------------------

describe('resolveAttempt', () => {
  const heldSnapshot = withTask(
    { state: 'reconcile', pending_effect: 'push:x', revision: 7 },
    withAttention(attention('reconcile_required', 7, 5)),
  )
  const resume = planMap(heldSnapshot).get('resume')!
  const holdBody = buildActionRequest(resume, heldSnapshot, '').body
  const heldResume = {
    key: 'held-key',
    endpoint: 'resume' as const,
    body: holdBody,
    text: '',
    guard: retryGuardFromSnapshot(heldSnapshot),
  }

  it('fresh when no attempt is held', () => {
    expect(resolveAttempt(null, resume, heldSnapshot, '')).toEqual({ kind: 'fresh' })
  })

  it('reuses the held key and byte-exact body for the same intent on an unchanged snapshot', () => {
    const resolution = resolveAttempt(heldResume, resume, heldSnapshot, '')
    expect(resolution).toEqual({ kind: 'reuse', key: 'held-key', body: holdBody })
  })

  it('blocks the same intent with contextual feedback when the guarded snapshot moved', () => {
    const moved = withTask({ revision: 8 }, heldSnapshot)
    const resolution = resolveAttempt(heldResume, resume, moved, '')
    expect(resolution.kind).toBe('blocked')
    if (resolution.kind === 'blocked') {
      expect(resolution.reason).toContain('unknown')
      expect(resolution.reason).toContain('7')
      expect(resolution.reason).toContain('8')
      expect(resolution.reason).toContain('Review the refreshed task')
    }
  })

  it('blocks when the attention binding changed even at the same revision', () => {
    const moved = withAttention(attention('reconcile_required', 7, 6), heldSnapshot)
    expect(resolveAttempt(heldResume, resume, moved, '').kind).toBe('blocked')
    const cleared = withAttention(null, heldSnapshot)
    expect(resolveAttempt(heldResume, resume, cleared, '').kind).toBe('blocked')
  })

  it('blocks when the pending effect changed', () => {
    const moved = withTask({ pending_effect: 'merge:x' }, heldSnapshot)
    expect(resolveAttempt(heldResume, resume, moved, '').kind).toBe('blocked')
  })

  it('normalizes text before comparing intents (trim)', () => {
    const replyState = withTask({ state: 'needs_input' }, withAttention(attention()))
    const reply = planMap(replyState).get('reply')!
    const body = buildActionRequest(reply, replyState, 'ship it').body
    const heldReply = {
      key: 'reply-key',
      endpoint: 'reply' as const,
      body,
      text: 'ship it',
      guard: retryGuardFromSnapshot(replyState),
    }
    expect(resolveAttempt(heldReply, reply, replyState, '  ship it  ')).toEqual({
      kind: 'reuse',
      key: 'reply-key',
      body,
    })
    expect(resolveAttempt(heldReply, reply, replyState, 'ship it now').kind).toBe('fresh')
  })

  it('blocks invalid text without a hold', () => {
    const replyState = withTask({ state: 'needs_input' }, withAttention(attention()))
    const reply = planMap(replyState).get('reply')!
    expect(resolveAttempt(null, reply, replyState, '   ').kind).toBe('blocked')
  })

  it('blocks a disabled action outright with the daemon-mirrored reason, held intent or not', () => {
    // Reconcile with active prior runs: resume stays in the plan but disabled.
    const reconcile = withTask(
      { state: 'reconcile', pending_effect: 'push:x', revision: 7 },
      withAttention(attention('reconcile_required', 7, 5)),
    )
    const resume = planMap(reconcile).get('resume')!
    const heldResume = {
      key: 'held-key',
      endpoint: 'resume' as const,
      body: buildActionRequest(resume, reconcile, '').body,
      text: '',
      guard: retryGuardFromSnapshot(reconcile),
    }
    const busy: ControlSnapshot = { ...reconcile, activeRuns: 1 }
    const disabled = planMap(busy).get('resume')!
    const resolution = resolveAttempt(heldResume, disabled, busy, '')
    expect(resolution.kind).toBe('blocked')
    if (resolution.kind === 'blocked') {
      expect(resolution.reason).toContain('Prior runs have not been reconciled')
    }
    expect(resolveAttempt(null, disabled, busy, '').kind).toBe('blocked')
  })
})

// ---------------------------------------------------------------------------
// External-wait cancellation failure paths (issue #455)
// ---------------------------------------------------------------------------

describe('held cancel of an externally waiting task', () => {
  const waitingSnapshot = withTask({
    state: 'queued',
    revision: 9,
    pending_effect: 'push:abc',
    external_wait: { ...EXTERNAL_WAIT, phase: 'push' },
  })
  const cancel = planMap(waitingSnapshot).get('cancel')!
  const heldCancel = {
    key: 'cancel-key',
    endpoint: 'cancel' as const,
    body: buildActionRequest(cancel, waitingSnapshot, '').body,
    text: '',
    guard: retryGuardFromSnapshot(waitingSnapshot),
  }

  it('an ambiguous cancel on the unchanged waiting snapshot replays the same key', () => {
    const fresh = planMap(waitingSnapshot).get('cancel')!
    expect(resolveAttempt(heldCancel, fresh, waitingSnapshot, '')).toEqual({
      kind: 'reuse',
      key: 'cancel-key',
      body: '{}',
    })
    // Ordinary cancel binds nothing: no attention id, no revision.
    expect(heldCancel.body).toBe('{}')
  })

  it('a moved snapshot (wait admitted elsewhere) blocks the replay with zero POST', () => {
    const admitted = withTask({ revision: 10 }, waitingSnapshot)
    const resolution = resolveAttempt(heldCancel, planMap(admitted).get('cancel')!, admitted, '')
    expect(resolution.kind).toBe('blocked')
    if (resolution.kind === 'blocked') {
      expect(resolution.reason).toContain('unknown')
      expect(resolution.reason).toContain('9')
      expect(resolution.reason).toContain('10')
    }
  })

  it('recovery explains the pause when the refreshed row lost the overlay and keeps the journal', () => {
    // The wait lifted but the row still carries the journal: the refreshed
    // plan disables cancel with the ordinary queued reason, so the failure
    // notice derives that pause instead of offering a replay.
    const lifted = withTask({ external_wait: undefined, revision: 10 }, waitingSnapshot)
    const recovery = describeActionRecovery('Cancel task', heldCancel, lifted)
    expect(recovery).toContain('paused')
    expect(recovery).toContain('pending')
  })

  it('recovery offers the same-key replay when the waiting row is unchanged', () => {
    const recovery = describeActionRecovery('Cancel task', heldCancel, waitingSnapshot)
    expect(recovery).toContain('outcome is unknown')
    expect(recovery).toContain('Idempotency-Key')
  })
})

// ---------------------------------------------------------------------------
// Legacy reconcile diagnostic suffixes
// ---------------------------------------------------------------------------

describe('stripLegacyDiagnostic', () => {
  it('strips the exact legacy merge suffix', () => {
    expect(stripLegacyDiagnostic('merge indeterminate. If the merge did not land, use resolve_unmerged.')).toBe(
      'merge indeterminate.',
    )
  })

  it('strips the exact legacy resume suffix', () => {
    expect(stripLegacyDiagnostic('push outcome unknown. If the remote write did not happen, use resume.')).toBe(
      'push outcome unknown.',
    )
  })

  it('strips both suffixes from raw attention prompts, keeping the actual question', () => {
    const prompt =
      'The daemon stopped during the merging stage while merge:abc was in flight. ' +
      'Verify the remote result before resolving this task. If the merge did not land, use resolve_unmerged.'
    expect(stripLegacyDiagnostic(prompt)).toBe(
      'The daemon stopped during the merging stage while merge:abc was in flight. ' +
        'Verify the remote result before resolving this task.',
    )
    const question = 'Where should the retry button live? If the remote write did not happen, use resume.'
    expect(stripLegacyDiagnostic(question)).toBe('Where should the retry button live?')
  })

  it('leaves reasons without the exact suffixes untouched', () => {
    expect(stripLegacyDiagnostic('base branch drifted past the frozen baseline')).toBe(
      'base branch drifted past the frozen baseline',
    )
    expect(stripLegacyDiagnostic('use resolve_unmerged if needed')).toBe('use resolve_unmerged if needed')
    expect(stripLegacyDiagnostic('Does the steering note also apply to /resume?')).toBe(
      'Does the steering note also apply to /resume?',
    )
  })
})

// ---------------------------------------------------------------------------
// Lead → Worker/Reviewer actor forest (flat parent_run_id evidence)
// ---------------------------------------------------------------------------

function actor(id: string, role: string, overrides: Partial<TaskActor> = {}): TaskActor {
  return {
    id,
    role,
    label: role + ' · ' + id,
    backend: 'codex',
    model: 'gpt',
    state: 'idle',
    worktree_path: '',
    base_sha: '',
    target_files: [],
    changed_files: [],
    last_action: '',
    last_summary: '',
    created_at: '2026-02-10T08:00:00Z',
    updated_at: '2026-02-10T09:00:00Z',
    closed_at: '0001-01-01T00:00:00Z',
    ...overrides,
  }
}

function owned(overrides: Partial<TaskRun> & Pick<TaskRun, 'id' | 'actor_id'>): TaskRun {
  return { ...run({ id: overrides.id }), ...overrides }
}

describe('buildActorForest', () => {
  it('nests a child actor under its unanimous cross-actor parent', () => {
    const actors = [actor('lead-1', 'lead'), actor('worker-1', 'worker'), actor('reviewer-1', 'reviewer')]
    const runs = [
      owned({ id: 3, actor_id: 'lead-1', role: 'lead' }),
      owned({ id: 9, actor_id: 'worker-1', role: 'worker' }),
      owned({ id: 15, actor_id: 'worker-1', role: 'worker' }),
      owned({ id: 20, actor_id: 'reviewer-1', role: 'reviewer', parent_run_id: 3 }),
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest.map((root) => root.actor.id)).toEqual(['lead-1', 'worker-1'])
    expect(forest[0]!.turns.map((turn) => turn.id)).toEqual([3])
    expect(forest[1]!.turns.map((turn) => turn.id)).toEqual([15, 9])
    expect(forest[1]!.children).toEqual([])
    const reviewer = forest[0]!.children[0]
    expect(reviewer?.actor.id).toBe('reviewer-1')
    expect(reviewer?.turns.map((turn) => turn.id)).toEqual([20])
  })

  it('groups and sorts turns newest first, independently of list order', () => {
    const actors = [actor('a-1', 'worker')]
    const runs = [owned({ id: 15, actor_id: 'a-1' }), owned({ id: 9, actor_id: 'a-1' })]
    expect(buildActorForest(actors, runs)[0]!.turns.map((turn) => turn.id)).toEqual([15, 9])
  })

  it('nests actorless delegated runs under the actor owning the parent run, newest first', () => {
    const actors = [actor('lead-1', 'lead')]
    const runs = [
      owned({ id: 3, actor_id: 'lead-1', role: 'lead' }),
      owned({ id: 12, actor_id: '', role: 'reviewer', parent_run_id: 3 }),
      owned({ id: 8, actor_id: '', role: 'reviewer', parent_run_id: 3 }),
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest[0]!.children).toEqual([])
    expect(forest[0]!.delegatedRuns.map((entry) => entry.id)).toEqual([12, 8])
  })

  it.each([
    ['missing parent id', [owned({ id: 12, actor_id: '', parent_run_id: 99 })]],
    ['cross-task parent', [owned({ id: 12, actor_id: '', task_id: 't-other', parent_run_id: 3 })]],
    ['parent with a later id', [owned({ id: 3, actor_id: '' }), owned({ id: 12, actor_id: '', parent_run_id: 3 })]],
    ['actorless parent run', [owned({ id: 3, actor_id: '' }), owned({ id: 12, actor_id: '', parent_run_id: 3 })]],
  ])('keeps a delegated run with %s un-nested', (_name, extraRuns) => {
    const runs = [owned({ id: 3, actor_id: 'lead-1' }), ...extraRuns]
    const forest = buildActorForest([actor('lead-1', 'lead')], runs)
    expect(forest[0]!.delegatedRuns).toEqual([])
  })

  it('keeps actors with missing or same-actor parent evidence as roots', () => {
    const actors = [actor('lead-1', 'lead'), actor('worker-1', 'worker')]
    const runs = [
      owned({ id: 3, actor_id: 'lead-1' }),
      owned({ id: 9, actor_id: 'worker-1', parent_run_id: 99 }), // missing parent id
      owned({ id: 12, actor_id: 'worker-1', parent_run_id: 9 }), // parent owned by the same actor
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest.map((root) => root.actor.id)).toEqual(['lead-1', 'worker-1'])
    expect(forest.every((root) => root.children.length === 0)).toBe(true)
  })

  it('keeps an actor with ambiguous parent evidence as a root', () => {
    const actors = [actor('lead-1', 'lead'), actor('lead-2', 'lead'), actor('worker-1', 'worker')]
    const runs = [
      owned({ id: 3, actor_id: 'lead-1' }),
      owned({ id: 4, actor_id: 'lead-2' }),
      owned({ id: 9, actor_id: 'worker-1', parent_run_id: 3 }),
      owned({ id: 10, actor_id: 'worker-1', parent_run_id: 4 }),
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest.map((root) => root.actor.id)).toEqual(['lead-1', 'lead-2', 'worker-1'])
    expect(forest.every((root) => root.children.length === 0)).toBe(true)
  })

  it('breaks cycles in the collapsed actor graph: both members stay visible roots', () => {
    const actors = [actor('a-1', 'worker'), actor('a-2', 'reviewer')]
    const runs = [
      owned({ id: 3, actor_id: 'a-2' }),
      owned({ id: 5, actor_id: 'a-1', parent_run_id: 3 }), // a-1 under a-2…
      owned({ id: 7, actor_id: 'a-2', parent_run_id: 5 }), // …and a-2 under a-1: cycle
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest.map((root) => root.actor.id)).toEqual(['a-1', 'a-2'])
    expect(forest.every((root) => root.children.length === 0)).toBe(true)
    expect(
      forest
        .flatMap((root) => root.turns)
        .map((turn) => turn.id)
        .sort((a, b) => a - b),
    ).toEqual([3, 5, 7])
  })

  it('keeps an actor pointing into a cycle as a child of its cycle-member parent', () => {
    const actors = [actor('a-1', 'worker'), actor('a-2', 'reviewer'), actor('a-3', 'worker')]
    const runs = [
      owned({ id: 3, actor_id: 'a-2' }),
      owned({ id: 5, actor_id: 'a-1', parent_run_id: 3 }),
      owned({ id: 7, actor_id: 'a-2', parent_run_id: 5 }), // a-1 ↔ a-2 cycle
      owned({ id: 9, actor_id: 'a-3', parent_run_id: 7 }), // a-3 → a-2 (cycle member, rendered at root)
    ]
    const forest = buildActorForest(actors, runs)
    expect(forest.map((root) => root.actor.id)).toEqual(['a-1', 'a-2'])
    expect(forest[1]!.children.map((child) => child.actor.id)).toEqual(['a-3'])
  })

  it('retains multi-level noncyclic descendants of cycle members (regression)', () => {
    const actors = [actor('a-1', 'worker'), actor('a-2', 'reviewer'), actor('a-3', 'worker'), actor('a-4', 'reviewer')]
    const runs = [
      owned({ id: 3, actor_id: 'a-2' }),
      owned({ id: 5, actor_id: 'a-1', parent_run_id: 3 }), // a-1 ↔ a-2 cycle
      owned({ id: 7, actor_id: 'a-2', parent_run_id: 5 }),
      owned({ id: 9, actor_id: 'a-3', parent_run_id: 7 }), // child of the cycle member
      owned({ id: 11, actor_id: 'a-4', parent_run_id: 9 }), // grandchild
    ]
    const forest = buildActorForest(actors, runs)
    // Both cycle members stay visible roots and NO descendant is dropped.
    expect(forest.map((root) => root.actor.id)).toEqual(['a-1', 'a-2'])
    const a2 = forest[1]!
    expect(a2.children.map((child) => child.actor.id)).toEqual(['a-3'])
    expect(a2.children[0]!.children.map((child) => child.actor.id)).toEqual(['a-4'])
  })

  it('dedupes repeated actor ids and keeps the first occurrence', () => {
    const actors = [actor('a-1', 'worker'), { ...actor('a-1', 'worker'), label: 'duplicate' }]
    const runs = [owned({ id: 3, actor_id: 'a-1' })]
    const forest = buildActorForest(actors, runs)
    expect(forest).toHaveLength(1)
    expect(forest[0]!.actor.label).not.toBe('duplicate')
  })

  it('ignores parent evidence pointing at an unknown actor', () => {
    const actors = [actor('worker-1', 'worker')]
    const runs = [owned({ id: 3, actor_id: 'ghost-1' }), owned({ id: 9, actor_id: 'worker-1', parent_run_id: 3 })]
    const forest = buildActorForest(actors, runs)
    expect(forest[0]!.children).toEqual([])
  })
})

describe('honest duration/token counts', () => {
  it('describes turn durations honestly', () => {
    expect(describeTurnDuration({ status: 'running', duration_ms: 0 })).toBe('active')
    expect(describeTurnDuration({ status: 'starting', duration_ms: 0 })).toBe('active')
    expect(describeTurnDuration({ status: 'done', duration_ms: 252000, finished_at: '2026-02-10T08:05:12Z' })).toBe(
      '4m 12s',
    )
    expect(describeTurnDuration({ status: 'interrupted', duration_ms: 0 })).toBe('—')
    expect(describeTurnDuration({ status: 'done', duration_ms: 0, finished_at: '2026-02-10T08:00:00Z' })).toBe('—')
    expect(runIsActive({ status: 'running' })).toBe(true)
    expect(runIsActive({ status: 'done' })).toBe(false)
    expect(formatDuration(-1)).toBe('—')
  })

  it('sums finished turns and unions changed files per actor', () => {
    const totals = actorTurnTotals([
      run({
        id: 9,
        status: 'interrupted',
        duration_ms: 2100,
        tokens_in: 40,
        tokens_out: 12,
        changed_files: [],
        finished_at: '2026-02-10T08:10:02Z',
      }),
      run({
        id: 15,
        duration_ms: 61000,
        tokens_in: 610,
        tokens_out: 204,
        changed_files: ['src/a.ts'],
        finished_at: '2026-02-10T09:01:01Z',
      }),
    ])
    expect(totals).toEqual({
      turns: 2,
      active: false,
      durationMs: 63100,
      tokensIn: 650,
      tokensOut: 216,
      changedFiles: ['src/a.ts'],
    })
    expect(describeActorTotals(totals)).toBe('2 turns · 1m 03s · 650 in / 216 out')
    expect(totals.changedFiles).toEqual(['src/a.ts'])
  })

  it('surfaces active and missing values instead of fake numbers', () => {
    const active = actorTurnTotals([run({ status: 'running', duration_ms: 0 })])
    expect(active).toMatchObject({ turns: 1, active: true, durationMs: null, tokensIn: 0, tokensOut: 0 })
    // Active usage is explicitly marked as recorded so far.
    expect(describeActorTotals(active)).toBe('1 turn · active · 0 in / 0 out (recorded so far)')
    const incomplete = actorTurnTotals([run({ status: 'interrupted', duration_ms: 0 })])
    expect(incomplete.durationMs).toBeNull()
    expect(describeActorTotals(incomplete)).toBe('1 turn · — · 0 in / 0 out')
    expect(actorTurnTotals([])).toMatchObject({ turns: 0, durationMs: null, tokensIn: null, tokensOut: null })
    expect(describeActorTotals(actorTurnTotals([]))).toBe('')
  })

  it('keeps aggregate token counts unknown when a turn lacks usable counts', () => {
    const missing: TaskRun = { ...run({ tokens_in: 40, tokens_out: 12 }), tokens_in: Number.NaN }
    const totals = actorTurnTotals([run({ tokens_in: 40, tokens_out: 12 }), missing])
    expect(totals.tokensIn).toBeNull()
    expect(totals.tokensOut).toBeNull()
    // The em dash covers both unknown totals without inventing a fake zero.
    expect(describeActorTotals(totals)).toBe('2 turns · —')
  })
})

// ---------------------------------------------------------------------------
// Recovery after ambiguous failures (from the CURRENT fresh snapshot)
// ---------------------------------------------------------------------------

describe('describeActionRecovery', () => {
  const base = withTask({ state: 'needs_input', revision: 11 }, withAttention(attention('needs_input', 11, 42)))
  const reply = planMap(base).get('reply')!
  const heldReply = {
    key: 'key-1',
    endpoint: 'reply' as const,
    body: buildActionRequest(reply, base, 'ship it').body,
    text: 'ship it',
    guard: retryGuardFromSnapshot(base),
  }

  it('offers the same-key retry when the refreshed snapshot is unchanged', () => {
    const text = describeActionRecovery('Send reply', heldReply, base)
    expect(text).toContain('outcome is unknown')
    expect(text).toContain('unchanged (rev 11, Needs input)')
    expect(text).toContain('Idempotency-Key')
    expect(text).not.toContain('no longer available')
  })

  it('withholds the retry offer when the revision advanced', () => {
    const advanced = withTask({ revision: 12 }, base)
    const text = describeActionRecovery('Send reply', heldReply, advanced)
    expect(text).toContain('paused')
    expect(text).toContain('11 → 12')
    expect(text).not.toContain('Idempotency-Key')
  })

  it('withholds the retry offer when the attention binding changed at the same revision', () => {
    const moved = withAttention(attention('needs_input', 11, 43), base)
    expect(describeActionRecovery('Send reply', heldReply, moved)).toContain('paused')
    const cleared = withAttention(null, base)
    expect(describeActionRecovery('Send reply', heldReply, cleared)).toContain('paused')
  })

  it('reports plan incompatibility when the action is disabled at an identical guard', () => {
    // Same revision, same attention, same pending effect — but prior runs are
    // still active, so the reconcile plan disables the action.
    const reconcile = withTask(
      { state: 'reconcile', pending_effect: 'push:x', revision: 7 },
      withAttention(attention('reconcile_required', 7, 5)),
    )
    const resume = planMap(reconcile).get('resume')!
    const heldResume = {
      key: 'key-2',
      endpoint: 'resume' as const,
      body: buildActionRequest(resume, reconcile, '').body,
      text: '',
      guard: retryGuardFromSnapshot(reconcile),
    }
    const incompatible: ControlSnapshot = { ...reconcile, activeRuns: 1 }
    const text = describeActionRecovery('Resume', heldResume, incompatible)
    expect(text).toContain('paused')
    expect(text).toContain('Prior runs have not been reconciled')
    expect(text).not.toContain('Idempotency-Key')
  })

  it('reports the disappeared action against the advanced state without a retry offer', () => {
    const merging = withTask({ state: 'merging', revision: 12 }, withAttention(null, base))
    const text = describeActionRecovery('Send reply', heldReply, merging)
    expect(text).toContain('no longer available while the task is merging')
    expect(text).toContain('review the refreshed task')
    expect(text).not.toContain('Idempotency-Key')
  })

  it('stays single-line and bounded', () => {
    const text = describeActionRecovery('Send reply', heldReply, base)
    expect(text).not.toContain('\n')
    expect(text.length).toBeLessThanOrEqual(MAX_DIAGNOSTIC_CHARS + 4)
  })
})

describe('independent review takeover', () => {
  const binding = {
    pr_number: 354,
    candidate_sha: 'candidate',
    base_sha: 'baseline',
    base_branch: 'dev',
    issue_digest: 'digest',
  }
  const review = {
    ...binding,
    run_id: 9,
    reason: 'Review interrupted',
    requirements: [{ kind: 'manual', name: 'Browser QA', command: 'pnpm test', complete: false }],
  }
  const open = snapshot({
    task: { id: 't-1', state: 'needs_input', revision: 7, pr_number: 354, reviewed_base_sha: 'baseline' },
    attention: { ...attention('review_takeover'), review_takeover: review },
    reviewAdmin: true,
  })

  it('binds manual evidence and preserves the existing Lead reply', () => {
    const plan = planMap(open)
    expect(plan.get('reply')?.enabled).toBe(true)
    expect(plan.has('approve_merge')).toBe(false)
    const takeover = plan.get('review_takeover')!
    expect(
      JSON.parse(
        buildActionRequest(
          takeover,
          open,
          JSON.stringify({
            verdict: 'pass',
            summary: ' Verified in Chromium ',
            links: { 0: 'https://example.com/result' },
          }),
        ).body,
      ),
    ).toEqual({
      ...binding,
      attention_id: 42,
      revision: 7,
      verdict: 'pass',
      summary: 'Verified in Chromium',
      manual_evidence: [
        {
          name: 'Browser QA',
          candidate_sha: 'candidate',
          command: 'pnpm test',
          result: 'pass',
          evidence_url: 'https://example.com/result',
        },
      ],
    })
    expect(
      validateActionText(
        takeover,
        JSON.stringify({
          verdict: 'pass',
          summary: '',
          links: { 0: 'javascript:alert(1)' },
        }),
      ).ok,
    ).toBe(false)
  })

  it('offers submit only for an administrator on the current idle takeover', () => {
    expect(planMap({ ...open, reviewAdmin: false }).has('review_takeover')).toBe(false)
    expect(planMap({ ...open, activeRuns: 1 }).has('review_takeover')).toBe(false)
    expect(planMap(withTask({ revision: 8 }, open)).has('review_takeover')).toBe(false)
    expect(planMap(withTask({ state: 'queued' }, open)).has('review_takeover')).toBe(false)
    expect(planMap(withTask({ pending_effect: 'merge:354' }, open)).has('review_takeover')).toBe(false)
  })

  it('sends complete free-text proof under the returned name and keeps declared commands exact', () => {
    const freeText = {
      kind: 'manual',
      name: 'free-text-verification-2',
      description: 'Measure startup time.',
      command_from_evidence: true,
      complete: false,
    }
    const mixed = {
      ...open,
      attention: {
        ...attention('review_takeover'),
        review_takeover: { ...review, requirements: [...review.requirements, freeText] },
      },
    }
    const takeover = planMap(mixed).get('review_takeover')!
    const draft = {
      verdict: 'pass',
      summary: '',
      commands: { 0: 'wrong declared command', 1: './measure  --startup' },
      links: { 0: 'https://example.com/declared' },
    }
    const build = (value: unknown) => JSON.parse(buildActionRequest(takeover, mixed, JSON.stringify(value)).body)
    const held = build(draft)
    expect(held).toMatchObject({ ...binding, attention_id: 42, revision: 7, verdict: 'pass' })
    expect(held.manual_evidence).toEqual([
      {
        name: 'Browser QA',
        candidate_sha: 'candidate',
        command: 'pnpm test',
        result: 'pass',
        evidence_url: 'https://example.com/declared',
      },
    ])

    const links = { ...draft.links, 1: 'https://example.com/measurement' }
    expect(build({ ...draft, links }).manual_evidence).toEqual([
      ...held.manual_evidence,
      {
        name: 'free-text-verification-2',
        candidate_sha: 'candidate',
        command: './measure  --startup',
        result: 'pass',
        evidence_url: links[1],
      },
    ])
    expect(build({ ...draft, links, commands: { 1: '  ' } }).manual_evidence).toEqual(held.manual_evidence)
    expect(
      validateActionText(takeover, JSON.stringify({ ...draft, links, commands: { 1: './measure\nsecond line' } })).ok,
    ).toBe(false)
  })
})
