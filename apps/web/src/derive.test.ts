import { describe, expect, it } from 'vitest'
import { convTitle, needsUserTurn, sortConversations, turnOf } from './lib/derive'
import { makeConv, makeItem } from './test/helpers'
import { devDividerApplies, devDividerIndex } from './components/ChatPane'

describe('turnOf', () => {
  it('derives intake phases from the conversation alone', () => {
    expect(turnOf(makeConv(), undefined, true).label).toBe('讨论中')
    expect(turnOf(makeConv(), undefined, false).label).toBe('讨论暂不可用')
  })

  it('derives bound-issue phases from the desk item', () => {
    const c = makeConv({ issue_id: '42' })
    expect(turnOf(c, makeItem({ status: 'running' })).label).toBe('Team 开发中 · 无需操作')
    expect(turnOf(c, makeItem({ status: 'running', question_id: 'q1' })).label).toBe('等待你答复')
    expect(turnOf(c, makeItem({ status: 'running', question_id: 'q1' })).phase).toBe('waiting_you')
    expect(turnOf(c, makeItem({ status: 'needs_input' })).label).toBe('待人工确认')
    expect(turnOf(c, makeItem({ status: 'needs_input', result: { kind: 'needs_input', question: '继续吗？', wait_id: 'a' } })).label).toBe('等待你答复')
    expect(turnOf(c, makeItem({ status: 'needs_input', result: { kind: 'failed', detail: '超时' } })).label).toBe('执行失败')
    // #1006/F1: the conversation phase uses the shared classification — a
    // no_changes handback is a human decision to confirm, matching the
    // detail's 待人工确认 instead of the old local 无需改动 wording.
    expect(turnOf(c, makeItem({ status: 'needs_input', result: { kind: 'no_changes', detail: '已满足' } })).label).toBe('待人工确认')
    expect(turnOf(c, makeItem({ status: 'needs_input', question_id: 'hold-1' })).label).toBe('待人工确认')
    expect(turnOf(c, makeItem({ status: 'approval' })).label).toBe('待批准交付')
    expect(turnOf(c, makeItem({ status: 'closed' })).label).toBe('已交付')
    expect(turnOf(c, makeItem({ status: 'paused' })).label).toBe('已暂停')
  })
})

describe('sortConversations', () => {
  it('pins waiting-for-you and pending-approval conversations to the top', () => {
    const waiting = makeConv({ id: 'w', issue_id: '1' })
    const approval = makeConv({ id: 'a', issue_id: '2' })
    const old = makeConv({ id: 'o', issue_id: '3' })
    const fresh = makeConv({ id: 'f' })
    const items = [
      makeItem({ issue: { id: '1', title: 'x', body: '' }, status: 'needs_input' }),
      makeItem({ issue: { id: '2', title: 'y', body: '' }, status: 'approval' }),
      makeItem({ issue: { id: '3', title: 'z', body: '' }, status: 'running' }),
    ]
    const itemOf = (c: ReturnType<typeof makeConv>) => items.find((i) => i.issue.id === c.issue_id)
    expect(needsUserTurn(itemOf(waiting))).toBe(true)
    expect(needsUserTurn(itemOf(approval))).toBe(true)
    const sorted = sortConversations([old, fresh, approval, waiting], itemOf)
    // Waiting/approval conversations go first, newest-first order preserved
    // within groups (the server already sorts newest first).
    expect(sorted.map((c) => c.id)).toEqual(['a', 'w', 'o', 'f'])
  })
})

describe('convTitle', () => {
  it('uses the first sentence of the opening message before an issue exists', () => {
    const c = makeConv({ messages: [{ at: '', role: 'user', text: '加一个导出按钮。另外还要支持 CSV。' }] })
    expect(convTitle(c)).toBe('加一个导出按钮。')
  })

  it('uses the issue title with #id after binding', () => {
    const c = makeConv({ issue_id: '42', drafts: [{ version: 1, title: '旧草稿', body: '', at: '' }] })
    expect(convTitle(c, makeItem())).toBe('#42 登录页记住我')
    expect(convTitle(c)).toBe('#42 旧草稿')
  })
})

describe('devDividerApplies', () => {
  const confirms = { 1: { issue_id: '42', at: '2025-01-01T02:00:00Z' } }

  it('sits before the first message after confirmation', () => {
    const c = makeConv({
      issue_id: '42',
      confirms,
      messages: [
        { at: '2025-01-01T01:00:00Z', role: 'user', text: 'a' },
        { at: '2025-01-01T03:00:00Z', role: 'user', text: 'b' },
      ],
    })
    expect(devDividerApplies(c, c.messages, 0)).toBe(false)
    expect(devDividerApplies(c, c.messages, 1)).toBe(true)
    expect(devDividerApplies(c, c.messages, 2)).toBe(false)
  })

  it('sits at the end when no development message exists yet', () => {
    const c = makeConv({ issue_id: '42', confirms, messages: [{ at: '2025-01-01T01:00:00Z', role: 'user', text: 'a' }] })
    expect(devDividerApplies(c, c.messages, 1)).toBe(true)
  })

  it('compares parsed instants, not ISO strings (mixed offsets)', () => {
    // Confirm receipt in +08:00, server announce in UTC Z: lexicographic
    // comparison would wrongly place the announce before the receipt.
    const c = makeConv({
      issue_id: '42',
      confirms: { 1: { issue_id: '42', at: '2026-12-22T20:16:05.077682195+08:00' } },
      messages: [
        { at: '2026-12-22T19:50:00+08:00', role: 'user', text: '需求' },
        { at: '2026-12-22T12:16:05.249570552Z', role: 'server', text: '已创建 Issue #42' },
        { at: '2026-12-22T12:20:00Z', role: 'assistant', text: '开发回复' },
      ],
    })
    expect(devDividerIndex(c, c.messages)).toBe(1)
    expect(c.messages.filter((_, i) => devDividerApplies(c, c.messages, i)).length).toBe(1)
    expect(devDividerApplies(c, c.messages, c.messages.length)).toBe(false)
  })
})
