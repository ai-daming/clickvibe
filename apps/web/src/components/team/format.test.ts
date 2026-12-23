import { describe, expect, it } from 'vitest'
import type { TeamMemberSummary } from './contracts'
import {
  actionContent,
  actionKindLabel,
  firstStartLabel,
  incompleteForMembers,
  memberActions,
  memberActionsEmptyText,
  memberDurationText,
  memberHasWork,
  memberModelDisplay,
  memberUsageDetails,
  memberUsageText,
  usageErrorForMember,
  usageTokenText,
} from './format'
import { makeMember, makeTeamData, makeUsageDetail } from './testFixtures'

describe('team format helpers', () => {
  it('attributes usage details strictly by team channel, exact session, agent and scope', () => {
    const valid = makeUsageDetail({ fact: { request_id: 'ok' } })
    const details = [
      valid,
      makeUsageDetail({ record_channel: 'web', fact: { request_id: 'web' } }),
      makeUsageDetail({ record_key: 'sess-2', fact: { request_id: 'other-session' } }),
      makeUsageDetail({ agent: 'w2', fact: { request_id: 'other-agent' } }),
      makeUsageDetail({ project: 'other', fact: { request_id: 'other-project' } }),
      makeUsageDetail({ issue: '99', fact: { request_id: 'other-issue' } }),
      makeUsageDetail({ record_key: '', fact: { request_id: 'empty-key' } }),
      makeUsageDetail({
        project: undefined,
        issue: undefined,
        fact: { request_id: 'no-scope-fields' },
      }),
    ]
    const scope = { project: 'demo', issue: '42' }
    const got = memberUsageDetails(details, scope, { session: 'sess-1', id: 'w1' })
    expect(got.map((d) => d.fact.request_id)).toEqual(['ok', 'no-scope-fields'])
    // Empty session or id never attributes anything, even if detail keys are empty.
    expect(memberUsageDetails(details, scope, { session: '', id: 'w1' })).toEqual([])
    expect(memberUsageDetails(details, scope, { session: '   ', id: 'w1' })).toEqual([])
    expect(memberUsageDetails(details, scope, { session: 'sess-1', id: '' })).toEqual([])
    expect(memberUsageDetails(undefined, scope, { session: 'sess-1', id: 'w1' })).toEqual([])
  })

  it('keeps reported, partial, missing and true-zero usage distinct', () => {
    expect(usageTokenText(undefined)).toBe('未记录')
    expect(
      usageTokenText({
        requests: 2,
        reported: 2,
        true_zero: 0,
        missing: 0,
        input_tokens: 100,
        output_tokens: 20,
        cache_read_tokens: 5,
      }),
    ).toBe('125 Tokens')
    expect(
      usageTokenText({
        requests: 2,
        reported: 1,
        true_zero: 0,
        missing: 1,
        input_tokens: 100,
        output_tokens: 20,
      }),
    ).toBe('120 Tokens · 部分缺报')
    expect(
      usageTokenText({ requests: 2, reported: 0, true_zero: 0, missing: 2 }),
    ).toBe('缺报 2 次')
    expect(
      usageTokenText({
        requests: 1,
        reported: 0,
        true_zero: 1,
        missing: 0,
        input_tokens: 0,
        output_tokens: 0,
      }),
    ).toBe('0 Tokens（真实零）')
    expect(
      usageTokenText({
        requests: 1,
        reported: 1,
        true_zero: 0,
        missing: 1,
        input_tokens: 10,
        output_tokens: 2,
        gaps: [{ scope: 'journal:x', reason: 'unreadable' }],
      }),
    ).toContain('用量归档缺口 1 处')
  })

  it('separates current model from last-reported and never guesses an absent one', () => {
    expect(
      memberModelDisplay(
        makeMember({
          session: 's1',
          id: 'w1',
          latestModel: { model: 'GPT-5', provider: 'OpenAI', source: 'snapshot' },
        }),
      ),
    ).toMatchObject({ label: '当前模型', value: 'GPT-5 · OpenAI' })
    expect(
      memberModelDisplay(
        makeMember({
          session: 's1',
          id: 'w1',
          latestModel: {
            model: 'Claude Sonnet',
            provider: 'Anthropic',
            source: 'last-reported',
            occurred_at: '2026-03-01T02:00:00Z',
          },
        }),
      ),
    ).toMatchObject({ label: '最近已报模型' })
    expect(memberModelDisplay(makeMember({ session: 's1', id: 'w1' }))).toEqual({
      label: '模型',
      value: '模型未上报',
    })
  })

  it('labels missing first starts honestly', () => {
    expect(firstStartLabel(undefined, 'unstarted')).toBe('尚未开始')
    expect(firstStartLabel(undefined, 'unproven')).toBe('未记录')
    expect(firstStartLabel(undefined, 'archive-unreadable')).toBe('归档不可读')
    expect(firstStartLabel(undefined, undefined)).toBe('未记录')
    expect(
      firstStartLabel(
        { started_at: '2026-03-01T01:00:00Z', kind: 'queue-verification' },
        undefined,
      ),
    ).toMatch(/^2026-03-01 /)
  })

  it('keeps current-round and cumulative durations separate and treats absence as unknown', () => {
    const worked = makeMember({
      session: 's1',
      id: 'w1',
      elapsedSeconds: 65,
      cumulativeSeconds: 125,
      usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 10 },
    })
    expect(memberDurationText(worked, false)).toContain('本轮 1 分钟')
    expect(memberDurationText(worked, false)).toContain('累计 2 分钟')
    const idle = makeMember({ session: 's1', id: 'w1' })
    expect(memberHasWork(idle)).toBe(false)
    expect(memberDurationText(idle, false)).toBe('尚未执行')
    expect(memberUsageText(idle, false)).toBe('尚未执行')
    expect(memberActionsEmptyText(idle, false)).toBe('尚未执行')
    // A failed/incomplete source must not be written as proven unexecuted.
    expect(memberDurationText(idle, true)).toBe('时长未确认')
    expect(memberUsageText(idle, true)).toBe('用量未确认')
    expect(memberActionsEmptyText(idle, true)).toBe('动作记录未确认')
    expect(memberHasWork(worked)).toBe(true)
  })

  it('sorts actions newest first by recorded time and caps the requested limit', () => {
    const worked = makeMember({
      session: 's1',
      id: 'w1',
      usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 5 },
      actions: [
        { id: 'old', time: '2026-03-01T01:00:00Z', kind: 'assign', text: '旧动作' },
        { id: 'new', time: '2026-03-01T03:00:00Z', kind: 'asked', text: '新动作' },
        { id: 'mid', time: '2026-03-01T02:00:00Z', kind: 'command' },
      ],
    })
    expect(memberActions(worked, 1).map((a) => a.id)).toEqual(['new'])
    expect(memberActions(worked, 3).map((a) => a.id)).toEqual(['new', 'mid', 'old'])
    expect(actionKindLabel('asked')).toBe('提问')
    expect(actionContent({ time: 't', kind: 'command' })).toBe('内容未记录')
    expect(
      actionContent({ time: 't', kind: 'message', to: 'lead' }),
    ).toContain('发给 lead')
    // An executed member without actions is distinct from an unexecuted one.
    const workNoActions = makeMember({
      session: 's1',
      id: 'w1',
      usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 5 },
    })
    expect(memberActionsEmptyText(workNoActions, false)).toBe('暂无可查看的动作')
  })

  it('builds member-scoped usage hints from matching notices and usage gaps only', () => {
    const data = makeTeamData({
      notices: [
        { section: 'usage', message: '成员用量读取失败', request: 'GET /api/usage?agent=w1', member: { session: 's1', id: 'w1' } },
        { section: 'usage', message: '另一成员失败', member: { session: 's1', id: 'w2' } },
        { section: 'usage', message: '整体用量提示' },
        { section: 'runtime', message: '运行提示' },
      ],
      usage: {
        requests: 1,
        reported: 1,
        true_zero: 0,
        missing: 0,
        input_tokens: 10,
        gaps: [{ scope: 'journal:1', reason: 'unreadable', from: 'a', to: 'b' }],
      },
    })
    const hint = usageErrorForMember(data, { session: 's1', id: 'w1' })
    expect(hint).toContain('成员用量读取失败')
    expect(hint).toContain('GET /api/usage?agent=w1')
    expect(hint).toContain('整体用量提示')
    expect(hint).toContain('用量归档缺口')
    expect(hint).not.toContain('另一成员失败')
    expect(hint).not.toContain('运行提示')
    expect(incompleteForMembers(data, false)).toBe(true)
    expect(incompleteForMembers(makeTeamData(), false)).toBe(false)
    expect(incompleteForMembers(makeTeamData(), true)).toBe(true)
  })

  it('does not treat an explicit queued member with zero elapsed as proven work', () => {
    const queued: TeamMemberSummary = makeMember({
      session: 's1',
      id: 'r1',
      role: 'reviewer',
      state: 'queued',
      elapsedSeconds: 0,
    })
    expect(memberHasWork(queued)).toBe(false)
    expect(memberUsageText(queued, false)).toBe('尚未执行')
  })
})
