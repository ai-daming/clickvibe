import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import TeamMemberDetail from './TeamMemberDetail'
import type { TeamMemberDetailProps, TeamMemberSummary } from './contracts'
import type { UsageDetailView } from '../ops/usageContract'
import { jsonResponse } from '../../test/helpers'

const AT = (second: number) => `2026-12-23T08:20:${String(second).padStart(2, '0')}Z`

function makeMember(patch: Partial<TeamMemberSummary> = {}): TeamMemberSummary {
  return {
    session: 'run-1',
    id: 'dev',
    role: 'worker',
    specialist: 'engineer',
    name: '开发',
    goal: '验证回执恢复',
    version: 'v1',
    active: true,
    state: 'running',
    activity: '编辑成员详情',
    toolActive: true,
    elapsedSeconds: 125,
    cumulativeSeconds: 480,
    latestModel: {
      model: 'zai/glm-5.3',
      provider: 'zai',
      source: 'snapshot',
      occurred_at: AT(5),
      session: 'run-1',
      instance: 'inst-1',
    },
    usage: {
      requests: 2,
      reported: 1,
      true_zero: 0,
      missing: 1,
      input_tokens: 300,
      output_tokens: 60,
      cache_read_tokens: null,
      cache_write_tokens: null,
    },
    actions: [
      { id: 'act-old', time: AT(1), kind: 'done', text: '旧动作摘要', round: 1 },
      { id: 'act-new', time: AT(5), kind: 'message', to: 'ops', text: '' },
      {
        id: 'act-mid',
        time: AT(3),
        kind: 'assign',
        to: 'dev',
        round: 2,
        text: '第一行完整摘要\n第二行不被截断',
      },
    ],
    conversation: [{ id: 'msg-1', time: AT(5), from: 'dev', to: 'ops' }],
    ...patch,
  }
}

function makeDetail(patch: Partial<UsageDetailView> = {}): UsageDetailView {
  return {
    date: '2026-03-01',
    project: 'demo',
    issue: '42',
    channel: 'team',
    role: 'worker',
    agent: 'dev',
    device: 'gpu1',
    cli: 'codex',
    record_channel: 'team',
    record_conversation: '',
    record_key: 'run-1',
    record_kind: 'journal',
    call_kind: 'ok',
    record_time: '2026-03-01T02:01:00Z',
    record_event_id: 'evt-1',
    record_digest: 'a'.repeat(64),
    record_rel: 'usage.json',
    fact: {
      cli: 'codex',
      native_session_id: 'native-1',
      request_id: 'req-1',
      origin: 'native-session',
      file: 'native/session.jsonl',
      line: 7,
      occurred_at: '2026-03-01T10:00:00+08:00',
      model: 'gpt-x',
      provider: 'openai',
      input_tokens: 100,
      output_tokens: 20,
      cache_read_tokens: 5,
      cache_write_tokens: 3,
      raw_usage: { input_tokens: 100, output_tokens: 20 },
      cost: {
        amount: 0.5,
        currency: 'USD',
        basis: 'actual',
        pricing_version: '2026-03',
        source: 'provider-usage',
      },
    },
    ...patch,
  }
}

function renderDetail(
  overrides: Partial<TeamMemberDetailProps> & { member: TeamMemberSummary },
) {
  const props: TeamMemberDetailProps = {
    project: 'demo',
    issue: '42',
    usageDetails: [],
    onClose: vi.fn(),
    onLocate: vi.fn(),
    onOpenIssue: vi.fn(),
    ...overrides,
  }
  return { props, ...render(<TeamMemberDetail {...props} />) }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('TeamMemberDetail member facts, actions and usage provenance', () => {
  it('renders identity, current facts, full actions and call details with authorized entry actions', async () => {
    const user = userEvent.setup()
    const member = makeMember()
    const detail = makeDetail()
    const { props } = renderDetail({ member, usageDetails: [detail] })

    expect(screen.getByTestId('team-member-detail')).toHaveTextContent('demo · #42')
    expect(screen.getByRole('heading', { name: '开发 · dev' })).toBeInTheDocument()
    expect(screen.getByText('验证回执恢复')).toBeVisible()
    expect(screen.getByText('成员 ID dev · 运行标记 run-1')).toBeInTheDocument()
    expect(screen.getByText('当前在岗')).toBeInTheDocument()

    const current = within(screen.getByTestId('member-current-state'))
    expect(current.getByText('执行中')).toBeInTheDocument()
    expect(current.getByText('编辑成员详情')).toBeInTheDocument()
    expect(current.getByText('进行中')).toBeInTheDocument()
    expect(current.getByText('当前模型')).toBeInTheDocument()
    expect(current.getByText('zai/glm-5.3')).toBeInTheDocument()
    expect(current.getByText(/实时快照观察/)).toBeInTheDocument()
    expect(current.getByText('2 分钟')).toBeInTheDocument()
    expect(current.getByText('8 分钟')).toBeInTheDocument()
    expect(current.getByText(/请求 2 次 · 已报 1 · 真实零 0 · 缺报 1/)).toBeInTheDocument()
    expect(current.getByText('部分缺报')).toBeInTheDocument()
    expect(current.getByText(/仅已报部分计入用量，缺报不计入/)).toBeInTheDocument()
    expect(current.getByText(/输入 300 · 输出 60 · 缓存读 未知 · 缓存写 未知/)).toBeInTheDocument()
    expect(current.getByText(/部分 Token 字段未报告/)).toBeInTheDocument()

    const actionRows = screen.getAllByTestId('member-action')
    expect(actionRows).toHaveLength(3)
    expect(actionRows[0]).toHaveTextContent(/消息/)
    expect(actionRows[0]).toHaveTextContent(/消息正文不在动作摘要中/)
    expect(actionRows[1]).toHaveTextContent(AT(3))
    expect(actionRows[1]).toHaveTextContent(/派工/)
    expect(actionRows[1]).toHaveTextContent(/第 2 轮/)
    expect(within(actionRows[1]).getByTestId('member-action-text')).toHaveTextContent(
      '第一行完整摘要 第二行不被截断',
    )
    expect(actionRows[2]).toHaveTextContent('旧动作摘要')
    expect(actionRows[2]).toHaveTextContent('事件 act-old')

    const card = within(screen.getByTestId('usage-detail'))
    expect(card.getByText(/发生时间：2026-03-01T10:00:00\+08:00/)).toBeInTheDocument()
    expect(card.getByText(/模型 gpt-x/)).toBeInTheDocument()
    expect(card.getByText(/原件引用：原生会话 · native\/session\.jsonl:7/)).toBeInTheDocument()
    expect(card.getByText(/记录渠道 team/)).toBeInTheDocument()
    expect(card.getByText(/来源 provider-usage/)).toBeInTheDocument()
    expect(card.getByTestId('usage-original')).toBeInTheDocument()

    const openButtons = screen.getAllByRole('button', { name: '打开工单' })
    expect(openButtons).toHaveLength(2)
    await user.click(openButtons[0])
    expect(props.onOpenIssue).toHaveBeenCalledWith('demo', '42')
    await user.click(openButtons[1])
    expect(props.onOpenIssue).toHaveBeenCalledTimes(2)

    await user.click(screen.getByRole('button', { name: '按成员定位日志' }))
    expect(props.onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: { project: 'demo', issue: '42', session: 'run-1', agent: 'dev' },
    })

    await user.click(screen.getByRole('button', { name: '查看该成员模型用量' }))
    expect(props.onLocate).toHaveBeenCalledWith({
      view: 'usage',
      locate: { project: 'demo', issue: '42', agent: 'dev' },
    })

    await user.click(within(actionRows[1]).getByRole('button', { name: '定位动作日志' }))
    expect(props.onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: {
        project: 'demo',
        issue: '42',
        session: 'run-1',
        agent: 'dev',
        kind: 'assign',
        to: 'dev',
        delegation: 2,
      },
    })

    await user.click(screen.getByTestId('team-member-back'))
    expect(props.onClose).toHaveBeenCalledTimes(1)
  })

  it('keeps unknown or unproven member facts explicit and never invents zero or stopped', () => {
    const member: TeamMemberSummary = {
      session: '',
      id: 'api',
      role: 'worker',
    }
    renderDetail({ member, usageDetails: undefined })

    expect(screen.getByText(/运行标记 未记录（历史记录）/)).toBeInTheDocument()
    expect(screen.getByText(/成员身份事件未记录/)).toBeInTheDocument()
    expect(screen.getByText(/历史记录缺少运行标记/)).toBeInTheDocument()
    const current = within(screen.getByTestId('member-current-state'))
    expect(current.getAllByText('未记录').length).toBeGreaterThan(0)
    expect(current.getByText(/实时快照未观测到该成员状态，状态保持未知/)).toBeInTheDocument()
    expect(current.queryByText(/已停止/)).not.toBeInTheDocument()
    expect(current.getByText('当前快照未记录')).toBeInTheDocument()
    expect(current.getByText('未记录（无法证明）')).toBeInTheDocument()
    expect(current.getByText(/未记录已报用量（缺报，未计入消耗）/)).toBeInTheDocument()
    expect(screen.getByText('尚未执行')).toBeInTheDocument()
    expect(screen.getByTestId('member-usage-empty')).toHaveTextContent('暂无可查看的模型调用记录')
  })

  it('distinguishes measured zero and last-reported model from work without actions', () => {
    const member = makeMember({
      state: undefined,
      activity: undefined,
      toolActive: undefined,
      elapsedSeconds: undefined,
      cumulativeSeconds: 0,
      latestModel: {
        model: 'gpt-last',
        provider: 'openai',
        source: 'last-reported',
        occurred_at: '2026-03-01T01:00:00Z',
      },
      usage: {
        requests: 1,
        reported: 0,
        true_zero: 1,
        missing: 0,
        input_tokens: 0,
        output_tokens: 0,
        cache_read_tokens: 0,
        cache_write_tokens: 0,
      },
      actions: undefined,
      conversation: undefined,
    })
    renderDetail({ member })

    const current = within(screen.getByTestId('member-current-state'))
    expect(current.getByText('最近已报模型')).toBeInTheDocument()
    expect(current.getByText('gpt-last')).toBeInTheDocument()
    expect(current.getByText(/最近已报（非当前快照）/)).toBeInTheDocument()
    expect(current.queryByText('当前模型')).not.toBeInTheDocument()
    expect(current.getByText('0 秒')).toBeInTheDocument()
    expect(current.getByText('当前快照未记录')).toBeInTheDocument()
    expect(current.getByText(/请求 1 次 · 已报 0 · 真实零 1 · 缺报 0/)).toBeInTheDocument()
    expect(current.queryByText('部分缺报')).not.toBeInTheDocument()
    expect(screen.getByText('暂无可查看的动作')).toBeInTheDocument()
    expect(screen.getByText(/协作报告未提供该成员的动作列表/)).toBeInTheDocument()
  })

  it('does not turn a pending or failed usage read into unexecuted', () => {
    const member: TeamMemberSummary = {
      session: 'run-1',
      id: 'review',
      role: 'reviewer',
    }
    const first = renderDetail({ member, usageError: 'GET /api/logs/collaboration 503', usageDetails: undefined })
    expect(screen.getByTestId('member-usage-error')).toHaveTextContent(/用量明细读取失败/)
    expect(screen.getByTestId('member-usage-error')).toHaveTextContent(/demo · #42/)
    expect(screen.getByTestId('member-usage-error')).toHaveTextContent(/成员 review/)
    expect(screen.getByTestId('member-usage-error')).toHaveTextContent('GET /api/logs/collaboration 503')
    expect(screen.getByTestId('member-actions-empty')).toHaveTextContent('暂无可查看的动作')
    expect(screen.getByTestId('member-actions-empty')).toHaveTextContent(
      '用量明细读取失败，尚不能确认是否已执行。',
    )
    expect(screen.queryByText('尚未执行')).not.toBeInTheDocument()
    first.unmount()

    renderDetail({ member, usageLoading: true, usageDetails: undefined })
    expect(screen.getByTestId('member-usage-loading')).toHaveTextContent('正在读取该成员的用量明细')
    expect(screen.getByTestId('member-actions-empty')).toHaveTextContent(
      '用量明细仍在读取，尚不能确认是否已执行。',
    )
    expect(screen.queryByText('尚未执行')).not.toBeInTheDocument()
  })
})

describe('TeamMemberDetail authorized originals and local failures', () => {
  it('loads a team usage original on demand and keeps verified facts when it fails', async () => {
    const user = userEvent.setup()
    const digest = 'b'.repeat(64)
    const fetchFn = vi.fn(async (path: string) => {
      if (path === '/api/logs/event?project=demo&issue=42&id=evt-ok') {
        return jsonResponse({
          journal: {
            files: [{ rel: 'usage.json', digest, status: 'online', download_url: '/api/artifacts/1' }],
            gaps: [],
          },
        })
      }
      if (path === '/api/logs/event?project=demo&issue=42&id=evt-fail') {
        return jsonResponse({ message: 'hidden' }, 500)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)

    const member = makeMember({
      usage: {
        requests: 1,
        reported: 1,
        true_zero: 0,
        missing: 0,
        input_tokens: 100,
        output_tokens: 20,
      },
      actions: [{ id: 'a1', time: AT(1), kind: 'done', text: '已核实动作仍保留' }],
    })
    const { rerender } = render(
      <TeamMemberDetail
        project="demo"
        issue="42"
        member={member}
        usageDetails={[makeDetail({ record_event_id: 'evt-ok', record_digest: digest })]}
        onClose={vi.fn()}
      />,
    )
    expect(screen.getByTestId('usage-original')).toHaveTextContent('原件摘要 bbbbbbbbbbbb')
    expect(fetchFn).not.toHaveBeenCalled()
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const file = await screen.findByTestId('usage-original-file')
    expect(file).toHaveTextContent('在线')
    expect(file).toHaveTextContent(digest.slice(0, 12))

    rerender(
      <TeamMemberDetail
        project="demo"
        issue="42"
        member={member}
        usageDetails={[makeDetail({ record_event_id: 'evt-fail', record_digest: digest })]}
        onClose={vi.fn()}
      />,
    )
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const original = within(await screen.findByTestId('usage-original'))
    expect(await original.findByRole('alert')).toHaveTextContent('服务出现内部错误，请稍后重试')
    expect(screen.getByText('已核实动作仍保留')).toBeInTheDocument()
    expect(screen.getByText(/请求 1 次 · 已报 1/)).toBeInTheDocument()
  })

  it('keeps legacy usage rows viewable with missing original anchors and no guessed link', () => {
    const fetchFn = vi.fn(async () => {
      throw new Error('unexpected fetch')
    })
    vi.stubGlobal('fetch', fetchFn)
    const legacy = makeDetail({
      record_event_id: undefined,
      record_digest: undefined,
      record_rel: undefined,
      fact: { ...makeDetail().fact, file: undefined, line: undefined },
    })
    renderDetail({ member: makeMember(), usageDetails: [legacy] })
    const missing = screen.getByTestId('usage-original-missing-basis')
    expect(missing).toHaveTextContent('原件定位依据缺失')
    expect(missing).toHaveTextContent('可定位范围')
    expect(missing).toHaveTextContent('项目 demo')
    expect(missing).toHaveTextContent('工单 #42')
    expect(missing).toHaveTextContent('记录渠道 team')
    expect(missing).toHaveTextContent('记录键 run-1')
    expect(fetchFn).not.toHaveBeenCalled()
  })

  it('reads viewable message originals on demand and localizes missing legacy records', async () => {
    const user = userEvent.setup()
    const fetchFn = vi.fn(async (path: string) => {
      if (path === '/api/logs/event?project=demo&issue=42&id=msg-1') {
        return jsonResponse({
          event: {
            id: 'msg-1',
            project: 'demo',
            issue: '42',
            kind: 'message',
            agent: 'dev',
            role: 'worker',
            time: AT(5),
            text: '完整消息正文\n第二行不截断',
          },
          origin: { storage: 'segment' },
        })
      }
      if (path === '/api/logs/event?project=demo&issue=42&id=msg-gone') {
        return jsonResponse({}, 404)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const onLocate = vi.fn()
    const member = makeMember({
      conversation: [
        { id: 'msg-1', time: AT(5), from: 'dev', to: 'lead' },
        { time: '', from: 'lead', to: 'dev', missing: true },
        { id: 'msg-gone', time: AT(2), from: 'dev', to: 'ops', missing: true },
      ],
    })
    renderDetail({ member, onLocate })

    expect(fetchFn).not.toHaveBeenCalled()
    const rows = screen.getAllByTestId('member-conversation-item')
    expect(rows).toHaveLength(3)
    expect(rows[0]).toHaveTextContent('dev → lead')
    expect(rows[1]).toHaveTextContent('时间未记录')
    expect(rows[1]).toHaveTextContent(/旧记录缺少事件 ID，无法定位原文/)
    expect(within(rows[1]).queryByRole('button', { name: '展开原文' })).not.toBeInTheDocument()

    await user.click(within(rows[0]).getByRole('button', { name: '展开原文' }))
    expect(await within(rows[0]).findByText(/完整消息正文/)).toBeInTheDocument()
    expect(fetchFn).toHaveBeenLastCalledWith(
      '/api/logs/event?project=demo&issue=42&id=msg-1',
      expect.anything(),
    )
    await user.click(within(rows[0]).getByRole('button', { name: '收起原文' }))
    expect(within(rows[0]).queryByText(/完整消息正文/)).not.toBeInTheDocument()

    await user.click(within(rows[2]).getByRole('button', { name: '展开原文' }))
    expect(await within(rows[2]).findByRole('alert')).toHaveTextContent(
      '未找到该记录（可能已缺失或当前不可见）',
    )

    await user.click(within(rows[0]).getByRole('button', { name: '查找相关消息日志' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: { project: 'demo', issue: '42', kind: 'message', session: 'run-1', agent: 'dev' },
    })
  })
})

describe('TeamMemberDetail member switching isolation', () => {
  it('clears the previous member, aborts stale original loads and ignores foreign usage rows', async () => {
    const user = userEvent.setup()
    let releaseA!: (response: Response) => void
    const pendingA = new Promise<Response>((resolve) => {
      releaseA = resolve
    })
    let signalA: AbortSignal | undefined
    const fetchFn = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === '/api/logs/event?project=demo&issue=42&id=msg-a') {
        signalA = init?.signal ?? undefined
        return pendingA
      }
      if (path === '/api/logs/event?project=demo&issue=42&id=msg-b') {
        return jsonResponse({
          event: {
            id: 'msg-b',
            project: 'demo',
            issue: '42',
            kind: 'message',
            agent: 'dev',
            role: 'worker',
            time: AT(9),
            text: '成员 B 的消息原文',
          },
          origin: { storage: 'segment' },
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)

    const memberA = makeMember({
      actions: [{ id: 'a-action', time: AT(1), kind: 'done', text: '成员 A 的动作' }],
      conversation: [{ id: 'msg-a', time: AT(1), from: 'dev', to: 'lead' }],
    })
    const detailA = makeDetail({
      record_event_id: 'evt-a',
      record_key: 'run-1',
      agent: 'dev',
      fact: { ...makeDetail().fact, request_id: 'req-a' },
    })
    const memberB: TeamMemberSummary = {
      session: 'run-2',
      id: 'dev',
      role: 'worker',
      name: '开发 B',
      actions: [{ id: 'b-action', time: AT(9), kind: 'done', text: '成员 B 的动作' }],
      conversation: [{ id: 'msg-b', time: AT(9), from: 'dev', to: 'lead' }],
    }
    const detailB = makeDetail({
      record_event_id: 'evt-b',
      record_key: 'run-2',
      agent: 'dev',
      fact: { ...makeDetail().fact, request_id: 'req-b', occurred_at: '2026-03-01T11:00:00+08:00' },
    })

    const view = renderDetail({ member: memberA, usageDetails: [detailA] })
    expect(screen.getByText('成员 A 的动作')).toBeInTheDocument()
    await user.click(within(screen.getAllByTestId('member-conversation-item')[0]).getByRole('button', {
      name: '展开原文',
    }))
    await waitFor(() => expect(signalA).toBeDefined())

    // B receives a stale A usage detail alongside its own; only B's row may show.
    view.rerender(
      <TeamMemberDetail
        project="demo"
        issue="42"
        member={memberB}
        usageDetails={[detailA, detailB]}
        onClose={view.props.onClose}
        onLocate={view.props.onLocate}
        onOpenIssue={view.props.onOpenIssue}
      />,
    )
    expect(signalA?.aborted).toBe(true)
    releaseA(jsonResponse({
      event: {
        id: 'msg-a',
        project: 'demo',
        issue: '42',
        kind: 'message',
        agent: 'dev',
        role: 'worker',
        time: AT(1),
        text: '成员 A 的旧原文',
      },
      origin: { storage: 'segment' },
    }))
    await new Promise((resolve) => setTimeout(resolve, 20))
    expect(screen.queryByText('成员 A 的动作')).not.toBeInTheDocument()
    expect(screen.queryByText(/成员 A 的旧原文/)).not.toBeInTheDocument()
    expect(screen.getByText('成员 B 的动作')).toBeInTheDocument()
    expect(screen.getByTestId('member-usage-ignored')).toHaveTextContent(
      '有 1 条调用明细与本成员/本轮范围不一致，已忽略',
    )
    const details = screen.getAllByTestId('usage-detail')
    expect(details).toHaveLength(1)
    expect(details[0]).toHaveTextContent('req-b')
    expect(details[0]).not.toHaveTextContent('req-a')
    expect(screen.getByText(/运行标记 run-2/)).toBeInTheDocument()

    await user.click(within(screen.getAllByTestId('member-conversation-item')[0]).getByRole('button', {
      name: '展开原文',
    }))
    expect(await screen.findByText(/成员 B 的消息原文/)).toBeInTheDocument()
    expect(screen.queryByText(/成员 A 的旧原文/)).not.toBeInTheDocument()
  })
})
