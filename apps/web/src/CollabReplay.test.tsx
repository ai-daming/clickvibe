import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import CollabView from './components/CollabView'
import { jsonResponse } from './test/helpers'

// Replay-view tests for issue #646: real collaboration/review facts,
// timing semantics (real elapsed vs cumulative model time vs wait), rework,
// round-by-round review, approval versions/receipts, missing history,
// section-level failure isolation, and the on-demand log timeline.

const COLLAB = '/api/logs/collaboration?project=demo&issue=42'

const sha = (c: string) => c.repeat(40)
const digest = (c: string) => c.repeat(64)

function richReport() {
  return {
    project: 'demo',
    issue: '42',
    active_session: 'sess-current',
    unattributed: 2,
    members: [
      {
        id: 'lead',
        session: 'sess-current',
        role: 'lead',
        specialist: 'builtin',
        version: 'v1',
        active: true,
        messages: [{ with: 'dev', sent: 2, received: 1 }],
      },
      {
        id: 'dev',
        session: 'sess-current',
        role: 'worker',
        specialist: 'designer',
        name: '设计师',
        version: 'dv1',
        active: true,
        rounds: [
          {
            round: 1,
            assigned: true,
            done: true,
            task: '实现 X',
            summary: '完成第一轮',
            commits: [sha('a')],
            commands: 2,
          },
          {
            round: 2,
            assigned: true,
            done: true,
            task: '修复回归',
            summary: '回归已修复',
            commits: [sha('b')],
            failures: 1,
            stopped: true,
            commands: 1,
          },
        ],
        adoptions: [{ round: 1, candidate: sha('c'), commits: [sha('a')] }],
        artifacts: [
          {
            file: 'shared/report.md',
            digest: digest('e'),
            round: 1,
            artifact_status: 'archived',
            artifact_pinned: true,
          },
        ],
        messages: [{ with: 'review', sent: 1, received: 1 }],
      },
      {
        id: 'review',
        session: 'sess-current',
        role: 'reviewer',
        specialist: 'builtin',
        version: 'v1',
        active: true,
        reviews: [1],
      },
      {
        id: 'old',
        session: 'sess-old',
        role: 'worker',
        name: 'dev',
        rounds: [{ round: 1, task: '旧运行任务' }],
      },
    ],
    review: {
      rounds: [
        {
          decision: 'invite',
          round: 1,
          reviewer: 'builtin',
          guidance: 'g1',
          message: '评审候选',
          head: sha('c'),
          base: sha('0'),
          digest: sha('d'),
          assignments: [{ member: 'review', reviewer: 'builtin', guidance: 'g1' }],
        },
        {
          decision: 'changes',
          round: 2,
          reviewer: 'builtin',
          member: 'review',
          guidance: 'g1',
          kind: 'specialist',
          invite: 1,
          scope: 'retry',
          message: '修一下回归',
          head: sha('c'),
          base: sha('0'),
          digest: sha('d'),
          findings: [
            { id: 'F1', severity: 'blocker', title: '回归问题', detail: '复现步骤', status: 'open' },
          ],
        },
        {
          decision: 'approve',
          round: 3,
          reviewer: 'builtin',
          member: 'review',
          guidance: 'g1',
          message: '通过',
          head: sha('b'),
          base: sha('0'),
          digest: sha('d'),
          acceptance: '验收通过',
          evidence: 'go test',
          architecture: '无架构风险',
        },
      ],
      findings: [{ id: 'F1', severity: 'blocker', title: '回归问题', status: 'resolved', basis: '回归测试通过' }],
      ready: true,
      approval: 3,
      stale_resets: [{ id: 'R1', severity: 'reset', title: '旧重置', status: 'resolved', basis: '旧候选' }],
    },
    delivery: {
      hold: 'closed',
      pending: 'merge',
      pr: {
        id: 'pr1',
        url: 'https://github.com/o/r/pull/1',
        branch: 'clickvibe/1',
        head: sha('b'),
        base: sha('0'),
        merged: true,
        closed: true,
      },
      review: {
        decision: 'approve',
        round: 3,
        reviewer: 'builtin',
        member: 'review',
        message: '通过',
        head: sha('b'),
        base: sha('0'),
        digest: sha('d'),
      },
      approval: {
        head: sha('b'),
        base: sha('0'),
        source: 'feishu',
        actor: 'ou_1',
        request_id: 'req-7',
        message_id: 'om_msg_1',
      },
      approvals: [
        {
          head: sha('a'),
          base: sha('0'),
          source: 'web',
          actor: 'web:admin',
          request_id: 'req-1',
        },
      ],
    },
    wait: {
      kind: 'checks',
      reason: '托管 CI 仍在运行',
      count: 2,
      first: '2025-01-01T00:00:00Z',
      next: '2025-01-01T00:02:00Z',
      explicit_until: '2025-01-01T00:10:00Z',
      fault: false,
    },
    recap: {
      phase_ms: { lead: 600000, worker: 3600000, reviewer: 1200000 },
      model_rounds: 12,
      watchdog_terminations: null,
      context_rotations: 0,
      circuit_breaks: null,
      queue_drifts: 1,
    },
    snapshot: {
      used_seconds: 900,
      limit_seconds: 3600,
      paused: false,
      watchdog_seconds: 300,
      rotate_bytes: 100000,
      members: [
        {
          id: 'lead',
          role: 'lead',
          state: 'running',
          activity: 'cv_team',
          elapsed_seconds: 900,
          idle_seconds: 10,
          tool_active: false,
          context_bytes: 1000,
          rotations: 0,
        },
        {
          id: 'dev',
          role: 'worker',
          state: 'queued',
          elapsed_seconds: 0,
          idle_seconds: 0,
          tool_active: false,
          context_bytes: 0,
          rotations: 0,
        },
        {
          id: 'review',
          role: 'reviewer',
          state: 'idle',
          activity: 'grep',
          elapsed_seconds: 200,
          idle_seconds: 150,
          tool_active: false,
          context_bytes: 500,
          rotations: 1,
        },
      ],
    },
    progress: {
      stage: '等待批准',
      pulse: '已投入 15 分钟',
      needs_action: true,
      terminal: false,
      active_at: '15:04',
      issue_url: 'https://github.com/o/r/issues/1',
      pr_url: 'https://github.com/o/r/pull/1',
      milestones: [{ at: '15:03', actor: 'Lead', summary: '发起了独立审查' }],
    },
    latest_event: { time: '2025-01-01T00:15:00Z', agent: 'review', kind: 'decision' },
  }
}

function minimalReport(patch: Record<string, unknown> = {}) {
  return {
    project: 'demo',
    issue: '42',
    members: [],
    review: { rounds: [], ready: false },
    ...patch,
  }
}

function logEvent(patch: Record<string, unknown>) {
  return {
    id: 'ev',
    time: '2025-01-01T00:00:00Z',
    kind: 'command',
    agent: 'dev',
    role: 'worker',
    text: '',
    project: 'demo',
    issue: '42',
    ...patch,
  }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  vi.useRealTimers()
})

describe('CollabView replay model', () => {
  it('renders members, parallel/wait timing, rework, round review, approvals and locate entries', async () => {
    const onLocate = vi.fn()
    const fetchMock = vi.fn(async (path: string) => {
      expect(path).toBe(COLLAB)
      return jsonResponse(richReport())
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" onLocate={onLocate} />)

    await screen.findByText('设计师')
    // No timeline fetch happens until the operator requests it.
    expect(fetchMock).toHaveBeenCalledTimes(1)

    // Timeline semantics: real elapsed not fabricated; cumulative per role;
    // wait start/next/until kept distinct; live parallel/queued states.
    const timing = screen.getByTestId('collab-timing')
    expect(screen.getByTestId('collab-real-elapsed')).toHaveTextContent('尚未加载日志时间线')
    expect(screen.getByTestId('collab-cumulative')).toHaveTextContent('Lead 累计：10 分钟')
    expect(screen.getByTestId('collab-cumulative')).toHaveTextContent('Worker 累计：1 小时')
    expect(screen.getByTestId('collab-cumulative')).toHaveTextContent('Reviewer 累计：20 分钟')
    expect(timing).toHaveTextContent('可因并行成员超过真实经过时间')
    expect(screen.getByTestId('collab-parallel')).toHaveTextContent('执行中 1 人 · 排队等待 1 人 · 空闲 1 人 · 已停止 0 人')
    expect(timing).toHaveTextContent('当前运行活跃计时（服务端快照）')
    const wait = screen.getByTestId('collab-wait')
    expect(wait).toHaveTextContent('托管 CI 检查')
    expect(wait).toHaveTextContent('第 2 次')
    expect(wait).toHaveTextContent('2025-01-01T00:00:00Z')
    expect(wait).toHaveTextContent('计划再试时刻（不是结束时间）：2025-01-01T00:02:00Z')
    expect(wait).toHaveTextContent('明确截止时间：2025-01-01T00:10:00Z')
    expect(timing).toHaveTextContent('模型调用轮次：12')
    expect(timing).toHaveTextContent('无进展看门狗中止：未记录')
    expect(timing).toHaveTextContent('上下文轮换：0')
    const summary = screen.getByTestId('collab-summary')
    expect(summary).toHaveTextContent('最近里程碑')
    expect(summary).toHaveTextContent('发起了独立审查')

    // Members: grouped by run, identity, rework, adoptions, artifacts and
    // message direction counts (never message bodies).
    const members = screen.getByTestId('collab-members')
    expect(members).toHaveTextContent('另有 2 条无法归属到具体运行的历史事件')
    expect(members).toHaveTextContent('运行标记 sess-current')
    expect(members).toHaveTextContent('当前运行')
    expect(members).toHaveTextContent('运行标记 sess-old')
    expect(members).toHaveTextContent('同名成员不合并')
    const devCard = screen
      .getAllByTestId('collab-member')
      .find((el) => el.textContent?.includes('成员 ID dev')) as HTMLElement
    expect(devCard).toBeTruthy()
    expect(devCard).toHaveTextContent('第 2 轮')
    expect(devCard).toHaveTextContent('返工信号')
    expect(devCard).toHaveTextContent('失败 1 次')
    expect(devCard).toHaveTextContent('已中止')
    expect(devCard).toHaveTextContent('shared/report.md')
    expect(devCard).toHaveTextContent('已长期保留')
    expect(devCard).toHaveTextContent('与 review：发出 1 条 · 收到 1 条')
    const reviewerCard = screen
      .getAllByTestId('collab-member')
      .find((el) => el.textContent?.includes('成员 ID review')) as HTMLElement
    expect(reviewerCard).toHaveTextContent('关联正式审查轮次：第 1 轮')

    // Review: invitation (no verdict), changes round with finding, approval
    // round bound to its exact candidate, tracked finding and stale reset.
    const review = screen.getByTestId('collab-review')
    expect(review).toHaveTextContent('审查已就绪，可批准交付')
    expect(review).toHaveTextContent('当前支持交付的批准轮次：第 3 轮')
    expect(review).toHaveTextContent('评审邀请（不构成结论）')
    expect(review).toHaveTextContent('受邀成员：review')
    expect(review).toHaveTextContent('要求修改')
    expect(review).toHaveTextContent('专项审查')
    expect(review).toHaveTextContent('回归问题')
    expect(review).toHaveTextContent('已解决')
    expect(review).toHaveTextContent('对当前候选已过期的重置')
    expect(review).toHaveTextContent('旧重置')
    // Versions are shown exactly as recorded.
    expect(review).toHaveTextContent(sha('b'))

    // Delivery: hold/pending, platform PR fact, delivered review, approval
    // version and channel receipt credentials, historical approval.
    const delivery = screen.getByTestId('collab-delivery-section')
    expect(delivery).toHaveTextContent('已交付关闭')
    expect(delivery).toHaveTextContent('尚有步骤待补：merge')
    expect(delivery).toHaveTextContent('已合入')
    expect(delivery).toHaveTextContent('pr1')
    expect(delivery).toHaveTextContent(
      `已批准（绑定候选 ${sha('b').slice(0, 12)}，基线 ${sha('0').slice(0, 12)}）`,
    )
    const approvalCards = within(delivery).getAllByTestId('collab-approval')
    expect(approvalCards[0]).toHaveTextContent('当前交付记录的审批凭据')
    expect(approvalCards[0]).toHaveTextContent('飞书（feishu）')
    expect(approvalCards[0]).toHaveTextContent('ou_1')
    expect(approvalCards[0]).toHaveTextContent('req-7')
    expect(approvalCards[0]).toHaveTextContent('om_msg_1')
    expect(approvalCards[0]).toHaveTextContent(sha('b'))
    expect(approvalCards[1]).toHaveTextContent('历史批准 1')
    expect(approvalCards[1]).toHaveTextContent('网页控制台（web）')
    expect(approvalCards[1]).toHaveTextContent('req-1')

    // Cross-entry locate targets.
    await user.click(screen.getByRole('button', { name: '查看本工单模型用量' }))
    expect(onLocate).toHaveBeenLastCalledWith({ view: 'usage', locate: { project: 'demo', issue: '42' } })

    await user.click(within(devCard).getByRole('button', { name: '按成员定位日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ project: 'demo', issue: '42', session: 'sess-current', agent: 'dev' }),
    })

    const round2 = within(devCard)
      .getAllByTestId('collab-round')
      .find((el) => el.textContent?.includes('第 2 轮')) as HTMLElement
    await user.click(within(round2).getByRole('button', { name: '定位本轮日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ session: 'sess-current', agent: 'dev', delegation: 2 }),
    })

    await user.click(within(devCard).getByRole('button', { name: '按原件定位日志' }))
    const artTarget = onLocate.mock.calls[onLocate.mock.calls.length - 1]?.[0]
    expect(artTarget.view).toBe('logs')
    expect(artTarget.locate).toMatchObject({ project: 'demo', issue: '42', digest: digest('e') })
    expect(artTarget.locate.candidate).toBeUndefined()

    await user.click(within(devCard).getByRole('button', { name: '按候选定位日志' }))
    const candTarget = onLocate.mock.calls[onLocate.mock.calls.length - 1]?.[0]
    expect(candTarget.locate).toMatchObject({ candidate: sha('c') })
    expect(candTarget.locate.digest).toBeUndefined()

    await user.click(within(approvalCards[0]).getByRole('button', { name: '按回执消息定位日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ messageId: 'om_msg_1' }),
    })

    await user.click(within(delivery).getByRole('button', { name: '查看交付链审计日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ kind: 'delivery', candidate: sha('b') }),
    })

    const approveRound = within(review)
      .getAllByTestId('collab-review-round')
      .find((el) => el.textContent?.includes('第 3 轮') && el.textContent?.includes('当前支持的交付批准')) as HTMLElement
    await user.click(within(approveRound).getByRole('button', { name: '按审查结论定位日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ kind: 'decision', agent: 'review', candidate: sha('b') }),
    })
  })

  it('shows missing/legacy facts explicitly instead of zero or an invented approval', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          minimalReport({
            review: {
              rounds: [],
              ready: false,
              reasons: ['等待合并'],
              legacy_delivery: true,
            },
            delivery: {
              hold: 'approval',
              pending: 'merge',
              pr: {
                id: 'pr-old',
                branch: 'b',
                head: sha('1'),
                base: sha('0'),
                merged: false,
                closed: false,
              },
            },
          }),
        ),
      ),
    )
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-view')
    await waitFor(() => expect(screen.getByTestId('collab-summary')).toBeInTheDocument())

    // Missing is never shown as measured zero.
    expect(screen.getByTestId('collab-real-elapsed')).toHaveTextContent('尚未加载日志时间线')
    expect(screen.getByTestId('collab-cumulative')).toHaveTextContent('耗时汇总未记录')
    expect(screen.getByTestId('collab-wait')).toHaveTextContent('未记录当前自动等待')
    expect(screen.getByTestId('collab-timing')).toHaveTextContent('运行统计未记录')
    expect(screen.getByTestId('collab-members')).toHaveTextContent('暂无成员记录')
    expect(screen.getByTestId('collab-review')).toHaveTextContent('旧版单审查员交付记录')
    expect(screen.getByTestId('collab-review')).toHaveTextContent('审查尚未就绪')
    expect(screen.getByTestId('collab-review')).toHaveTextContent('等待合并')
    const delivery = screen.getByTestId('collab-delivery-section')
    expect(delivery).toHaveTextContent('尚有步骤待补：merge')
    expect(delivery).toHaveTextContent('合入结果待核实')
    expect(delivery).not.toHaveTextContent('尚未合入')
    expect(delivery).toHaveTextContent('等待人工批准（未记录批准凭据）')
    expect(delivery).toHaveTextContent('请求不等于回执')
    expect(within(delivery).queryAllByTestId('collab-approval')).toHaveLength(0)
    expect(delivery).not.toHaveTextContent('已记录人工批准凭据')
    expect(delivery).not.toHaveTextContent('已批准')
    // No onLocate → no cross-entry buttons.
    expect(screen.queryByRole('button', { name: '查看本工单日志' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '按成员定位日志' })).not.toBeInTheDocument()
  })

  it('renders queue-carried candidate approval and the wait rewrite marker', async () => {
    const onLocate = vi.fn()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          minimalReport({
            lane: {
              stage: 'verify',
              note: '等待队列重验',
              head: sha('9'),
              base: sha('0'),
              branch: 'clickvibe/q',
              review: { decision: 'approve', round: 2, message: '已审查' },
              approval: {
                head: sha('9'),
                base: sha('0'),
                source: 'web',
                actor: 'web:admin',
                request_id: 'req-q',
                message_id: 'om_q',
              },
            },
            wait: {
              kind: 'merge',
              count: 1,
              first: '2025-01-01T00:00:00Z',
              next: '2025-01-01T00:01:00Z',
              rewrite: true,
            },
          }),
        ),
      ),
    )
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" onLocate={onLocate} />)
    const lane = await screen.findByTestId('collab-lane')
    expect(lane).toHaveTextContent('合并队列中的候选')
    expect(lane).toHaveTextContent('阶段：verify')
    expect(lane).toHaveTextContent('等待队列重验')
    expect(lane).toHaveTextContent(sha('9'))
    expect(lane).toHaveTextContent('第 2 轮 · 批准')
    const approval = within(lane).getByTestId('collab-approval')
    expect(approval).toHaveTextContent('队列候选中继的审批凭据')
    expect(approval).toHaveTextContent('网页控制台（web）')
    expect(approval).toHaveTextContent('om_q')
    expect(screen.getByTestId('collab-delivery-section')).not.toHaveTextContent('尚无交付记录')
    expect(screen.getByTestId('collab-wait')).toHaveTextContent('重写重试标记')
    expect(screen.getByTestId('collab-wait')).toHaveTextContent('不代表回执')
    await user.click(within(approval).getByRole('button', { name: '按回执消息定位日志' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ messageId: 'om_q' }),
    })
  })

  it('isolates malformed optional sections while keeping the replay readable', async () => {
    const raw = richReport() as Record<string, unknown>
    raw.snapshot = 'bad-snapshot'
    raw.recap = 'bad-recap'
    raw.delivery = 'bad-delivery'
    raw.wait = { kind: 500 }
    raw.progress = 'bad-progress'
    ;(raw.members as unknown[]).push({ session: 's' })
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(raw)))
    render(<CollabView project="demo" issue="42" />)
    await screen.findByText('设计师')
    const notes = screen.getByTestId('collab-notes')
    expect(notes).toHaveTextContent('运行状态快照字段异常')
    expect(notes).toHaveTextContent('耗时汇总字段异常')
    expect(notes).toHaveTextContent('交付记录字段异常')
    expect(notes).toHaveTextContent('自动等待字段为空或异常')
    expect(notes).toHaveTextContent('进展摘要字段异常')
    expect(notes).toHaveTextContent('部分成员记录缺少 ID')
    // Valid sections still render.
    expect(screen.getByTestId('collab-review')).toHaveTextContent('当前支持交付的批准轮次：第 3 轮')
    expect(screen.getByTestId('collab-delivery-section')).toHaveTextContent('尚无交付记录')
  })
})

describe('CollabView on-demand timeline', () => {
  it('loads the newest page on demand, paginates older records, computes real elapsed and emits locate fields', async () => {
    const onLocate = vi.fn()
    const startEv = logEvent({
      id: 'e-start',
      time: '2025-01-01T00:00:00Z',
      kind: 'start',
      agent: 'team',
      role: 'system',
    })
    const page1 = {
      events: [
        logEvent({
          id: 'e-msg',
          time: '2025-01-01T00:10:00Z',
          kind: 'message',
          agent: 'dev',
          role: 'worker',
          to: 'review',
          text: 'PRIVATE_MESSAGE_BODY_MUST_NOT_RENDER',
          session: 'sess-current',
        }),
        logEvent({
          id: 'e-dec',
          time: '2025-01-01T00:40:00Z',
          kind: 'decision',
          agent: 'review',
          role: 'reviewer',
          review_round: 3,
        }),
        logEvent({
          id: 'e-approve',
          time: '2025-01-01T00:50:00Z',
          kind: 'approve',
          agent: 'operator',
          role: 'human',
          candidate: sha('b'),
          audit: {
            source: 'feishu',
            entry: 'feishu_card',
            actor: 'ou_1',
            request_id: 'req-7',
            message_id: 'om_msg_1',
            outcome: 'accepted',
            effect: '已记录批准',
          },
        }),
        logEvent({
          id: 'e-deliver',
          time: '2025-01-01T01:00:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'deliver/confirmed',
          candidate: sha('b'),
          review_round: 3,
          audit: {
            source: 'server',
            outcome: 'confirmed',
            request_id: 'req-deliver',
            effect: '交付完成：PR pr1 已合入，工单已关闭。',
          },
        }),
      ],
      next_cursor: 'cur-older',
      complete: true,
      coverage: { snapshot: 'snap-1', through: '2025-01-01T01:00:00Z' },
    }
    const page2 = {
      events: [
        startEv,
        logEvent({
          id: 'e-fail',
          time: '2025-01-01T00:05:00Z',
          kind: 'failure',
          agent: 'dev',
          role: 'worker',
          delegation: 2,
        }),
        // Duplicate boundary event already loaded on page 1 must not repeat.
        logEvent({
          id: 'e-msg',
          time: '2025-01-01T00:10:00Z',
          kind: 'message',
          agent: 'dev',
          role: 'worker',
          to: 'review',
          session: 'sess-current',
        }),
      ],
      complete: true,
      coverage: { snapshot: 'snap-1', through: '2025-01-01T01:00:00Z' },
    }
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(minimalReport({ active_session: 'sess-current' }))
      if (path === '/api/logs?project=demo&issue=42&page=1&limit=200') return jsonResponse(page1)
      // Continuations follow the cursor alone: page=1 next to a cursor would
      // contradict it.
      if (path === '/api/logs?project=demo&issue=42&limit=200&cursor=cur-older') return jsonResponse(page2)
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" onLocate={onLocate} />)
    await screen.findByTestId('collab-timeline')

    // Idle until requested.
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('时间线尚未加载')
    expect(fetchMock).toHaveBeenCalledTimes(1)

    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())
    const timeline = screen.getByTestId('collab-timeline')
    expect(timeline).toHaveTextContent('已加载 4 条记录')
    expect(timeline).toHaveTextContent('快照 snap-1')
    expect(timeline).toHaveTextContent('覆盖截至 2025-01-01T01:00:00Z')
    expect(timeline).toHaveTextContent('当前页无缺口（更早记录未加载）')
    // Full message body is never rendered in the replay timeline.
    expect(timeline).not.toHaveTextContent('PRIVATE_MESSAGE_BODY_MUST_NOT_RENDER')
    expect(timeline).toHaveTextContent('消息：dev → review')
    expect(timeline).toHaveTextContent('人工操作：批准交付')
    expect(timeline).toHaveTextContent('消息回执：om_msg_1')
    expect(timeline).toHaveTextContent('请求标识：req-7')
    expect(timeline).toHaveTextContent('审计结果：已接受')
    expect(timeline).toHaveTextContent('交付链 交付完成：已读取平台回执确认')
    expect(timeline).toHaveTextContent('真实经过：未计算出')
    expect(timeline).toHaveTextContent('仍有更早的日志记录尚未加载')

    // Artifact copy locates by digest (not candidate).
    const msgRow = within(timeline)
      .getAllByTestId('collab-timeline-row')
      .find((el) => el.textContent?.includes('消息：dev → review')) as HTMLElement
    await user.click(within(msgRow).getByRole('button', { name: '在日志中定位此记录' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({
        project: 'demo',
        issue: '42',
        kind: 'message',
        agent: 'dev',
        session: 'sess-current',
      }),
    })

    // Load the older page with the cursor: merged in chronological order,
    // duplicate boundary dropped, and the authoritative interval is computed.
    await user.click(screen.getByRole('button', { name: '加载更早记录' }))
    await waitFor(() => expect(screen.getByTestId('collab-real-elapsed')).toHaveTextContent('1 小时'))
    expect(fetchMock).toHaveBeenCalledWith(
      '/api/logs?project=demo&issue=42&limit=200&cursor=cur-older',
      expect.anything(),
    )
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('已加载 6 条记录')
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('索引范围完整')
    const rows = within(screen.getByTestId('collab-timeline')).getAllByTestId('collab-timeline-row')
    expect(rows[0]).toHaveTextContent('团队领取工单并启动')
    expect(rows[1]).toHaveTextContent('成员报告失败（返工信号）')
    expect(screen.getByTestId('collab-real-elapsed')).toHaveTextContent('2025-01-01T00:00:00Z 至 2025-01-01T01:00:00Z')
    expect(screen.getByTestId('collab-timing')).toHaveTextContent('真实经过，不等于模型累计耗时或等待时长')

    // A failure event row locates with delegation (never attempt).
    const failRow = rows.find((el) => el.textContent?.includes('成员报告失败')) as HTMLElement
    await user.click(within(failRow).getByRole('button', { name: '在日志中定位此记录' }))
    const failTarget = onLocate.mock.calls[onLocate.mock.calls.length - 1]?.[0]
    expect(failTarget.locate).toMatchObject({ kind: 'failure', agent: 'dev', delegation: 2 })
  })

  it('distinguishes delivery request windows, unconfirmed outcomes and receipts, and locates by messageId/digest', async () => {
    const onLocate = vi.fn()
    const page = {
      events: [
        logEvent({
          id: 'd-attempt',
          time: '2025-01-01T00:01:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'merge/attempt',
          candidate: sha('b'),
          audit: { request_id: 'req-m' },
        }),
        logEvent({
          id: 'd-unconfirmed',
          time: '2025-01-01T00:02:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'merge/unconfirmed',
          candidate: sha('b'),
          audit: { request_id: 'req-m', outcome: 'unconfirmed', reason: '回执读取超时' },
        }),
        logEvent({
          id: 'd-refused',
          time: '2025-01-01T00:03:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'checks/refused',
          audit: { reason: '写入未发出' },
        }),
        logEvent({
          id: 'd-passed',
          time: '2025-01-01T00:04:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'checks/passed',
          audit: { effect: '托管门禁通过' },
        }),
        logEvent({
          id: 'c-sent',
          time: '2025-01-01T00:05:00Z',
          kind: 'channel',
          agent: 'feishu',
          role: 'connector',
          to: 'feishu_card',
          audit: {
            source: 'feishu',
            entry: 'feishu_card',
            message_id: 'om_out_1',
            outcome: 'sent',
            effect: 'card sent',
          },
        }),
        logEvent({
          id: 'art',
          time: '2025-01-01T00:06:00Z',
          kind: 'artifact',
          agent: 'dev',
          role: 'worker',
          to: digest('e'),
          delegation: 2,
          artifact_status: 'online',
          artifact_pinned: true,
          attachments: [{ digest: digest('e'), kind: 'report', status: 'online' }],
        }),
        logEvent({
          id: 'approve-msg',
          time: '2025-01-01T00:07:00Z',
          kind: 'approve',
          agent: 'operator',
          role: 'human',
          candidate: sha('b'),
          audit: {
            source: 'feishu',
            actor: 'ou_1',
            request_id: 'req-9',
            message_id: 'om_approve_9',
            outcome: 'accepted',
          },
        }),
      ],
      complete: false,
      incomplete: [
        { scope: 'audit', reason: '审计记录保全待补', from: '2025-01-01T00:00:00Z', to: '2025-01-01T00:08:00Z' },
      ],
      coverage: { snapshot: 's2', through: '2025-01-01T00:08:00Z' },
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === COLLAB) return jsonResponse(minimalReport())
        if (path.startsWith('/api/logs?')) return jsonResponse(page)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" onLocate={onLocate} />)
    await screen.findByTestId('collab-view')
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())

    const timeline = screen.getByTestId('collab-timeline')
    const rows = within(timeline).getAllByTestId('collab-timeline-row')
    const byText = (s: string) => rows.find((r) => r.textContent?.includes(s)) as HTMLElement

    expect(byText('交付链 合入：写入窗口/请求已记录（未构成回执）')).toBeTruthy()
    expect(byText('交付链 合入：写入结果未确认（待恢复核对）')).toHaveTextContent('原因：回执读取超时')
    expect(byText('交付链 托管 CI 检查：未发出（已拒绝）')).toHaveTextContent('原因：写入未发出')
    expect(byText('交付链 托管 CI 检查：平台门禁通过')).toHaveTextContent('实际结果：托管门禁通过')
    expect(byText('渠道审计：feishu_card · 已发送（回执以审计为准）')).toHaveTextContent('消息回执：om_out_1')
    expect(byText('发布共享原件')).toHaveTextContent('留存状态：online')
    expect(byText('人工操作：批准交付')).toHaveTextContent('消息回执：om_approve_9')

    // Incomplete range with gaps is stated, never presented as complete.
    expect(timeline).toHaveTextContent('范围不完整：存在缺口')
    expect(screen.getByTestId('collab-timeline-gaps')).toHaveTextContent('未扫描范围 audit：审计记录保全待补')
    expect(timeline).not.toHaveTextContent('索引范围完整')

    // Artifact row locates by digest + delegation, approval row by messageId.
    await user.click(within(byText('发布共享原件')).getAllByRole('button', { name: '在日志中定位此记录' })[0])
    const artTarget = onLocate.mock.calls[onLocate.mock.calls.length - 1]?.[0]
    expect(artTarget.locate).toMatchObject({ digest: digest('e'), delegation: 2 })
    expect(artTarget.locate.candidate).toBeUndefined()

    await user.click(within(byText('人工操作：批准交付')).getByRole('button', { name: '在日志中定位此记录' }))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: expect.objectContaining({
        kind: 'approve',
        candidate: sha('b'),
        messageId: 'om_approve_9',
      }),
    })
  })

  it('falls back to the legacy log read and marks completeness unknown', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(minimalReport())
      if (path === '/api/logs?project=demo&issue=42&page=1&limit=200') {
        return jsonResponse({ error: 'index unsupported' }, 501)
      }
      if (path === '/api/logs?project=demo&issue=42') {
        return jsonResponse({
          events: [
            logEvent({
              id: 's',
              time: '2025-01-01T00:00:00Z',
              kind: 'start',
              agent: 'team',
              role: 'system',
            }),
            logEvent({
              id: 'd',
              time: '2025-01-01T00:00:30Z',
              kind: 'delivery',
              agent: 'server',
              role: 'server',
              to: 'deliver/confirmed',
            }),
          ],
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())
    const timeline = screen.getByTestId('collab-timeline')
    expect(timeline).toHaveTextContent('旧版接口：完整性未知')
    expect(timeline).toHaveTextContent('旧版日志接口未提供覆盖范围与完整性信息')
    expect(timeline).toHaveTextContent('旧版接口未提供完整性信息，可能不是完整经过')
    expect(timeline).toHaveTextContent('真实经过（按日志事件）：30 秒')
    expect(timeline).not.toHaveTextContent('索引范围完整')
  })

  it('isolates timeline failure and malformed pages, keeping the replay usable and retrying locally', async () => {
    let logsCalls = 0
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(richReport())
      if (path.startsWith('/api/logs?')) {
        logsCalls++
        if (logsCalls === 1) return jsonResponse({ error: 'boom' }, 500)
        if (logsCalls === 2) return jsonResponse({ events: 'not-an-array' })
        return jsonResponse({
          events: [logEvent({ id: 'ok', kind: 'start', agent: 'team', role: 'system' })],
          complete: true,
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByText('设计师')

    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    const err = await screen.findByTestId('collab-timeline-error')
    expect(err).toHaveTextContent('读取日志时间线失败')
    expect(err).toHaveTextContent('服务出现内部错误，请稍后重试')
    // The rest of the replay is untouched by the timeline failure.
    expect(screen.getByTestId('collab-review')).toHaveTextContent('当前支持交付的批准轮次：第 3 轮')
    expect(screen.getByText('设计师')).toBeInTheDocument()
    expect(screen.queryByTestId('collab-timeline-list')).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '重试时间线' }))
    const err2 = await screen.findByTestId('collab-timeline-error')
    expect(err2).toHaveTextContent('日志时间线数据异常，未展示本次结果')

    await user.click(screen.getByRole('button', { name: '重试时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('已加载 1 条记录')
  })

  it('cancels an in-flight timeline read without showing the late result, then allows reload', async () => {
    let release!: (r: Response) => void
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    let logsCalls = 0
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(richReport())
      if (path.startsWith('/api/logs?')) {
        logsCalls++
        if (logsCalls === 1) return pending
        return jsonResponse({
          events: [logEvent({ id: 'late-ok', kind: 'start', agent: 'team', role: 'system' })],
          complete: true,
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByText('设计师')

    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await screen.findByTestId('collab-timeline-loading')
    await user.click(screen.getByRole('button', { name: '取消加载' }))
    expect(await screen.findByTestId('collab-timeline-cancelled')).toHaveTextContent('已取消加载日志时间线')

    // Late response arrives after cancellation: it must not resurrect rows.
    release(
      jsonResponse({
        events: [logEvent({ id: 'stale', kind: 'start', agent: 'team', role: 'system' })],
        complete: true,
      }),
    )
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.getByTestId('collab-timeline-cancelled')).toBeInTheDocument()
    expect(screen.queryByTestId('collab-timeline-list')).not.toBeInTheDocument()
    expect(screen.getByTestId('collab-timeline')).not.toHaveTextContent('已加载 1 条记录')

    await user.click(screen.getByRole('button', { name: '重新加载时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('已加载 1 条记录')
  })

  it('keeps already loaded rows when loading older records fails and never claims completeness', async () => {
    let olderCalls = 0
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(minimalReport())
      if (path === '/api/logs?project=demo&issue=42&page=1&limit=200') {
        return jsonResponse({
          events: [logEvent({ id: 'newer', time: '2025-01-01T00:20:00Z', kind: 'done', agent: 'dev' })],
          next_cursor: 'cur1',
          complete: true,
        })
      }
      if (path.includes('cursor=cur1')) {
        olderCalls++
        if (olderCalls === 1) return jsonResponse({ error: 'fail' }, 502)
        return jsonResponse({
          events: [
            logEvent({
              id: 'older-start',
              time: '2025-01-01T00:00:00Z',
              kind: 'start',
              agent: 'team',
              role: 'system',
            }),
          ],
          complete: true,
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())

    await user.click(screen.getByRole('button', { name: '加载更早记录' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('加载更早记录失败')
    expect(alert).toHaveTextContent('服务暂时不可用，请稍后重试')
    // Existing rows stay; completeness is unknown because older range failed.
    expect(screen.getByTestId('collab-timeline-list')).toHaveTextContent('成员提交结果')
    expect(screen.getByTestId('collab-timeline')).toHaveTextContent('仍有更早的日志记录未加载')
    expect(screen.getByTestId('collab-timeline')).not.toHaveTextContent('索引范围完整')

    await user.click(screen.getByRole('button', { name: '加载更早记录' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline')).toHaveTextContent('已加载 2 条记录'))
    const rows = within(screen.getByTestId('collab-timeline')).getAllByTestId('collab-timeline-row')
    expect(rows[0]).toHaveTextContent('团队领取工单并启动')
  })

  it('accumulates completeness and gaps across pages: an early gap survives a clean later page', async () => {
    const page1 = {
      events: [
        logEvent({ id: 'a1', time: '2025-01-01T00:20:00Z', kind: 'done', agent: 'dev' }),
        logEvent({ id: 'a2', time: '2025-01-01T00:30:00Z', kind: 'done', agent: 'dev' }),
      ],
      next_cursor: 'cur-g1',
      complete: false,
      incomplete: [{ scope: 'archive-a', reason: '归档段 A 未扫描', from: '2025-01-01T00:00:00Z', to: '2025-01-01T00:10:00Z' }],
      coverage: { snapshot: 'snap-first', through: '2025-01-01T00:30:00Z' },
    }
    const page2 = {
      // A clean later page must not erase page 1's gap.
      events: [
        logEvent({ id: 'b1', time: '2025-01-01T00:00:00Z', kind: 'start', agent: 'team', role: 'system' }),
      ],
      complete: true,
      incomplete: [
        // Duplicate of page 1's gap must not repeat.
        { scope: 'archive-a', reason: '归档段 A 未扫描', from: '2025-01-01T00:00:00Z', to: '2025-01-01T00:10:00Z' },
        { scope: 'archive-b', reason: '归档段 B 未扫描' },
      ],
      coverage: { snapshot: 'snap-second', through: '2025-01-01T00:00:00Z' },
    }
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(minimalReport())
      if (path === '/api/logs?project=demo&issue=42&page=1&limit=200') return jsonResponse(page1)
      if (path === '/api/logs?project=demo&issue=42&limit=200&cursor=cur-g1') return jsonResponse(page2)
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())

    await user.click(screen.getByRole('button', { name: '加载更早记录' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline')).toHaveTextContent('已加载 3 条记录'))
    const timeline = screen.getByTestId('collab-timeline')
    // The union of both pages' gaps is shown; the duplicate is collapsed.
    const gaps = screen.getByTestId('collab-timeline-gaps')
    const gapText = gaps.textContent ?? ''
    expect(gapText).toContain('归档段 A 未扫描')
    expect(gapText).toContain('归档段 B 未扫描')
    expect(gapText.split('归档段 A 未扫描').length - 1).toBe(1)
    // A clean later page never marks the whole read complete.
    expect(timeline).not.toHaveTextContent('索引范围完整')
    // Coverage stays the first page's snapshot (one index read).
    expect(timeline).toHaveTextContent('快照 snap-first')
    expect(timeline).not.toHaveTextContent('snap-second')
  })

  it('never presents skipped malformed records as a complete range', async () => {
    const page = {
      events: [
        logEvent({ id: 's', time: '2025-01-01T00:00:00Z', kind: 'start', agent: 'team', role: 'system' }),
        { id: 'bad', junk: true },
        logEvent({
          id: 'd',
          time: '2025-01-01T00:10:00Z',
          kind: 'delivery',
          agent: 'server',
          role: 'server',
          to: 'deliver/confirmed',
        }),
      ],
      complete: true,
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === COLLAB) return jsonResponse(minimalReport())
        if (path === '/api/logs?project=demo&issue=42&page=1&limit=200') return jsonResponse(page)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    await waitFor(() => expect(screen.getByTestId('collab-timeline-list')).toBeInTheDocument())
    const timeline = screen.getByTestId('collab-timeline')
    expect(timeline).toHaveTextContent('解析时跳过 1 条异常记录')
    expect(timeline).not.toHaveTextContent('索引范围完整')
    expect(timeline).toHaveTextContent('不能确认区间完整')
  })

  it('shows generic wording for non-API errors so server error bodies never reach the UI', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === COLLAB) return jsonResponse(minimalReport())
        // Reject with an Error carrying server internals (as a broken or
        // monkey-patched transport could): only ApiError wording is trusted.
        return Promise.reject(new Error('secret-path /var/lib/internal token=xyz'))
      }),
    )
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    await screen.findByTestId('collab-summary')
    await user.click(screen.getByRole('button', { name: '加载工单时间线' }))
    const err = await screen.findByTestId('collab-timeline-error')
    expect(err).toHaveTextContent('读取日志时间线失败')
    expect(err).not.toHaveTextContent('secret-path')
    expect(err).not.toHaveTextContent('token=xyz')
  })
})
