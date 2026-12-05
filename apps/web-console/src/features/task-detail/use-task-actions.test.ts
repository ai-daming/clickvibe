import { describe, expect, it } from 'vitest'

import { type ControlSnapshot, type PlannedAction, planTaskActions } from './task-detail-model'
import { actionIntent } from './use-task-actions'

const NEEDS_INPUT: ControlSnapshot = {
  task: { id: 't-1', state: 'needs_input', revision: 11, pending_effect: '', reviewed_sha: '' },
  attention: { id: 42, task_id: 't-1', kind: 'needs_input', revision: 11, status: 'open' },
  activeRuns: 0,
}

function plannedAction(id: string, snapshot: ControlSnapshot = NEEDS_INPUT): PlannedAction {
  const action = planTaskActions(snapshot).find((candidate) => candidate.id === id)
  if (action === undefined) throw new Error(`action ${id} not planned for the fixture snapshot`)
  return action
}

describe('actionIntent', () => {
  it('keys holds by action id and exact text (submit normalizes upstream)', () => {
    const reply = plannedAction('reply')
    expect(actionIntent(reply, 'ship it')).toBe(JSON.stringify(['reply', 'ship it']))
    expect(actionIntent(reply, 'ship it')).toBe(actionIntent(reply, 'ship it'))
    expect(actionIntent(reply, 'ship it now')).not.toBe(actionIntent(reply, 'ship it'))
    const cancel = plannedAction('cancel')
    expect(actionIntent(cancel, '')).not.toBe(actionIntent(reply, ''))
  })
})
