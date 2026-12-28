import { parseReplayReport } from '../replay/parse'
import { buildTeamDetailData } from './teamModel'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import TeamDialog from './TeamDialog'
import { makeGroup, makeMember, makeTeamData, makeUsageDetail } from './testFixtures'

const detailSpy = vi.hoisted(() => ({ props: [] as any[], seq: 0 }))

vi.mock('./TeamMemberDetail', async () => {
  const React = await import('react')
  return {
    default: (props: any) => {
      const [instance] = React.useState(() => ++detailSpy.seq)
      const [note, setNote] = React.useState('')
      detailSpy.props.push(props)
      return React.createElement(
        'div',
        {
          'data-testid': 'mock-member-detail',
          'data-instance': String(instance),
          'data-session': props.member.session,
          'data-id': props.member.id,
        },
        React.createElement(
          'div',
          { 'data-testid': 'mock-detail-usage' },
          props.usageDetails === undefined
            ? 'undefined'
            : props.usageDetails.length === 0
              ? 'none'
              : props.usageDetails.map((d: any) => d.fact.request_id ?? '').join(','),
        ),
        React.createElement('div', { 'data-testid': 'mock-detail-error' }, props.usageError ?? 'none'),
        React.createElement(
          'div',
          { 'data-testid': 'mock-detail-loading' },
          String(props.usageLoading),
        ),
        React.createElement('input', {
          'aria-label': 'mock-note',
          value: note,
          onChange: (e: any) => setNote(e.target.value),
        }),
        React.createElement('button', { type: 'button', onClick: props.onClose }, '模拟成员返回'),
        React.createElement(
          'button',
          {
            type: 'button',
            onClick: () =>
              props.onLocate?.({
                view: 'logs',
                locate: { project: props.project, issue: props.issue, agent: props.member.id },
              }),
          },
          '模拟定位',
        ),
        React.createElement(
          'button',
          {
            type: 'button',
            onClick: () => props.onOpenIssue?.(props.project, props.issue),
          },
          '模拟打开工单',
        ),
      )
    },
  }
})

function busyDialogData() {
  return makeTeamData({
    usage: {
      requests: 2,
      reported: 2,
      true_zero: 0,
      missing: 0,
      input_tokens: 300,
      output_tokens: 60,
      gaps: [{ scope: 'journal:u1', reason: 'unreadable' }],
    },
    notices: [
      {
        section: 'usage',
        message: '成员调用明细读取超时',
        request: 'GET /api/usage?agent=w1',
        member: { session: 'sess-2', id: 'w1' },
      },
      {
        section: 'usage',
        message: '另一成员用量失败',
        member: { session: 'sess-2', id: 'w2' },
      },
      { section: 'usage', message: '整体用量提示' },
      { section: 'runtime', message: '运行提示' },
    ],
    usageDetails: [
      makeUsageDetail({
        record_key: 'sess-2',
        agent: 'w1',
        project: 'demo',
        issue: '42',
        fact: { request_id: 'valid-w1' },
      }),
      makeUsageDetail({
        record_key: 'sess-2',
        agent: 'w1',
        project: 'other',
        issue: '42',
        fact: { request_id: 'wrong-project' },
      }),
      makeUsageDetail({
        record_key: 'sess-2',
        agent: 'w1',
        project: 'demo',
        issue: '99',
        fact: { request_id: 'wrong-issue' },
      }),
      makeUsageDetail({
        record_channel: 'web',
        record_key: 'sess-2',
        agent: 'w1',
        fact: { request_id: 'wrong-channel' },
      }),
      makeUsageDetail({
        record_key: 'sess-1',
        agent: 'w1',
        fact: { request_id: 'wrong-session' },
      }),
      makeUsageDetail({
        record_key: 'sess-2',
        agent: 'w2',
        fact: { request_id: 'other-agent' },
      }),
      makeUsageDetail({
        record_key: '',
        agent: 'w1',
        fact: { request_id: 'empty-session' },
      }),
      makeUsageDetail({
        record_key: 'sess-2',
        agent: 'lead',
        fact: { request_id: 'valid-lead' },
      }),
    ],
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
            state: 'idle',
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
              { id: 'a1', time: '2026-03-01T02:00:00Z', kind: 'assign', text: '第二条' },
              { id: 'a2', time: '2026-03-01T04:00:00Z', kind: 'asked', text: '最新一条' },
              { id: 'a3', time: '2026-03-01T03:00:00Z', kind: 'decision', text: '第三条' },
              { id: 'a0', time: '2026-03-01T01:00:00Z', kind: 'stop', text: '第四条不应显示' },
            ],
          }),
          makeMember({
            session: 'sess-2',
            id: 'w1',
            role: 'worker',
            name: '夏',
            state: 'running',
            elapsedSeconds: 65,
            cumulativeSeconds: 125,
            latestModel: { model: 'Claude Sonnet', source: 'last-reported' },
            usage: {
              requests: 2,
              reported: 1,
              true_zero: 0,
              missing: 1,
              input_tokens: 100,
              output_tokens: 20,
            },
            actions: [{ id: 'b1', time: '2026-03-01T03:10:00Z', kind: 'done', text: '提交成果' }],
          }),
          makeMember({
            session: 'sess-2',
            id: 'w2',
            role: 'worker',
            name: '周',
            state: 'idle',
            elapsedSeconds: 0,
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
        ],
      }),
      makeGroup({
        session: 'sess-1',
        current: false,
        members: [
          makeMember({
            session: 'sess-1',
            id: 'lead',
            role: 'lead',
            name: '沈',
            actions: [
              { id: 'old', time: '2026-02-28T11:00:00Z', kind: 'asked', text: '上次团队问题' },
            ],
          }),
        ],
      }),
    ],
  })
}

beforeEach(() => {
  detailSpy.props.length = 0
  detailSpy.seq = 0
})

describe('TeamDialog', () => {
  it('shows the issue summary, all members, run groups and up to three newest actions', () => {
    render(
      <TeamDialog project="demo" issue="42" data={busyDialogData()} onClose={vi.fn()} />,
    )
    const dialog = screen.getByRole('dialog')
    expect(dialog).toHaveAttribute('aria-label', expect.stringContaining('团队详情 · demo #42'))
    const summary = screen.getByTestId('team-dialog-summary')
    expect(summary).toHaveTextContent('项目')
    expect(summary).toHaveTextContent('demo')
    expect(summary).toHaveTextContent('工单')
    expect(summary).toHaveTextContent('#42')
    expect(summary).toHaveTextContent('Runner')
    expect(summary).toHaveTextContent('linux-01（r1）')
    expect(summary).toHaveTextContent('首次开始')
    expect(summary).toHaveTextContent('累计运行')
    expect(summary).toHaveTextContent('10 分钟')
    expect(summary).toHaveTextContent('已报总量')
    expect(summary).toHaveTextContent('360 Tokens · 用量归档缺口 1 处')

    expect(screen.getByTestId('team-dialog-body')).toHaveClass('overflow-y-auto')
    const groups = screen.getAllByTestId('team-dialog-group')
    expect(groups).toHaveLength(2)
    expect(groups[0]).toHaveAttribute('data-current', 'true')
    expect(groups[0]).toHaveTextContent('本轮团队')
    expect(groups[0]).toHaveTextContent('session sess-2')
    expect(groups[1]).toHaveTextContent('上次团队')
    expect(groups[1]).toHaveTextContent('session sess-1')

    // Four current members (>3) plus the previous run member are all listed.
    expect(screen.getAllByTestId('team-member')).toHaveLength(5)
    const lead = within(groups[0]).getAllByTestId('team-member')[0]
    const actions = within(lead).getAllByTestId('team-action')
    expect(actions).toHaveLength(3)
    expect(actions[0]).toHaveTextContent('最新一条')
    expect(actions[0]).toHaveTextContent('提问')
    expect(actions[1]).toHaveTextContent('第三条')
    expect(actions[1]).toHaveTextContent('审查结论')
    expect(actions[2]).toHaveTextContent('第二条')
    expect(lead).not.toHaveTextContent('第四条不应显示')
  })

  it('shows member-scoped usage details and local usage errors in TeamMemberDetail', async () => {
    const user = userEvent.setup()
    const onLocate = vi.fn()
    const onOpenIssue = vi.fn()
    render(
      <TeamDialog
        project="demo"
        issue="42"
        data={busyDialogData()}
        onClose={vi.fn()}
        onLocate={onLocate}
        onOpenIssue={onOpenIssue}
      />,
    )
    const rows = screen.getAllByTestId('team-member')
    const w1 = rows.find(
      (r) => r.getAttribute('data-member-session') === 'sess-2' && r.getAttribute('data-member-id') === 'w1',
    )!
    await user.click(within(w1).getByRole('button', { name: /查看成员详情/ }))
    expect(screen.getByTestId('team-dialog')).toHaveTextContent('成员详情')
    const detail = screen.getByTestId('mock-member-detail')
    expect(detail).toHaveAttribute('data-session', 'sess-2')
    expect(detail).toHaveAttribute('data-id', 'w1')
    expect(screen.getByTestId('mock-detail-usage')).toHaveTextContent('valid-w1')
    expect(screen.getByTestId('mock-detail-usage')).not.toHaveTextContent('wrong-project')
    expect(screen.getByTestId('mock-detail-usage')).not.toHaveTextContent('wrong-issue')
    expect(screen.getByTestId('mock-detail-usage')).not.toHaveTextContent('other-agent')
    expect(screen.getByTestId('mock-detail-usage')).not.toHaveTextContent('empty-session')
    const localError = screen.getByTestId('mock-detail-error')
    expect(localError).toHaveTextContent('成员调用明细读取超时')
    expect(localError).toHaveTextContent('GET /api/usage?agent=w1')
    expect(localError).toHaveTextContent('整体用量提示')
    expect(localError).toHaveTextContent('用量归档缺口')
    expect(localError).not.toHaveTextContent('另一成员用量失败')
    expect(localError).not.toHaveTextContent('运行提示')
    expect(screen.getByTestId('mock-detail-loading')).toHaveTextContent('false')

    await user.click(screen.getByRole('button', { name: '模拟定位' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: { project: 'demo', issue: '42', agent: 'w1' },
    })
    await user.click(screen.getByRole('button', { name: '模拟打开工单' }))
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '42')
  })

  it('resets detail state on member/session switch and returns to the overview without closing', async () => {
    const user = userEvent.setup()
    const onClose = vi.fn()
    render(
      <TeamDialog project="demo" issue="42" data={busyDialogData()} onClose={onClose} />,
    )
    const rows = () => screen.getAllByTestId('team-member')
    const findRow = (session: string, id: string) =>
      rows().find(
        (r) =>
          r.getAttribute('data-member-session') === session &&
          r.getAttribute('data-member-id') === id,
      )!

    await user.click(within(findRow('sess-2', 'lead')).getByRole('button', { name: /查看成员详情/ }))
    expect(screen.getByTestId('mock-detail-usage')).toHaveTextContent('valid-lead')
    const firstInstance = screen.getByTestId('mock-member-detail').getAttribute('data-instance')
    await user.type(screen.getByLabelText('mock-note'), 'draft-A')

    await user.click(screen.getByRole('button', { name: '模拟成员返回' }))
    expect(screen.queryByTestId('mock-member-detail')).not.toBeInTheDocument()
    expect(screen.getByTestId('team-dialog-overview')).toBeInTheDocument()
    expect(onClose).not.toHaveBeenCalled()

    await user.click(within(findRow('sess-2', 'w1')).getByRole('button', { name: /查看成员详情/ }))
    const secondInstance = screen.getByTestId('mock-member-detail').getAttribute('data-instance')
    expect(secondInstance).not.toBe(firstInstance)
    expect(screen.getByLabelText('mock-note')).toHaveValue('')
    expect(screen.getByTestId('mock-detail-usage')).toHaveTextContent('valid-w1')
    expect(screen.getByTestId('mock-detail-error')).not.toHaveTextContent('另一成员用量失败')

    await user.click(screen.getByRole('button', { name: '返回团队概览' }))
    expect(screen.queryByTestId('mock-member-detail')).not.toBeInTheDocument()
    expect(onClose).not.toHaveBeenCalled()

    // Same member id in the previous run is a different key and remounts.
    await user.click(within(findRow('sess-1', 'lead')).getByRole('button', { name: /查看成员详情/ }))
    const pastInstance = screen.getByTestId('mock-member-detail').getAttribute('data-instance')
    expect(pastInstance).not.toBe(secondInstance)
    expect(screen.getByTestId('mock-member-detail')).toHaveAttribute('data-session', 'sess-1')
    expect(screen.getByTestId('mock-detail-usage')).toHaveTextContent('none')
    expect(screen.getByLabelText('mock-note')).toHaveValue('')
  })

  it('honors initialMember and resets open member when the scope changes', async () => {
    const user = userEvent.setup()
    const data42 = busyDialogData()
    const { rerender } = render(
      <TeamDialog
        project="demo"
        issue="42"
        data={data42}
        initialMember={{ session: 'sess-2', id: 'w1' }}
        onClose={vi.fn()}
      />,
    )
    expect(screen.getByTestId('mock-member-detail')).toHaveAttribute('data-id', 'w1')
    const firstInstance = screen.getByTestId('mock-member-detail').getAttribute('data-instance')
    await user.type(screen.getByLabelText('mock-note'), 'draft-scope')

    const data43 = makeTeamData({
      issue: '43',
      groups: [
        makeGroup({
          session: 'sess-3',
          current: true,
          members: [makeMember({ session: 'sess-3', id: 'w9', role: 'worker', name: '新成员' })],
        }),
      ],
    })
    rerender(
      <TeamDialog
        project="demo"
        issue="43"
        data={data43}
        initialMember={{ session: 'sess-3', id: 'w9' }}
        onClose={vi.fn()}
      />,
    )
    const next = screen.getByTestId('mock-member-detail')
    expect(next).toHaveAttribute('data-session', 'sess-3')
    expect(next).toHaveAttribute('data-id', 'w9')
    expect(next.getAttribute('data-instance')).not.toBe(firstInstance)
    expect(screen.getByLabelText('mock-note')).toHaveValue('')
    expect(screen.getByTestId('team-dialog')).toHaveTextContent('#43')
    expect(screen.getByTestId('team-dialog')).not.toHaveTextContent('old')

    rerender(
      <TeamDialog
        project="demo"
        issue="43"
        data={data43}
        initialMember={null}
        onClose={vi.fn()}
      />,
    )
    expect(screen.queryByTestId('mock-member-detail')).not.toBeInTheDocument()
    expect(screen.getByTestId('team-dialog-overview')).toHaveTextContent('新成员')
  })

  it('closes via button, Escape and backdrop, and returns detail without closing', async () => {
    const user = userEvent.setup()
    const onClose = vi.fn()
    render(
      <TeamDialog
        project="demo"
        issue="42"
        data={busyDialogData()}
        initialMember={{ session: 'sess-2', id: 'w1' }}
        onClose={onClose}
      />,
    )
    await user.click(screen.getByRole('button', { name: '关闭' }))
    expect(onClose).toHaveBeenCalledTimes(1)

    fireEvent.keyDown(window, { key: 'Escape' })
    expect(onClose).toHaveBeenCalledTimes(2)

    fireEvent.mouseDown(screen.getByTestId('team-dialog-backdrop'))
    expect(onClose).toHaveBeenCalledTimes(3)

    await user.click(screen.getByRole('button', { name: '返回团队概览' }))
    expect(screen.getByTestId('team-dialog-overview')).toBeInTheDocument()
    expect(onClose).toHaveBeenCalledTimes(3)
  })

  it('retains verified data on read error, supports retry, and rejects mismatched scope', async () => {
    const user = userEvent.setup()
    const onRetry = vi.fn()
    const { rerender } = render(
      <TeamDialog
        project="demo"
        issue="42"
        data={busyDialogData()}
        loading
        error="团队读取超时"
        onRetry={onRetry}
        onClose={vi.fn()}
      />,
    )
    expect(screen.getByTestId('team-dialog-error')).toHaveTextContent('团队读取超时')
    expect(screen.getByTestId('team-dialog-refreshing')).toBeInTheDocument()
    expect(screen.getAllByTestId('team-member')).toHaveLength(5)
    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(onRetry).toHaveBeenCalledTimes(1)

    const wrong = busyDialogData()
    wrong.project = 'other'
    rerender(
      <TeamDialog project="demo" issue="42" data={wrong} onClose={vi.fn()} />,
    )
    expect(screen.getByTestId('team-dialog-scope-error')).toHaveTextContent(
      '团队数据与当前项目/工单不一致',
    )
    expect(screen.queryByTestId('team-member')).not.toBeInTheDocument()

    rerender(<TeamDialog project="demo" issue="42" loading onClose={vi.fn()} />)
    expect(screen.getByTestId('team-dialog-loading')).toBeInTheDocument()
    rerender(<TeamDialog project="demo" issue="42" data={null} onClose={vi.fn()} />)
    expect(screen.getByTestId('team-dialog-empty')).toHaveTextContent('暂无团队数据')
  })

  it('passes loading to detail and renders incomplete member facts as unknown', async () => {
    const user = userEvent.setup()
    const data = busyDialogData()
    data.archiveIncomplete = true
    const { rerender } = render(
      <TeamDialog
        project="demo"
        issue="42"
        data={data}
        initialMember={{ session: 'sess-2', id: 'w2' }}
        loading
        onClose={vi.fn()}
      />,
    )
    expect(screen.getByTestId('mock-detail-loading')).toHaveTextContent('true')
    // Back to overview: incomplete data must not call an unexecuted member
    // "尚未执行"; its absence is unconfirmed.
    await user.click(screen.getByRole('button', { name: '返回团队概览' }))
    const w2 = screen
      .getAllByTestId('team-member')
      .find((r) => r.getAttribute('data-member-id') === 'w2')!
    expect(w2).not.toHaveTextContent('尚未执行')
    expect(w2).toHaveTextContent('时长未确认')
    expect(screen.getByTestId('team-notices')).toHaveTextContent('协作记录归档不完整')

    rerender(
      <TeamDialog
        project="demo"
        issue="42"
        data={busyDialogData()}
        initialMember={{ session: 'sess-2', id: 'w2' }}
        onClose={vi.fn()}
      />,
    )
    const w2Fresh = screen
      .getAllByTestId('team-member')
      .find((r) => r.getAttribute('data-member-id') === 'w2')!
    await user.click(within(w2Fresh).getByRole('button', { name: /查看成员详情/ }))
    expect(screen.getByTestId('mock-member-detail')).toBeInTheDocument()
    expect(screen.getByTestId('mock-detail-loading')).toHaveTextContent('false')
  })
})

it('shows member names and the latest assignment for each archived worker', () => {
  const report = parseReplayReport({
    project: 'demo', issue: '42', review: { rounds: [], ready: false },
    members: [
      { session: 'last', id: 'docs', role: 'worker', rounds: [
        { round: 2, assigned: true, task: '修正飞书说明' },
        { round: 1, assigned: true, task: '检查旧文档' },
      ] },
      { session: 'last', id: 'handoff', role: 'worker', name: '夏', rounds: [
        { round: 1, assigned: true, task: '验证回执恢复' },
      ] },
    ],
  }, 'demo', '42')!
  const data = buildTeamDetailData({ project: 'demo', issue: '42', report })
  render(<TeamDialog project="demo" issue="42" data={data} onClose={vi.fn()} />)
  const rows = screen.getAllByTestId('team-member')
  const docs = within(rows[0])
  expect(docs.getByTestId('team-member-heading')).toHaveTextContent(/^docs$/)
  expect(docs.getByTestId('team-member-identity')).toHaveTextContent('Worker')
  expect(docs.getByText('修正飞书说明')).toBeVisible()
  expect(screen.queryByText('检查旧文档')).toBeNull()
  const handoff = within(rows[1])
  expect(handoff.getByTestId('team-member-heading')).toHaveTextContent(/^夏$/)
  expect(handoff.getByText('验证回执恢复')).toBeVisible()
})
