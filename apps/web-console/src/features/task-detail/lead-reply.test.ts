import { describe, expect, it } from 'vitest'
import { matchTaskEvent, taskLeadReplies } from './task-detail-model'

describe('accepted Lead replies', () => {
  const reply = { task_id: 'task-a', turn_id: 1, decision_id: 3, status: 'answer', text: 'Public reply' }

  it('renders the first public reply for each decision on the current task', () => {
    expect(
      taskLeadReplies(
        [
          null,
          { ...reply, task_id: 'task-b' },
          reply,
          { ...reply, text: 'Duplicate frame' },
          { ...reply, decision_id: 4, text: '' },
        ],
        'task-a',
      ),
    ).toEqual([reply])
    expect(taskLeadReplies(undefined, 'task-a')).toEqual([])
  })

  it('refreshes only the detail snapshot for a correlated Lead event', () => {
    for (const event of ['task.lead_reply', 'task.lead_action']) {
      const frame = { event, data: JSON.stringify(reply) }
      expect(matchTaskEvent(frame, 'task-a')).toBe('detail')
      expect(matchTaskEvent(frame, 'task-b')).toBeNull()
    }
  })
})
