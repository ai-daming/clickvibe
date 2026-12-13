import { renderToString } from 'react-dom/server'
import { describe, expect, it } from 'vitest'

import {
  type ActionDrafts,
  type ActionFailureView,
  type HeldResolutionView,
  TaskControls,
  updateDraft,
} from './task-controls'
import {
  type ControlSnapshot,
  describeActionFailure,
  planTaskActions,
  type TaskActionId,
  type TaskState,
} from './task-detail-model'

function snapshot(overrides: Partial<ControlSnapshot> = {}): ControlSnapshot {
  return {
    task: { id: 't-1', state: 'running', revision: 7, pending_effect: '', reviewed_sha: '' },
    attention: null,
    activeRuns: 0,
    ...overrides,
  }
}

function attention(kind = 'needs_input', revision = 7, id = 42): NonNullable<ControlSnapshot['attention']> {
  return { id, task_id: 't-1', kind, revision, status: 'open' }
}

interface RenderOptions {
  busyAction?: TaskActionId | null
  failure?: ActionFailureView | null
  heldResolutions?: Partial<Record<TaskActionId, HeldResolutionView>> | undefined
  snapshotFresh?: boolean
  drafts?: ActionDrafts
}

function renderControls(state: ControlSnapshot, options: RenderOptions = {}): string {
  return renderToString(
    <TaskControls
      state={state.task.state as TaskState}
      pendingEffect={state.task.pending_effect ?? ''}
      plan={planTaskActions(state)}
      busyAction={options.busyAction ?? null}
      failure={options.failure ?? null}
      heldResolutions={options.heldResolutions}
      snapshotFresh={options.snapshotFresh ?? true}
      drafts={options.drafts ?? {}}
      onDraftChange={() => {}}
      onSubmit={() => {}}
      onDismissFailure={() => {}}
    />,
  )
}

describe('TaskControls rendering', () => {
  it('renders reply + cancel for needs_input with stable testids', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'needs_input', revision: 7, pending_effect: '', reviewed_sha: '' },
      attention: attention(),
    })
    const html = renderControls(state)
    expect(html).toContain('data-testid="panel-controls"')
    expect(html).toContain('data-testid="action-reply"')
    expect(html).toContain('data-testid="action-text-reply"')
    expect(html).toContain('data-testid="action-cancel"')
    expect(html).not.toContain('data-testid="action-approve_merge"')
    expect(html).toContain('Send reply')
    expect(html).toContain('Cancel task')
  })

  it('renders reply + enabled cancel for a clean running task', () => {
    const html = renderControls(snapshot())
    expect(html).toContain('data-testid="action-reply"')
    expect(html).toContain('data-testid="action-cancel"')
    // The cancel control is live; reply waits for non-empty text.
    const cancel = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(html)?.[0] ?? ''
    expect(cancel).not.toContain(' disabled=""')
    const reply = /<button[^>]*data-testid="action-reply"[^>]*>/.exec(html)?.[0] ?? ''
    expect(reply).toContain(' disabled=""')
    expect(html).toContain('Enter a non-empty message')
  })

  it('disables ordinary cancel with its daemon-mirroring reason while an effect is pending', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'running', revision: 7, pending_effect: 'push:abc', reviewed_sha: '' },
    })
    const html = renderControls(state)
    const button = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).toContain(' disabled=""')
    expect(html).toContain('A journaled operation is pending')
    expect(html).toContain('Push pending: abc')
  })

  it('disables approve_merge without a reviewed sha and explains why', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'ready_to_merge', revision: 7, pending_effect: '', reviewed_sha: '' },
      attention: attention('ready_to_merge'),
    })
    const html = renderControls(state)
    const button = /<button[^>]*data-testid="action-approve_merge"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).toContain(' disabled=""')
    expect(html).toContain('No reviewed SHA')
  })

  it('offers resume/resolve/cancel for a reconciled merge effect and no confirm', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'merge:abc', reviewed_sha: '' },
      attention: attention('reconcile_required'),
    })
    const html = renderControls(state)
    expect(html).toContain('data-testid="action-resume"')
    expect(html).toContain('data-testid="action-resolve_unmerged"')
    expect(html).toContain('data-testid="action-cancel"')
    expect(html).not.toContain('data-testid="action-resume_confirm"')
    // Merge resume is plain verification; the resolve control carries the
    // still-open + unlanded-merge retry hint; no read-only or confirm-literal
    // text anywhere.
    expect(html).toContain('Verifies the recorded merge result on GitHub.')
    expect(html).toContain('matching PR is still open')
    expect(html).toContain('merge did not land')
    expect(html).not.toContain('--confirm')
    expect(html).not.toContain('read-back')
  })

  it('offers only plain resume + cancel for a delivery effect: no confirm UI, no exact-literal input', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'push:abc', reviewed_sha: '' },
      attention: attention('reconcile_required', 7),
    })
    const html = renderControls(state)
    expect(html).toContain('data-testid="action-resume"')
    expect(html).not.toContain('data-testid="action-resume_confirm"')
    expect(html).not.toContain('Confirmation command')
    expect(html).not.toContain('Enter exactly')
    // Plain resume verifies and continues delivery when the checks pass.
    expect(html).toContain('continues delivery when the checks pass')
    const resume = /<button[^>]*data-testid="action-resume"[^>]*>/.exec(html)?.[0] ?? ''
    expect(resume).not.toContain(' disabled=""')
  })

  it('keeps plain resume available regardless of the attention revision (no confirm gate anymore)', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'reconcile', revision: 9, pending_effect: 'push:abc', reviewed_sha: '' },
      attention: attention('reconcile_required', 7),
    })
    const html = renderControls(state)
    expect(html).not.toContain('differs from the task revision')
    const resume = /<button[^>]*data-testid="action-resume"[^>]*>/.exec(html)?.[0] ?? ''
    expect(resume).not.toContain(' disabled=""')
    expect(html).toContain('data-testid="action-cancel"')
  })

  it('shows a terminal state with no writes', () => {
    const html = renderControls(
      snapshot({ task: { id: 't-1', state: 'merged', revision: 9, pending_effect: '', reviewed_sha: 'abc' } }),
    )
    expect(html).toContain('data-testid="controls-none"')
    expect(html).toContain('Merged')
    expect(html).not.toContain('data-testid="action-continue"')
  })

  it('offers continue as an immediate unbound action for a merged partial delivery', () => {
    const state = snapshot({
      task: {
        id: 't-1',
        state: 'merged',
        revision: 9,
        pending_effect: '',
        reviewed_sha: 'abc',
        partial_delivery: { turn_id: 12 },
      },
    })
    const html = renderControls(state)
    expect(html).toContain('data-testid="action-continue"')
    expect(html).toContain('Start next round')
    expect(html).toContain('same Issue')
    // Immediate action: no text input, no confirm literal anywhere.
    expect(html).not.toContain('data-testid="action-text-continue"')
    expect(html).not.toContain('--confirm')
    const button = /<button[^>]*data-testid="action-continue"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).not.toBe('')
    expect(button).not.toContain(' disabled=')
  })

  it('labels continue as working and disables every control while it is in flight', () => {
    const state = snapshot({
      task: {
        id: 't-1',
        state: 'merged',
        revision: 9,
        pending_effect: '',
        reviewed_sha: 'abc',
        partial_delivery: { turn_id: 12 },
      },
    })
    const html = renderControls(state, { busyAction: 'continue' })
    expect(html).toContain('Working…')
    const button = /<button[^>]*data-testid="action-continue"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).toContain(' disabled=""')
  })

  it('announces the typed 409 continue_unavailable refusal with the daemon message naming the state', () => {
    const state = snapshot({
      task: {
        id: 't-1',
        state: 'merged',
        revision: 9,
        pending_effect: '',
        reviewed_sha: 'abc',
        partial_delivery: { turn_id: 12 },
      },
    })
    const message = describeActionFailure('Start next round', {
      kind: 'server',
      status: 409,
      code: 'continue_unavailable',
      message: 'Only a merged partial delivery can start another round; this task is queued.',
    })
    const html = renderControls(state, {
      failure: {
        actionId: 'continue',
        actionLabel: 'Start next round',
        message,
        recovery: null,
        ambiguous: false,
        hold: null,
      },
    })
    expect(html).toContain('role="alert"')
    expect(html).toContain('data-testid="action-error"')
    expect(html).toContain('data-action="continue"')
    expect(html).toContain('continue_unavailable')
    expect(html).toContain('this task is queued')
    expect(html).toContain('data-testid="action-error-dismiss"')
  })

  it('disables every control while an action is busy and labels it as working', () => {
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'needs_input', revision: 7, pending_effect: '', reviewed_sha: '' },
        attention: attention(),
      }),
    }
    const html = renderControls(state, { busyAction: 'reply' })
    expect(html).toContain('Working…')
    for (const id of ['action-reply', 'action-cancel']) {
      const button = new RegExp(`<button[^>]*data-testid="${id}"[^>]*>`).exec(html)?.[0] ?? ''
      expect(button).toContain(' disabled=""')
    }
  })

  it('marks stale controls and disables everything until a fresh snapshot succeeds', () => {
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'needs_input', revision: 7, pending_effect: '', reviewed_sha: '' },
        attention: attention(),
      }),
    }
    const html = renderControls(state, { snapshotFresh: false })
    expect(html).toContain('data-testid="controls-stale"')
    expect(html).toContain('fresh task snapshot')
    const cancel = /<button[^>]*data-testid="action-cancel"[^>]*>/.exec(html)?.[0] ?? ''
    expect(cancel).toContain(' disabled=""')
  })

  it('announces the last failure via role=alert with the bounded action-scoped message', () => {
    const message = describeActionFailure('Send reply', {
      kind: 'server',
      status: 409,
      code: 'conflict',
      message: 'state or configuration changed',
    })
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'needs_input', revision: 7, pending_effect: '', reviewed_sha: '' },
        attention: attention(),
      }),
    }
    const html = renderControls(state, {
      failure: {
        actionId: 'reply',
        actionLabel: 'Send reply',
        message,
        recovery: null,
        ambiguous: false,
        hold: null,
      },
    })
    expect(html).toContain('role="alert"')
    expect(html).toContain('data-testid="action-error"')
    expect(html).toContain('state or configuration changed')
    expect(html).toContain('data-testid="action-error-dismiss"')
  })

  it('shows the ambiguous-retry note reusing the same Idempotency-Key', () => {
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'merge:abc', reviewed_sha: '' },
        attention: attention('reconcile_required'),
      }),
    }
    const html = renderControls(state, { heldResolutions: { resume: { kind: 'reuse' } } })
    expect(html).toContain('data-testid="action-retry-note"')
    expect(html).toContain('same Idempotency-Key')
  })

  it('disables a held identical draft with the reason when the guard changed, and offers recovery separately', () => {
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'merge:abc', reviewed_sha: '' },
        attention: attention('reconcile_required'),
      }),
    }
    const html = renderControls(state, {
      heldResolutions: {
        resume: { kind: 'blocked', reason: 'Resume is paused because the previous attempt outcome is unknown.' },
      },
      failure: {
        actionId: 'resume',
        actionLabel: 'Resume',
        message: 'Resume could not be confirmed (timed out) — the outcome is unknown.',
        recovery:
          'Resume outcome is unknown. The refreshed task is unchanged (rev 7, Reconcile required); an explicit retry reuses the same Idempotency-Key.',
        ambiguous: true,
        hold: null,
      },
    })
    const button = /<button[^>]*data-testid="action-resume"[^>]*>/.exec(html)?.[0] ?? ''
    expect(button).toContain('disabled=""')
    expect(html).toContain('data-testid="action-retry-blocked"')
    expect(html).toContain('previous attempt outcome is unknown')
    expect(html).toContain('data-testid="action-recovery"')
    expect(html).toContain('unchanged (rev 7, Reconcile required)')
  })

  it('renders the preserved draft read-only in the alert once the action disappeared', () => {
    const state = snapshot({ task: { id: 't-1', state: 'merging', revision: 7 } })
    const html = renderControls(state, {
      failure: {
        actionId: 'reply',
        actionLabel: 'Send reply',
        message: 'Send reply could not be confirmed — the outcome is unknown.',
        recovery: null,
        ambiguous: true,
        hold: null,
      },
      drafts: { reply: 'the reviewer draft that survived' },
    })
    expect(html).toContain('data-testid="action-error-draft"')
    expect(html).toContain('the reviewer draft that survived')
  })
  it('renders controlled drafts so text survives failures and tab toggles', () => {
    const state = {
      ...snapshot({
        task: { id: 't-1', state: 'needs_input', revision: 7, pending_effect: '', reviewed_sha: '' },
        attention: attention(),
      }),
    }
    const html = renderControls(state, { drafts: { reply: 'please address the review note' } })
    expect(html).toContain('please address the review note')
  })

  it('ignores text on immediate actions without rendering inputs for them', () => {
    const state = snapshot()
    const html = renderControls(state)
    expect(html).not.toContain('data-testid="action-text-cancel"')
  })

  it('shows the pending effect summary from the journal record', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'close_issue:99', reviewed_sha: '' },
      attention: attention('reconcile_required'),
    })
    const html = renderControls(state)
    expect(html).toContain('Close issue pending: 99')
    expect(html).toContain('data-testid="controls-pending-effect"')
  })
})

describe('updateDraft', () => {
  it('preserves other drafts when one changes (failure/tab preservation primitive)', () => {
    const drafts = updateDraft({}, 'reply', 'first')
    expect(updateDraft(drafts, 'steer', 'second')).toEqual({ reply: 'first', steer: 'second' })
    expect(drafts).toEqual({ reply: 'first' })
  })

  it('keeps the draft on repeated renders of the same value', () => {
    const drafts = updateDraft({ reply: 'same' }, 'reply', 'same')
    expect(drafts).toEqual({ reply: 'same' })
  })
})

describe('TaskControls policy parity', () => {
  it('mirrors the daemon: no surface ever renders the retired confirm literal', () => {
    for (const effect of ['push:x', 'create_pr:x', 'update_pr_body:x', 'merge:x', 'verify_merge:x', 'close_issue:x']) {
      const state = snapshot({
        task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: effect, reviewed_sha: '' },
        attention: attention('reconcile_required', 7),
      })
      const html = renderControls(state)
      expect(html).not.toContain('/resume --confirm')
      expect(html).not.toContain('Confirm recovery')
    }
  })
})

describe('TaskControls resolve_unmerged visibility', () => {
  it('renders no resolve_unmerged control for delivery journals (control absent, no hint)', () => {
    const state = snapshot({
      task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: 'push:abc', reviewed_sha: '' },
      attention: attention('reconcile_required', 7),
    })
    const html = renderControls(state)
    expect(html).toContain('data-testid="action-resume"')
    expect(html).not.toContain('data-testid="action-resume_confirm"')
    expect(html).not.toContain('data-testid="action-resolve_unmerged"')
    expect(html).not.toContain('Resolve unmerged')
  })

  it('renders no resolve_unmerged control for inspection or empty journals', () => {
    for (const effect of ['verify_merge:x', 'close_issue:x', '']) {
      const state = snapshot({
        task: { id: 't-1', state: 'reconcile', revision: 7, pending_effect: effect, reviewed_sha: '' },
        attention: attention('reconcile_required'),
      })
      const html = renderControls(state)
      expect(html).not.toContain('data-testid="action-resolve_unmerged"')
    }
  })
})
