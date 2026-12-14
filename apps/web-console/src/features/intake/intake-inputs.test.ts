import { describe, expect, it } from 'vitest'
import type { Input, InputAttachment, InputDecision, Session } from './intake-api'
import { actionsBlocked, buildActionInput, buildMessageInput, composerBlocked, type MessageRef } from './intake-inputs'

const session = { id: 's1', repo: 'acme/app', revision: 4, status: 'awaiting_confirmation' } as Session

it('publishes no files by default and only passes selected IDs with a scope confirmation', () => {
  const options = { publishMaterialIds: ['pic'] }
  expect(buildActionInput(session, 'confirm', 'a1', options).publish_material_ids).toEqual(['pic'])
  expect(buildActionInput(session, 'confirm', 'a1').publish_material_ids).toBeUndefined()
  expect(buildActionInput(session, 'approve_issue_edit', 'a2', options).publish_material_ids).toBeUndefined()
})
const quote: MessageRef = { messageId: 'm2', version: 2 }
const correction: MessageRef = { messageId: 'm1', version: 1 }
const decisions: InputDecision[] = [{ subject: '登录超时', version: 2, source_id: 'm2' }]
const attachments: InputAttachment[] = [{ id: 'mat_1', name: 'a.png', content_type: 'image/png' }]

describe('intake input builders', () => {
  it('builds a message input with quote, correction and partial selections', () => {
    expect(buildMessageInput({ id: 'i1', text: '按第2版改', attachments, quote, correction, decisions })).toEqual({
      id: 'i1',
      kind: 'message',
      text: '按第2版改',
      attachments,
      parent_message_id: 'm2',
      replaces_message_id: 'm1',
      decisions,
    } satisfies Input)
  })

  it('omits absent references instead of sending empty fields', () => {
    const plain = buildMessageInput({ id: 'i2', text: '', attachments: [] })
    expect(plain).toEqual({ id: 'i2', kind: 'message', text: '', attachments: [] })
    expect('parent_message_id' in plain).toBe(false)
    expect('replaces_message_id' in plain).toBe(false)
    expect('decisions' in plain).toBe(false)
  })

  it('drops decisions without a user-provided subject before sending', () => {
    const built = buildMessageInput({
      id: 'i3',
      text: '按选择改',
      attachments: [],
      decisions: [
        { subject: '', version: 2, source_id: 'm2' },
        { subject: '登录超时', version: 2, source_id: 'm3' },
      ],
    })
    expect(built.decisions).toEqual([{ subject: '登录超时', version: 2, source_id: 'm3' }])
    const blank = buildMessageInput({
      id: 'i4',
      text: '',
      attachments: [],
      decisions: [{ subject: '  ', version: 1, source_id: 'm1' }],
    })
    expect(blank.decisions).toBeUndefined()
  })

  it('builds formal action inputs bound to the current revision with an optional create-only scope', () => {
    expect(buildActionInput(session, 'confirm', 'a1', { createOnly: true })).toEqual({
      id: 'a1',
      kind: 'confirm',
      revision: 4,
      create_only: true,
    } satisfies Input)
    const plain = buildActionInput(session, 'approve_issue_edit', 'a2')
    expect(plain).toEqual({ id: 'a2', kind: 'approve_issue_edit', revision: 4 })
    expect('create_only' in plain).toBe(false)
  })
})

describe('intake availability gating', () => {
  it('keeps the composer open after completion but closed for cancelled or write-unknown sessions', () => {
    expect(composerBlocked('completed', false)).toBe(false)
    expect(composerBlocked('collecting', false)).toBe(false)
    expect(composerBlocked('cancelled', false)).toBe(true)
    expect(composerBlocked('write_unknown', false)).toBe(true)
    expect(composerBlocked('collecting', true)).toBe(true)
    expect(composerBlocked(undefined, false)).toBe(true)
  })

  it('blocks formal actions on terminal sessions or while a write is unresolved', () => {
    expect(actionsBlocked('awaiting_confirmation', false)).toBe(false)
    expect(actionsBlocked('completed', false)).toBe(true)
    expect(actionsBlocked('cancelled', false)).toBe(true)
    expect(actionsBlocked('awaiting_confirmation', true)).toBe(true)
    expect(actionsBlocked(undefined, false)).toBe(true)
  })
})
