import { describe, expect, it, vi } from 'vitest'
import { act, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import TeamRail from './TeamRail'
import { makeGroup, makeMember, makeTeamData } from './testFixtures'

function busyData() {
  return makeTeamData({
    groups: [
      makeGroup({
        session: 'sess-2',
        current: true,
        run: {
          session: 'sess-2',
          start: { started_at: '2026-03-01T01:30:00Z', kind: 'team-start' },
          seconds: 420,
        },
        members: [
          makeMember({
            session: 'sess-2',
            id: 'lead',
            role: 'lead',
            name: '沈',
            specialist: 'lead-def',
            version: 'v2',
            active: true,
            state: 'idle',
            activity: '等待答复',
            elapsedSeconds: 120,
            cumulativeSeconds: 300,
            latestModel: { model: 'GPT-5', provider: 'OpenAI', source: 'snapshot' },
            usage: {
              requests: 2,
              reported: 2,
              true_zero: 0,
              missing: 0,
              input_tokens: 100,
              output_tokens: 20,
            },
            actions: [
              { id: 'a1', time: '2026-03-01T03:00:00Z', kind: 'asked', text: '允许自动切换吗？' },
              { id: 'a0', time: '2026-03-01T02:00:00Z', kind: 'assign', text: '旧动作不应出现在右栏' },
            ],
          }),
          makeMember({
            session: 'sess-2',
            id: 'w1',
            role: 'worker',
            name: '夏',
            goal: '合并重复事件',
            state: 'running',
            activity: '按事件 ID 合并',
            elapsedSeconds: 65,
            cumulativeSeconds: 125,
            latestModel: {
              model: 'Claude Sonnet',
              provider: 'Anthropic',
              source: 'last-reported',
              occurred_at: '2026-03-01T02:30:00Z',
            },
            usage: {
              requests: 2,
              reported: 1,
              true_zero: 0,
              missing: 1,
              input_tokens: 100,
              output_tokens: 20,
            },
            actions: [
              { id: 'b2', time: '2026-03-01T03:05:00Z', kind: 'command' },
              { id: 'b1', time: '2026-03-01T02:50:00Z', kind: 'done', text: '旧提交内容' },
            ],
          }),
          makeMember({
            session: 'sess-2',
            id: 'w2',
            role: 'worker',
            name: '周',
            state: 'idle',
            elapsedSeconds: 0,
            cumulativeSeconds: 0,
            usage: {
              requests: 1,
              reported: 0,
              true_zero: 1,
              missing: 0,
              input_tokens: 0,
              output_tokens: 0,
            },
            actions: [],
          }),
          makeMember({
            session: 'sess-2',
            id: 'r1',
            role: 'reviewer',
            name: '林',
            state: 'queued',
            elapsedSeconds: 0,
            actions: [],
          }),
          makeMember({
            session: 'sess-2',
            id: 'r2',
            role: 'reviewer',
            name: '尧',
            actions: [],
          }),
        ],
      }),
      makeGroup({
        session: 'sess-1',
        current: false,
        run: {
          session: 'sess-1',
          start: { started_at: '2026-02-28T10:00:00Z', kind: 'team-start' },
          seconds: 180,
        },
        members: [
          makeMember({
            session: 'sess-1',
            id: 'lead',
            role: 'lead',
            name: '沈',
            latestModel: { model: 'GPT-4', source: 'last-reported' },
            usage: {
              requests: 1,
              reported: 1,
              true_zero: 0,
              missing: 0,
              input_tokens: 40,
            },
            actions: [
              { id: 'old', time: '2026-02-28T11:00:00Z', kind: 'asked', text: '上次团队问题' },
            ],
          }),
        ],
      }),
    ],
  })
}

describe('TeamRail', () => {
  it('advances the shared issue clock and stops when a refreshed item has no open segment', () => {
    vi.useFakeTimers()
    try {
      const start = '2026-03-01T02:00:00Z'
      vi.setSystemTime(new Date(start))
      const rail = (runStartedAt?: string) => (
        <TeamRail
          project="demo"
          issue="42"
          data={{ ...busyData(), runSeconds: 600, runStartedAt, runUntil: '2026-03-01T02:01:05Z' }}
          onOpenTeam={() => {}}
        />
      )
      const { rerender } = render(rail(start))
      const summary = screen.getByTestId('team-rail-summary')
      expect(summary).toHaveTextContent('10 分钟')
      act(() => vi.advanceTimersByTime(60_000))
      expect(summary).toHaveTextContent('11 分钟')
      act(() => vi.advanceTimersByTime(60_000))
      expect(summary).toHaveTextContent('11 分钟')
      rerender(rail())
      act(() => vi.advanceTimersByTime(60_000))
      expect(summary).toHaveTextContent('10 分钟')
    } finally {
      vi.useRealTimers()
    }
  })

  it('shows issue summary, re-claim groups and every member fact with only the latest action', async () => {
    const user = userEvent.setup()
    const onOpenTeam = vi.fn()
    const onSelectMember = vi.fn()
    const onLocate = vi.fn()
    render(
      <TeamRail
        project="demo"
        issue="42"
        data={busyData()}
        onOpenTeam={onOpenTeam}
        onSelectMember={onSelectMember}
        onLocate={onLocate}
      />,
    )

    const summary = screen.getByTestId('team-rail-summary')
    expect(summary).toHaveTextContent('Runner')
    expect(summary).toHaveTextContent('linux-01（r1）')
    expect(summary).toHaveTextContent('首次开始')
    expect(summary).toHaveTextContent('累计运行')
    expect(summary).toHaveTextContent('10 分钟')
    expect(summary).toHaveTextContent('已报 Tokens')
    expect(summary).toHaveTextContent('360 Tokens')

    const groups = screen.getAllByTestId('team-rail-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveAttribute('data-current', 'true')
    expect(groups[0]).toHaveAttribute('data-session', 'sess-2')
    expect(groups[0]).toHaveTextContent('本轮团队')
    expect(groups[0]).toHaveTextContent('session sess-2')
    expect(groups[0]).toHaveTextContent('本轮开始')
    expect(groups[0]).toHaveTextContent('本轮时长 7 分钟')
    expect(groups[1]).toHaveAttribute('data-current', 'false')
    expect(groups[1]).toHaveTextContent('上次团队')
    expect(groups[1]).toHaveTextContent('session sess-1')

    // All members (including >3 and same-role duplicates) stay individually visible.
    const rows = screen.getAllByTestId('team-member')
    expect(rows).toHaveLength(6)
    const currentRows = within(groups[0]).getAllByTestId('team-member')
    expect(currentRows).toHaveLength(5)

    const lead = currentRows[0]
    expect(within(lead).getByTestId('team-member-heading')).toHaveTextContent(/^沈$/)
    expect(within(lead).getByTestId('team-member-identity')).toHaveTextContent('Lead')
    expect(lead).toHaveTextContent('成员 ID lead · 专业 lead-def · 版本 v2')
    expect(lead).toHaveTextContent('空闲 · 等待答复')
    expect(lead).toHaveTextContent('当前模型：GPT-5 · OpenAI')
    expect(within(lead).getByTestId('team-member-duration')).toHaveTextContent('本轮 2 分钟')
    expect(within(lead).getByTestId('team-member-duration')).toHaveTextContent('累计 5 分钟')
    expect(within(lead).getByTestId('team-member-usage')).toHaveTextContent('120 Tokens')
    const leadActions = within(lead).getAllByTestId('team-action')
    expect(leadActions).toHaveLength(1)
    expect(leadActions[0]).toHaveTextContent('提问')
    expect(leadActions[0]).toHaveTextContent('允许自动切换吗？')
    expect(lead).not.toHaveTextContent('旧动作不应出现在右栏')

    const worker = currentRows[1]
    expect(within(worker).getByTestId('team-member-heading')).toHaveTextContent(/^夏$/)
    expect(within(worker).getByTestId('team-member-identity')).toHaveTextContent('Worker')
    expect(worker).toHaveTextContent('目标：合并重复事件')
    expect(worker).toHaveTextContent('执行中 · 按事件 ID 合并')
    expect(worker).toHaveTextContent('最近已报模型：')
    expect(worker).toHaveTextContent('Claude Sonnet')
    expect(worker).toHaveTextContent('本轮 1 分钟 · 累计 2 分钟')
    expect(worker).toHaveTextContent('120 Tokens · 部分缺报')
    expect(worker).toHaveTextContent('请求 2 次 · 已报 1 次')
    const workerActions = within(worker).getAllByTestId('team-action')
    expect(workerActions).toHaveLength(1)
    expect(workerActions[0]).toHaveTextContent('命令')
    expect(workerActions[0]).toHaveTextContent('内容未记录')
    expect(worker).not.toHaveTextContent('旧提交内容')

    const workerNoActions = currentRows[2]
    expect(workerNoActions).toHaveTextContent('暂无可查看的动作')
    expect(workerNoActions).toHaveTextContent('0 Tokens（真实零）')

    const reviewerWaiting = currentRows[3]
    expect(within(reviewerWaiting).getByTestId('team-member-heading')).toHaveTextContent(/^林$/)
    expect(within(reviewerWaiting).getByTestId('team-member-identity')).toHaveTextContent('Reviewer')
    expect(reviewerWaiting).toHaveTextContent('排队')
    expect(reviewerWaiting).toHaveTextContent('模型未上报')
    expect(within(reviewerWaiting).getByTestId('team-member-duration')).toHaveTextContent(
      '尚未执行',
    )
    expect(within(reviewerWaiting).getByTestId('team-member-actions-empty')).toHaveTextContent(
      '尚未执行',
    )

    const reviewer2 = currentRows[4]
    expect(within(reviewer2).getByTestId('team-member-heading')).toHaveTextContent(/^尧$/)
    expect(within(reviewer2).getByTestId('team-member-identity')).toHaveTextContent('Reviewer')
    expect(reviewer2).toHaveTextContent('状态未记录')
    expect(reviewer2).toHaveAttribute('data-member-id', 'r2')

    // Previous run keeps the same-named Lead in its own session group.
    const pastLead = within(groups[1]).getByTestId('team-member')
    expect(pastLead).toHaveAttribute('data-member-session', 'sess-1')
    expect(pastLead).toHaveTextContent('上次团队问题')

    await user.click(screen.getByRole('button', { name: '查看团队详情' }))
    expect(onOpenTeam).toHaveBeenCalledTimes(1)

    await user.click(within(lead).getByRole('button', { name: /查看成员详情/ }))
    expect(onSelectMember).toHaveBeenCalledWith({ session: 'sess-2', id: 'lead' })

    await user.click(within(lead).getByRole('button', { name: '定位成员日志' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: { project: 'demo', issue: '42', session: 'sess-2', agent: 'lead' },
    })
    await user.click(within(lead).getByRole('button', { name: '查看成员用量' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'usage',
      locate: { project: 'demo', issue: '42', agent: 'lead' },
    })
  })

  it('keeps last verified content when a refresh fails and offers retry', async () => {
    const user = userEvent.setup()
    const onRetry = vi.fn()
    render(
      <TeamRail
        project="demo"
        issue="42"
        data={busyData()}
        loading
        error="团队读取延迟"
        onRetry={onRetry}
        onOpenTeam={vi.fn()}
      />,
    )
    expect(screen.getByTestId('team-rail-error')).toHaveTextContent('团队读取延迟')
    expect(screen.getByTestId('team-rail-refreshing')).toHaveTextContent('正在刷新团队信息')
    expect(screen.getAllByTestId('team-member')).toHaveLength(6)
    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(onRetry).toHaveBeenCalledTimes(1)
  })

  it('distinguishes loading, missing data and scope mismatch instead of showing stale members', () => {
    const { rerender } = render(
      <TeamRail project="demo" issue="42" loading onOpenTeam={vi.fn()} />,
    )
    expect(screen.getByTestId('team-rail-loading')).toHaveTextContent('正在读取团队信息')

    rerender(<TeamRail project="demo" issue="42" data={null} onOpenTeam={vi.fn()} />)
    expect(screen.getByTestId('team-rail-empty')).toHaveTextContent('暂无团队数据')

    rerender(
      <TeamRail
        project="demo"
        issue="42"
        data={busyData()}
        loading
        onOpenTeam={vi.fn()}
      />,
    )
    expect(screen.getByTestId('team-rail-refreshing')).toBeInTheDocument()

    const wrong = busyData()
    wrong.project = 'other'
    rerender(<TeamRail project="demo" issue="42" data={wrong} onOpenTeam={vi.fn()} />)
    expect(screen.getByTestId('team-rail-scope-error')).toHaveTextContent(
      '团队数据与当前项目/工单不一致',
    )
    expect(screen.queryByTestId('team-member')).not.toBeInTheDocument()
  })

  it('shows local gaps/notices and never writes unknown absences as unexecuted or zero', () => {
    const member = makeMember({
      session: 'sess-2',
      id: 'w1',
      role: 'worker',
      name: '夏',
      state: 'queued',
      elapsedSeconds: 0,
      actions: [],
    })
    const data = makeTeamData({
      archiveIncomplete: true,
      unattributed: 2,
      gaps: [{ scope: 'journal:evt-1', reason: 'unreadable', from: 'a', to: 'b' }],
      usage: {
        requests: 1,
        reported: 0,
        true_zero: 0,
        missing: 1,
        gaps: [{ scope: 'journal:usage-1', reason: 'missing original' }],
      },
      notices: [
        {
          section: 'snapshot',
          message: '实时快照读取失败',
          request: 'GET /api/status',
          member: { session: 'sess-2', id: 'w1' },
        },
      ],
      groups: [makeGroup({ session: 'sess-2', current: true, members: [member] })],
    })
    render(<TeamRail project="demo" issue="42" data={data} onOpenTeam={vi.fn()} />)
    expect(screen.getByTestId('team-rail')).toHaveTextContent('实时快照读取失败')
    expect(screen.getByTestId('team-rail')).toHaveTextContent('GET /api/status')
    expect(screen.getByTestId('team-rail')).toHaveTextContent('协作记录归档不完整')
    expect(screen.getByTestId('team-rail')).toHaveTextContent('journal:evt-1')
    expect(screen.getByTestId('team-rail')).toHaveTextContent('journal:usage-1')
    expect(screen.getByTestId('team-rail')).toHaveTextContent('2 条历史事件无法归属')
    const row = screen.getByTestId('team-member')
    expect(row).toHaveTextContent('时长未确认')
    expect(row).toHaveTextContent('用量未确认')
    expect(row).toHaveTextContent('动作记录未确认')
    expect(row).not.toHaveTextContent('尚未执行')
    expect(screen.getByTestId('team-rail')).not.toHaveTextContent('0 Tokens')
    expect(screen.getByTestId('team-rail')).not.toHaveTextContent('已停止')
  })

  it('keeps local failure notices alongside verified facts and handles empty groups', () => {
    const data = busyData()
    data.notices = [{ section: 'usage', message: '用量原文缺失', request: 'GET /api/usage' }]
    const { rerender } = render(
      <TeamRail project="demo" issue="42" data={data} onOpenTeam={vi.fn()} />,
    )
    expect(screen.getByTestId('team-notices')).toHaveTextContent('用量原文缺失')
    expect(within(screen.getAllByTestId('team-member')[0]).getByTestId('team-member-heading')).toHaveTextContent(/^沈$/)
    expect(within(screen.getAllByTestId('team-member')[0]).getByTestId('team-member-identity')).toHaveTextContent('Lead')

    rerender(
      <TeamRail
        project="demo"
        issue="42"
        data={makeTeamData({ groups: [], activeSession: 'sess-2' })}
        onOpenTeam={vi.fn()}
      />,
    )
    expect(screen.getByTestId('team-rail-members-empty')).toHaveTextContent(
      '本轮团队已开始，暂时没有成员上报记录',
    )
    rerender(
      <TeamRail
        project="demo"
        issue="42"
        data={makeTeamData({ groups: [], activeSession: undefined })}
        onOpenTeam={vi.fn()}
      />,
    )
    expect(screen.getByTestId('team-rail-members-empty')).toHaveTextContent(
      '暂无团队成员记录',
    )
  })
})
