import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import OpsArea from './components/ops/OpsArea'
import OpsRuntime from './components/ops/OpsRuntime'
import type { OpsViewProps } from './components/ops/contracts'
import { isValidTeamSnapshot, normalizeStatus } from './components/ops/runtimeModel'
import type { StatusResponse } from './api/types'
import { jsonResponse } from './test/helpers'

// 运行态 view tests (issue #628): GET /api/status with no-store, 10s auto
// refresh + manual refresh, project config / runner capacity / active team
// leases / runtime snapshot / merge queue / channel health, malformed and
// failure paths (redacted errors, last valid snapshot retained, retry
// recovers) and the ops shell integration where the shared alert banner
// stays visible.

const props: OpsViewProps = {
  projects: ['foo', 'bar'],
  project: '',
  onProjectChange: () => {},
  onOpenIssue: () => {},
}

function makeStatus(): StatusResponse {
  return {
    runners: [
      {
        id: 'runner-a',
        name: 'mac',
        capacity: 2,
        active: 1,
        version: 'dev',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: true,
      },
      {
        id: 'runner-b',
        capacity: 4,
        active: 0,
        version: 'v1.2.3',
        started_at: '2026-12-19T00:00:00Z',
        last_seen: '2026-12-20T00:04:00Z',
        online: false,
      },
    ],
    teams: [
      {
        project: 'foo',
        issue: '12',
        title: 'feat: demo',
        runner_id: 'runner-a',
        runner_name: 'mac',
        ttl_seconds: 60,
        waiting: true,
        started: true,
        snapshot: {
          used_seconds: 70,
          limit_seconds: 600,
          paused: false,
          watchdog_seconds: 90,
          rotate_bytes: 1000,
          members: [
            {
              id: 'lead',
              role: 'lead',
              state: 'running',
              activity: 'git status',
              elapsed_seconds: 12,
              idle_seconds: 30,
              tool_active: false,
              context_bytes: 100,
              rotations: 1,
            },
            {
              id: 'worker-a',
              role: 'worker',
              state: 'running',
              activity: 'go test',
              elapsed_seconds: 5,
              idle_seconds: 4,
              tool_active: true,
              context_bytes: 500,
              rotations: 2,
            },
          ],
        },
      },
      {
        project: 'bar',
        issue: '13',
        runner_id: 'runner-b',
        ttl_seconds: 30,
        waiting: false,
        started: false,
      },
    ],
    projects: [
      {
        name: 'foo',
        kind: 'local',
        base: 'main',
        manual: false,
        require_spec: false,
        approval: { mode: 'auto', protected_branches: [], protected_paths: [] },
        queue: [
          { issue: '12', stage: 'wait', drifts: 1, note: '等待前序候选' },
          {
            issue: '13',
            stage: 'publish',
            drifts: 0,
            note: '等待托管 CI 结果',
            wait: {
              kind: 'checks',
              fault: false,
              count: 2,
              next: '2026-12-22T09:50:03+08:00',
              reason: '必需检查 “apps” 尚未上报或仍在运行',
            },
          },
        ],
      },
    ],
    channels: {
      intake: { state: 'disabled' },
      feishu: { state: 'connected', at: '2026-12-20T00:00:00Z' },
    },
  }
}

function clone<T>(v: T): T {
  return JSON.parse(JSON.stringify(v)) as T
}

function stubStatus(status: unknown = makeStatus()) {
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    // Issue #982: the Runner 与 Team page opts into project_tasks; other
    // pages keep the plain endpoint byte-for-byte.
    expect(path === '/api/status' || path === '/api/status?project_tasks=1').toBe(true)
    expect(init?.cache).toBe('no-store')
    return jsonResponse(status)
  })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

async function renderLoaded(status: unknown = makeStatus()) {
  stubStatus(status)
  const utils = render(<OpsRuntime {...props} />)
  await screen.findByTestId('runtime-data')
  return utils
}

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  delete (document as unknown as { hidden?: boolean }).hidden
})

describe('OpsRuntime data rendering', () => {
  it('reads GET /api/status with no-store and renders config, capacity, leases, snapshot, queue and channels', async () => {
    await renderLoaded()
    const fetchMock = vi.mocked(globalThis.fetch)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(fetchMock.mock.calls[0][0]).toBe('/api/status')
    expect((fetchMock.mock.calls[0][1] as RequestInit).cache).toBe('no-store')

    expect(screen.getByLabelText('系统总览')).toBeInTheDocument()
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('更新于')
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('10 秒后自动刷新')
    expect(screen.getByTestId('runtime-summary')).toHaveTextContent(
      '在线 Runner 1 台 · 失联 1 台 · 运行中 1 / 2（可再领 1 单）',
    )

    const runners = screen.getAllByTestId('runtime-runner')
    expect(runners).toHaveLength(2)
    expect(runners[0]).toHaveTextContent('mac')
    expect(runners[0]).toHaveTextContent('runner-a')
    expect(runners[0]).toHaveTextContent('在线')
    expect(runners[0]).toHaveTextContent('版本：dev')
    expect(runners[0]).toHaveTextContent('活跃 / 容量：1 / 2')
    expect(runners[0]).toHaveTextContent('剩余容量：1')
    expect(runners[0]).toHaveTextContent('启动时间：')
    expect(runners[0]).toHaveTextContent('最近上报：')
    expect(runners[1]).toHaveTextContent('runner-b')
    expect(runners[1]).toHaveTextContent('失联')
    expect(runners[1]).toHaveTextContent('超过失联阈值未上报')
    expect(runners[1]).not.toHaveTextContent('剩余容量')
    expect(runners[1]).not.toHaveTextContent('未启用')

    const teams = screen.getAllByTestId('runtime-team')
    expect(teams[0]).toHaveTextContent('foo · #12')
    expect(runners[0]).toHaveTextContent('foo · #12')
    expect(runners[1]).not.toHaveTextContent('foo · #12')
    expect(teams[0]).toHaveTextContent('已启动')
    expect(teams[0]).toHaveTextContent('等待答复')
    expect(teams[0]).toHaveTextContent('feat: demo')
    expect(teams[0]).toHaveTextContent('租约心跳：剩余 60 秒（续期即刷新）')
    expect(teams[0]).not.toHaveTextContent('剩余 TTL')
    expect(teams[0]).toHaveTextContent('已运行 / 时长上限：1 分钟 / 10 分钟')
    expect(teams[0]).toHaveTextContent('无进展自动中止上限：1 分钟')
    expect(teams[0]).toHaveTextContent('本轮耗时：12 秒')
    expect(teams[0]).toHaveTextContent('最近活动（脱敏摘要）：git status')
    expect(teams[0]).toHaveTextContent('已无进展 30 秒 · 剩余 1 分钟')
    expect(teams[0]).toHaveTextContent('当前活动（脱敏摘要）：go test')
    expect(teams[0]).toHaveTextContent('工具执行中（不计无进展超时）· 已空闲 4 秒')
    expect(teams[0]).toHaveTextContent('上下文进度：500 / 1000 字节（50%）· 已轮换 2 次')
    expect(teams[1]).toHaveTextContent('当前运行尚未上报运行状态')

    const projects = screen.getAllByTestId('runtime-project')
    const card = within(projects[0])
    expect(card.getByRole('heading', { name: 'foo' })).toBeVisible()
    expect(card.getByText('本地仓库')).toBeVisible()
    expect(card.getByTitle('目标分支：main')).toHaveTextContent('main')
    expect(card.getByText('自动交付：当前无需人工审批')).toBeVisible()
    expect(card.getByText('无需提供')).toBeVisible()
    expect(card.getByTestId('project-rules-branches')).toHaveTextContent('未设置')
    expect(card.getByTestId('project-rules-paths')).toHaveTextContent('未设置')
    expect(card.queryByTestId('project-rules-warning')).toBeNull()
    expect(card.getByText('2 张工单')).toBeVisible()
    expect(projects[0]).toHaveTextContent('第 1 位')
    expect(projects[0]).toHaveTextContent('#12')
    expect(projects[0]).toHaveTextContent('排队等待')
    expect(projects[0]).toHaveTextContent('连续失败 1 次')
    expect(projects[0]).toHaveTextContent('说明：等待前序候选')
    expect(projects[0]).toHaveTextContent('#13')
    expect(projects[0]).toHaveTextContent('检查中')

    const channels = screen.getAllByTestId('runtime-channel')
    expect(channels[0]).toHaveTextContent('Intake 讨论服务')
    expect(channels[0]).toHaveTextContent('未启用')
    expect(channels[0]).not.toHaveTextContent('失联')
    expect(channels[1]).toHaveTextContent('飞书')
    expect(channels[1]).toHaveTextContent('长连接已连接')
    expect(channels[1]).toHaveTextContent('最近状态时间：')
    expect(channels[1]).not.toHaveTextContent('飞书 Webhook')

    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('sums only online runners per-node for remaining capacity and excludes offline nodes', async () => {
    const s = makeStatus()
    s.runners = [
      {
        id: 'r-a',
        capacity: 2,
        active: 1,
        version: 'dev',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: true,
      },
      {
        id: 'r-b',
        capacity: 3,
        active: 3,
        version: 'v1',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: true,
      },
      {
        id: 'r-c',
        capacity: 1,
        active: 4,
        version: 'v2',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: true,
      },
      {
        id: 'r-d',
        capacity: 5,
        active: 1,
        version: 'v3',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: false,
      },
    ]
    await renderLoaded(s)
    expect(screen.getByTestId('runtime-summary')).toHaveTextContent(
      '在线 Runner 3 台 · 失联 1 台 · 运行中 8 / 6（可再领 1 单）',
    )
    const over = screen
      .getAllByTestId('runtime-runner')
      .find((el) => el.textContent?.includes('r-c'))
    expect(over).toHaveTextContent('剩余容量：0')
  })

  it('exposes two titled sources on the same shared machine and opens their own projects', async () => {
    const status = makeStatus()
    status.teams[1] = {
      ...status.teams[1], issue: '12', title: 'Other project work', runner_id: 'runner-a',
    }
    const onOpenIssue = vi.fn()
    stubStatus(status)
    render(<OpsRuntime {...props} project="foo" page={{ id: 'runner-team', label: 'Runner 与 Team' }} onOpenIssue={onOpenIssue} />)

    const [shared, other] = await screen.findAllByTestId('runtime-runner')
    expect(shared).toHaveTextContent('整机共享')
    expect(shared).toHaveTextContent('当前运行尚未上报运行状态')
    expect(other).not.toHaveTextContent('Other project work')
    fireEvent.click(within(shared).getByRole('button', { name: 'foo · #12 · feat: demo' }))
    fireEvent.click(within(shared).getByRole('button', { name: 'bar · #12 · Other project work' }))
    expect(onOpenIssue.mock.calls).toEqual([['foo', '12'], ['bar', '12']])
  })

  it('places verified resource and service exceptions at the top of the overview', async () => {
    const status = makeStatus()
    status.runners[0].active = 3
    delete status.teams[1].runner_id
    status.channels.intake.state = 'error'
    await renderLoaded(status)

    const exceptions = screen.getByRole('region', { name: '需关注' })
    expect(exceptions).toHaveTextContent('runner-b')
    expect(exceptions).toHaveTextContent('槽位已用满')
    expect(exceptions).toHaveTextContent('bar · #13')
    expect(exceptions).toHaveTextContent('未归属 Runner')
    expect(exceptions).toHaveTextContent('快照未上报')
    expect(exceptions).toHaveTextContent('Intake 讨论服务异常')
  })

  it('renders merge queue waits: normal hosted CI, fault retry steps and legacy entries', async () => {
    const s = makeStatus()
    s.projects[0].queue = [
      {
        issue: '678',
        stage: 'publish',
        drifts: 0,
        note: '等待托管 CI 结果',
        wait: {
          kind: 'checks',
          fault: false,
          count: 2,
          next: '2026-12-22T09:50:03+08:00',
          reason: '必需检查 “apps” 尚未上报或仍在运行',
        },
      },
      {
        issue: '680',
        stage: 'publish',
        drifts: 0,
        note: '等待外部故障自动重试',
        wait: {
          kind: 'merge',
          fault: true,
          count: 3,
          next: '2026-12-22T10:20:20Z',
          reason: 'gh: HTTP 429: rate limit exceeded',
        },
      },
      {
        issue: '681',
        stage: 'checks',
        drifts: 1,
        wait: {
          kind: 'model',
          fault: false,
          count: 4,
          next: '2026-12-22T11:00:00Z',
          reason: '',
        },
      },
      { issue: '682', stage: 'publish', drifts: 0 },
    ]
    await renderLoaded(s)
    const rows = screen.getAllByTestId('runtime-queue-row')
    expect(rows).toHaveLength(4)
    expect(rows[0]).toHaveTextContent('检查中')
    expect(rows[0]).not.toHaveTextContent('发布中')
    expect(rows[0]).toHaveTextContent('等待 CI 完成：已查询 2 次')
    expect(rows[0]).toHaveTextContent(
      `下次查询：${new Date('2026-12-22T09:50:03+08:00').toLocaleString()}`,
    )
    expect(rows[0]).not.toHaveTextContent('复检')
    expect(rows[0]).toHaveTextContent('原因：必需检查 “apps” 尚未上报或仍在运行')
    expect(rows[1]).toHaveTextContent('发布中')
    expect(rows[1]).toHaveTextContent('外部故障自动重试（步骤：合入）')
    expect(rows[1]).toHaveTextContent('第 3 次重试')
    expect(rows[1]).toHaveTextContent(
      `下次重试：${new Date('2026-12-22T10:20:20Z').toLocaleString()}`,
    )
    expect(rows[1]).toHaveTextContent('原因：gh: HTTP 429: rate limit exceeded')
    expect(rows[2]).toHaveTextContent('检查中')
    expect(rows[2]).toHaveTextContent('外部故障自动重试（步骤：模型服务）')
    expect(rows[2]).not.toHaveTextContent('原因：')
    expect(rows[3]).toHaveTextContent('发布中')
    expect(rows[3]).not.toHaveTextContent('下次查询')
    expect(rows[3]).not.toHaveTextContent('下次重试')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('keeps each project’s branch, rules and queue state together for comparison', async () => {
    const data = makeStatus()
    data.projects.push({
      ...data.projects[0], name: 'Orbit', kind: 'github', repo: 'orbit/demo', base: 'release/v4',
      manual: true, require_spec: true,
      approval: { mode: 'manual', protected_branches: ['main'], protected_paths: ['AGENTS.md'] },
      queue: [],
    })
    await renderLoaded(data)
    const orbit = within(screen.getByRole('article', { name: 'Orbit' }))
    expect(orbit.getByText('GitHub')).toBeVisible()
    expect(orbit.getByText('orbit/demo')).toBeVisible()
    expect(orbit.getByTitle('目标分支：release/v4')).toHaveTextContent('release/v4')
    expect(orbit.getByText('全部人工：所有交付需人工审批')).toBeVisible()
    expect(orbit.getByText('需要提供')).toBeVisible()
    expect(orbit.getByTestId('project-rules-branches')).toHaveTextContent('main')
    expect(orbit.getByTestId('project-rules-paths')).toHaveTextContent('AGENTS.md')
    expect(orbit.getByText('暂无排队工单')).toBeVisible()
    expect(orbit.queryByTestId('runtime-queue-row')).toBeNull()
    expect(screen.getByRole('article', { name: 'foo' })).not.toHaveTextContent('暂无排队工单')
  })

  it('renders queue_error as an explicit warning without queue rows', async () => {
    const s = makeStatus()
    s.projects[0].name = 'bar'
    s.projects[0].queue_error = true
    await renderLoaded(s)
    const card = screen.getByTestId('runtime-project')
    expect(card).toHaveTextContent('bar')
    expect(card).toHaveTextContent('合并队列暂不可用')
    expect(card).not.toHaveTextContent('#12')
    expect(screen.queryAllByTestId('runtime-queue-row')).toHaveLength(0)
  })

  it('renders empty states and normalizes Go null slices', async () => {
    const status = {
      runners: null,
      teams: null,
      projects: [
        {
          name: 'foo',
          kind: 'local',
          base: 'main',
          manual: false,
          require_spec: false,
          queue: null,
        },
      ],
      channels: { intake: { state: 'disabled' }, feishu: { state: 'disabled', at: null } },
    }
    await renderLoaded(status)
    expect(screen.getByTestId('runtime-summary')).toHaveTextContent(
      '在线 Runner 0 台 · 失联 0 台 · 运行中 0 / 0（可再领 0 单）',
    )
    expect(screen.getByText('暂无 Runner 上报，当前没有活跃 Team。')).toBeInTheDocument()
    expect(screen.queryByText('暂无在线 Runner。')).not.toBeInTheDocument()
    expect(screen.getByText('暂无排队工单')).toBeVisible()
  })

  it('groups teams under their runner, including duplicate names, missing heartbeats and unassigned teams', async () => {
    const s = makeStatus()
    s.runners[1].name = 'mac'
    s.teams.push(
      {
        project: 'foo',
        issue: '13',
        stage: '独立审查中',
        runner_id: 'runner-b',
        runner_name: 'mac',
        ttl_seconds: 20,
        started: true,
        waiting: false,
      },
      {
        project: 'bar',
        issue: '14',
        runner_id: 'runner-c',
        runner_name: 'ubuntu',
        ttl_seconds: 10,
        started: false,
        waiting: false,
      },
      { project: 'bar', issue: '15', ttl_seconds: 9, started: true, waiting: false },
    )
    await renderLoaded(s)
    const cards = screen.getAllByTestId('runtime-runner')
    expect(cards).toHaveLength(4)
    expect(cards[0]).toHaveTextContent('mac')
    expect(cards[0]).toHaveTextContent('runner-a')
    expect(cards[0]).toHaveTextContent('#12')
    expect(cards[0]).not.toHaveTextContent('#13')
    expect(cards[1]).toHaveTextContent('mac')
    expect(cards[1]).toHaveTextContent('runner-b')
    expect(cards[1]).toHaveTextContent('失联')
    expect(cards[1]).toHaveTextContent('#13')
    expect(cards[1]).toHaveTextContent('独立审查中')
    expect(cards[1]).not.toHaveTextContent('#12')
    expect(cards[2]).toHaveTextContent('ubuntu')
    expect(cards[2]).toHaveTextContent('runner-c')
    expect(cards[2]).toHaveTextContent('暂无心跳')
    expect(cards[2]).toHaveTextContent('#14')
    expect(cards[3]).toHaveTextContent('未记录 Runner')
    expect(cards[3]).toHaveTextContent('#15')
    expect(cards[3]).not.toHaveTextContent('暂无心跳')
  })

  it('keeps legacy teams without runner ids visible and ignores malformed optional labels', async () => {
    const s = clone(makeStatus()) as unknown as {
      runners: Record<string, unknown>[]
      teams: Record<string, unknown>[]
    }
    delete s.runners[0].name
    delete s.runners[1].name
    delete s.teams[0].runner_id
    delete s.teams[0].runner_name
    delete s.teams[1].runner_id
    s.runners[0].name = 42
    s.teams[0].stage = ['not-a-stage']
    await renderLoaded(s)
    const cards = screen.getAllByTestId('runtime-runner')
    expect(cards).toHaveLength(3)
    expect(cards[0]).toHaveTextContent('runner-a')
    expect(cards[1]).toHaveTextContent('runner-b')
    expect(cards[2]).toHaveTextContent('未记录 Runner')
    expect(cards[2]).toHaveTextContent('#12')
    expect(cards[2]).toHaveTextContent('#13')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getAllByTestId('runtime-team')).toHaveLength(2)
  })

  it('renders distinct channel states and channel timestamps', async () => {
    const s = makeStatus()
    s.channels.intake = { state: 'ok', at: '2026-12-20T01:00:00Z' }
    s.channels.feishu = { state: 'webhook' }
    await renderLoaded(s)
    const channels = screen.getAllByTestId('runtime-channel')
    expect(channels[0]).toHaveTextContent('正常')
    expect(channels[0]).toHaveTextContent('最近调用：')
    expect(channels[1]).toHaveTextContent('Webhook')
    expect(channels[1]).not.toHaveTextContent('长连接')
  })
})

it('routes the system runtime tabs to their own content using one status read', async () => {
  const status = makeStatus()
  status.projects.push({ ...status.projects[0], name: 'bar', queue: [] })
  status.audit_preservation = { complete: true, pending: 0 }
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['foo', 'bar'], version: 'v1.0' })
    if (path === '/api/items') return jsonResponse({ items: [] })
    if (path === '/api/status' || path === '/api/status?project_tasks=1') {
      expect(init?.cache).toBe('no-store')
      return jsonResponse(status)
    }
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  const onOpenIssue = vi.fn()
  const onScopeChange = vi.fn()
  render(<OpsArea onOpenIssue={onOpenIssue} onScopeChange={onScopeChange} />)
  const navigate = (label: string) => {
    fireEvent.click(screen.getByRole('tab', { name: label }))
    expect(screen.getByRole('tab', { name: label, selected: true })).toBeInTheDocument()
  }

  expect(await screen.findByText('ClickVibe · v1.0')).toBeVisible()
  navigate('系统总览')
  expect(await screen.findByTestId('runtime-summary')).toBeVisible()

  navigate('Runner 与 Team')
  expect(screen.getByRole('button', { name: 'foo · #12 · feat: demo' })).toBeVisible()
  expect(screen.queryByTestId('runtime-channel')).toBeNull()

  navigate('项目运行状态')
  expect(screen.getByRole('article', { name: 'foo' })).toBeVisible()
  expect(screen.getByRole('article', { name: 'bar' })).toBeVisible()
  expect(screen.queryByTestId('runtime-runner')).toBeNull()
  fireEvent.change(screen.getByLabelText('系统项目筛选'), { target: { value: 'bar' } })
  expect(screen.queryByRole('article', { name: 'foo' })).toBeNull()
  expect(onScopeChange).toHaveBeenLastCalledWith({ page: 'project-runtime', project: 'bar' })
  expect(onOpenIssue).not.toHaveBeenCalled()

  navigate('渠道健康')
  expect(screen.getByText('飞书')).toBeVisible()
  expect(screen.getByText('Intake 讨论服务')).toBeVisible()
  expect(screen.queryByRole('article', { name: 'bar' })).toBeNull()

  navigate('审计留证')
  expect(screen.getByTestId('runtime-audit')).toBeVisible()
  expect(screen.queryByTestId('runtime-channel')).toBeNull()

  navigate('Runner 与 Team')
  expect(screen.getByRole('button', { name: 'foo · #12 · feat: demo' })).toBeVisible()
  navigate('项目运行状态')
  expect(screen.getByLabelText('系统项目筛选')).toHaveValue('bar')
  // One shared snapshot plus the opt-in project_tasks read issued on first
  // entry to Runner 与 Team; further tab switches stay on that snapshot.
  const statusCalls = fetchMock.mock.calls.filter(([path]) => path.startsWith('/api/status'))
  expect(statusCalls).toHaveLength(2)
  expect(statusCalls[0][0]).toBe('/api/status')
  expect(statusCalls[1][0]).toBe('/api/status?project_tasks=1')
})

describe('OpsRuntime refresh lifecycle', () => {
  it('counts down on project runtime and restarts only after the manual read finishes', async () => {
    vi.useFakeTimers()
    const fetchMock = stubStatus()
    render(<OpsRuntime {...props} page={{ id: 'project-runtime', label: '项目运行状态' }} />)
    const advance = async (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    await advance(3000)
    const meta = screen.getByTestId('runtime-meta')
    expect(meta).toHaveTextContent('7 秒后自动刷新')
    let finish!: (response: Response) => void
    fetchMock.mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve }))
    const button = screen.getByRole('button', { name: '手动刷新运行态' })
    fireEvent.click(button)
    expect(button).toHaveTextContent('刷新中')
    expect(meta).not.toHaveTextContent('秒后')
    await advance(11000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    finish(jsonResponse(makeStatus()))
    await advance(0)
    expect(meta).toHaveTextContent('10 秒后自动刷新')
    await advance(9999)
    expect(meta).toHaveTextContent('1 秒后自动刷新')
    expect(fetchMock).toHaveBeenCalledTimes(2)
    await advance(1)
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(meta).toHaveTextContent('10 秒后自动刷新')
  })

  it('auto-refreshes every 10 seconds, supports manual refresh and stops on unmount', async () => {
    vi.useFakeTimers()
    let n = 0
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/status')
      expect(init?.cache).toBe('no-store')
      n++
      const s = makeStatus()
      s.runners[0].id = `runner-${n}`
      return jsonResponse(s)
    })
    vi.stubGlobal('fetch', fetchMock)

    const { unmount } = render(<OpsRuntime {...props} />)
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.getByText('runner-1')).toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
    })
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(screen.getByText('runner-2')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(screen.getByText('runner-3')).toBeInTheDocument()

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
    })
    expect(fetchMock).toHaveBeenCalledTimes(4)
    expect(screen.getByText('runner-4')).toBeInTheDocument()

    unmount()
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000)
    })
    expect(fetchMock).toHaveBeenCalledTimes(4)
  })

  it('discards a late response from a superseded manual refresh', async () => {
    vi.useFakeTimers()
    const releases: ((r: Response) => void)[] = []
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          releases.push(resolve)
        }),
    )
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} />)
    expect(fetchMock).toHaveBeenCalledTimes(1)

    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    expect(fetchMock).toHaveBeenCalledTimes(2)
    const late = makeStatus()
    late.runners[0].id = 'runner-late'
    const fresh = makeStatus()
    fresh.runners[0].id = 'runner-fresh'
    await act(async () => {
      releases[1](jsonResponse(fresh))
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.getByText('runner-fresh')).toBeInTheDocument()
    await act(async () => {
      releases[0](jsonResponse(late))
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.queryByText('runner-late')).not.toBeInTheDocument()
    expect(screen.getByText('runner-fresh')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('pauses polling while hidden, resumes immediately when visible, and discards hidden responses', async () => {
    vi.useFakeTimers()
    let releaseSecond!: (r: Response) => void
    const fetchMock = vi.fn(async () => {
      if (fetchMock.mock.calls.length === 2) {
        return new Promise<Response>((resolve) => {
          releaseSecond = resolve
        })
      }
      const s = makeStatus()
      s.runners[0].id = `runner-${fetchMock.mock.calls.length}`
      return jsonResponse(s)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} />)
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.getByText('runner-1')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    expect(fetchMock).toHaveBeenCalledTimes(2)
    Object.defineProperty(document, 'hidden', { configurable: true, value: true })
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'))
      releaseSecond(jsonResponse(makeStatus()))
      await vi.advanceTimersByTimeAsync(30_000)
    })
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(screen.getByText('runner-1')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()

    Object.defineProperty(document, 'hidden', { configurable: true, value: false })
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(screen.getByText('runner-3')).toBeInTheDocument()
  })
})

describe('OpsRuntime failure paths', () => {
  it('keeps the last valid snapshot on HTTP failure, shows a redacted error and recovers on retry', async () => {
    let call = 0
    const fetchMock = vi.fn(async () => {
      call++
      if (call === 1) return jsonResponse(makeStatus())
      if (call === 2) {
        return new Response(
          JSON.stringify({ error: 'CV_ADMIN_PASSWORD=hunter2 raw internal detail' }),
          { status: 503, headers: { 'Content-Type': 'application/json' } },
        )
      }
      return jsonResponse(makeStatus())
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} />)
    expect(await screen.findByText('runner-a')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('运行态读取失败：服务暂时不可用，请稍后重试')
    expect(alert).not.toHaveTextContent('hunter2')
    expect(alert).not.toHaveTextContent('CV_ADMIN_PASSWORD')
    expect(screen.queryByTestId('runtime-queue-error-scope')).not.toBeInTheDocument()
    // Issue #1084: the refresh failure keeps the last valid snapshot on
    // screen (no flash-to-zero) and marks the meta stale instead.
    expect(screen.getByText('runner-a')).toBeInTheDocument()
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('更新于')
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('刷新失败，显示最近有效数据')

    fireEvent.click(screen.getByRole('button', { name: '重试' }))
    expect(await screen.findByText('runner-a')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('更新于')
    expect(screen.getByTestId('runtime-meta')).not.toHaveTextContent('刷新失败')
  })

  it('keeps the last valid snapshot when the refreshed payload is malformed', async () => {
    vi.useFakeTimers()
    let call = 0
    const fetchMock = vi.fn(async () => {
      call++
      if (call === 1) return jsonResponse(makeStatus())
      return jsonResponse('not-a-status-document')
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} />)
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.getByText('runner-a')).toBeInTheDocument()

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
    })
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('GET /api/status 运行态数据异常，保留最近有效数据')
    expect(screen.getByText('runner-a')).toBeInTheDocument()
    expect(screen.getByTestId('runtime-meta')).toHaveTextContent('刷新失败，显示最近有效数据')
  })

  it('keeps the 前往系统与管理 shortcut reachable on a first-load failure of Runner 与 Team', async () => {
    vi.useFakeTimers()
    const fetchMock = vi.fn(async () => jsonResponse('not-a-status-document'))
    vi.stubGlobal('fetch', fetchMock)
    const onEntryRequest = vi.fn()
    render(
      <OpsRuntime
        {...props}
        page={{ id: 'runner-team', label: 'Runner 与 Team' }}
        onEntryRequest={onEntryRequest}
      />,
    )
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(screen.getByRole('alert')).toHaveTextContent('未获得有效运行态数据')
    const shortcut = screen.getByTestId('runner-config-shortcut')
    expect(shortcut).toHaveTextContent('前往系统与管理 →')
    fireEvent.click(shortcut)
    expect(onEntryRequest).toHaveBeenCalledWith('system', 'runner-config')
  })

  it('shows a redacted network error when the request rejects', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new TypeError('connect ECONNREFUSED /private/socket cv_secret_token')
      }),
    )
    render(<OpsRuntime {...props} />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('运行态读取失败：网络异常，请检查网络连接后重试')
    expect(alert).not.toHaveTextContent('ECONNREFUSED')
    expect(alert).not.toHaveTextContent('cv_secret_token')
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument()
  })

  it('shows a redacted auth error and never reads the error body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response('not-json CV_SERVER_TOKEN=tok_9f8e', {
            status: 401,
            headers: { 'Content-Type': 'text/plain' },
          }),
      ),
    )
    render(<OpsRuntime {...props} />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('登录状态已失效，请重新认证后再试')
    expect(alert).not.toHaveTextContent('tok_9f8e')
    expect(alert).not.toHaveTextContent('CV_SERVER_TOKEN')
  })

  it('keeps the known queue entry and runner when the refreshed wait details are malformed', async () => {
    let call = 0
    const fetchMock = vi.fn(async () => {
      call++
      if (call === 1) return jsonResponse(makeStatus())
      const bad = clone(makeStatus()) as unknown as {
        projects: { queue: { wait: Record<string, unknown> }[] }[]
      }
      bad.projects[0].queue[0].wait = {
        kind: 'toString',
        fault: false,
        count: 1,
        next: '2026-12-22T09:50:03Z',
      }
      return jsonResponse(bad)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} />)
    expect(await screen.findByText('runner-a')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('GET /api/status')
    expect(alert).toHaveTextContent('foo · #12')
    expect(alert).toHaveTextContent('等待详情')
    expect(screen.getByText('runner-a')).toBeInTheDocument()
    expect(screen.getAllByTestId('runtime-queue-row')).toHaveLength(2)
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument()
  })

  it('keeps a runner and its teams visible when one machine counter is malformed', async () => {
    const data = makeStatus()
    data.runners[0].capacity = -1
    await renderLoaded(data)
    const alert = screen.getByRole('alert')
    expect(alert).toHaveTextContent('runner-a')
    expect(alert).toHaveTextContent('容量')
    const [runner] = screen.getAllByTestId('runtime-runner')
    expect(runner).toHaveTextContent('活跃 / 容量：1 / 未上报')
    expect(runner).toHaveTextContent('foo · #12')
    expect(runner).not.toHaveTextContent('剩余容量：')
    expect(screen.getByTestId('runtime-summary')).toHaveTextContent('在线槽位统计不完整')
    expect(screen.getByTestId('runtime-summary')).not.toHaveTextContent('运行中 1 / 0')
  })

  it('distinguishes missing runtime sections from confirmed empty Go slices', async () => {
    await renderLoaded({ teams: null, projects: null, channels: { feishu: { state: 'connected' } } })
    expect(screen.getByRole('alert')).toHaveTextContent('Runner 列表未返回')
    expect(screen.getByTestId('runtime-summary')).toHaveTextContent('Runner 状态不可用')
    expect(screen.getByTestId('runtime-summary')).not.toHaveTextContent('0 台')
    expect(screen.getByText('长连接已连接')).toBeInTheDocument()
  })

  it('keeps confirmed project facts without guessing a missing implementation rule or queue position', async () => {
    const data = makeStatus()
    delete data.projects[0].require_spec
    data.projects[0].queue[0].stage = 'invalid'
    await renderLoaded(data)

    const project = within(screen.getByRole('article', { name: 'foo' }))
    expect(project.getByText('未确认')).toBeVisible()
    expect(project.getByTitle('目标分支：main')).toBeVisible()
    expect(screen.getByRole('alert')).toHaveTextContent('foo · #12')
    expect(normalizeStatus(data)?.projects[0]).toMatchObject({
      queue_partial: true, queue: [expect.objectContaining({ issue: '13', position: 2 })],
    })
  })

  it('keeps the ops shell project alert visible when the runtime view fails', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/projects')) return jsonResponse({}, 503)
      if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
      if (path.startsWith('/api/status')) return jsonResponse({}, 503)
      if (path.startsWith('/api/posts')) return jsonResponse({ posts: [] })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsArea onOpenIssue={() => {}} />)

    // The default overview subview's own /api/items read succeeds (empty)
    // while the shell's project-list read fails, so only the shell alert is
    // visible before switching tabs.
    expect(await screen.findByText('暂无开放工单')).toBeInTheDocument()
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    expect(screen.getByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(fetchMock.mock.calls.some(([p]) => String(p).startsWith('/api/items'))).toBe(true)

    fireEvent.click(screen.getByRole('tab', { name: '系统总览' }))
    const runtimeAlert = await screen.findByTestId('runtime-error')
    expect(runtimeAlert).toHaveTextContent('运行态读取失败')
    await waitFor(() => expect(screen.getAllByRole('alert')).toHaveLength(2))
    for (const alert of screen.getAllByRole('alert')) {
      expect(alert).toHaveTextContent('服务暂时不可用，请稍后重试')
    }
    expect(runtimeAlert).toHaveTextContent('服务暂时不可用，请稍后重试')

    // The failure stays inside the runtime subview; navigation still works
    // and the shell's project-list alert remains visible. The posts read is
    // stubbed to succeed (empty) so it cannot add its own alert.
    fireEvent.click(screen.getByRole('tab', { name: 'Agent 留言板' }))
    expect(screen.getByLabelText('Agent 留言板')).toBeInTheDocument()
    expect(screen.queryByTestId('runtime-error')).not.toBeInTheDocument()
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
    expect(screen.getAllByRole('alert')).toHaveLength(1)
    expect(screen.getByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
  })
})

describe('Runtime snapshot and safety', () => {
  it('renders optional team title, paused/limitless snapshots and empty member state', async () => {
    const s = makeStatus()
    s.teams = [
      {
        project: 'foo',
        issue: '12',
        title: 42 as unknown as string,
        ttl_seconds: 60,
        waiting: false,
        started: true,
        snapshot: {
          used_seconds: 30,
          limit_seconds: 0,
          paused: true,
          watchdog_seconds: 60,
          rotate_bytes: 0,
          members: [],
        },
      },
    ]
    await renderLoaded(s)
    const team = screen.getByTestId('runtime-team')
    expect(team).toHaveTextContent('foo · #12')
    expect(team).not.toHaveTextContent('42')
    expect(team).toHaveTextContent('时长已暂停')
    expect(team).toHaveTextContent('已运行 / 时长上限：30 秒 / 无上限')
    expect(team).toHaveTextContent('运行状态中没有成员记录。')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('rejects only the malformed snapshot card while other cards and runners keep rendering', async () => {
    for (const mutate of [
      (tm: Record<string, unknown>) => {
        tm.snapshot = 'snap'
      },
      (tm: Record<string, unknown>) => {
        tm.snapshot = {
          used_seconds: -1,
          limit_seconds: 600,
          paused: false,
          watchdog_seconds: 90,
          rotate_bytes: 0,
          members: [],
        }
      },
      (tm: Record<string, unknown>) => {
        tm.snapshot = {
          used_seconds: 1,
          limit_seconds: 2,
          paused: false,
          watchdog_seconds: 0,
          rotate_bytes: 0,
          members: [{ id: 'x' }],
        }
      },
    ]) {
      const s = clone(makeStatus()) as unknown as {
        teams: Record<string, unknown>[]
      }
      mutate(s.teams[0])
      cleanup()
      await renderLoaded(s)
      const teams = screen.getAllByTestId('runtime-team')
      expect(teams[0]).toHaveTextContent(/运行状态内容异常|诊断设置缺失或格式异常|成员 x 的运行记录格式异常/)
      expect(teams[0]).not.toHaveTextContent('本轮耗时')
      expect(teams[0]).not.toHaveTextContent('-1')
      expect(teams[1]).toHaveTextContent('当前运行尚未上报运行状态')
      expect(screen.getByText('runner-a')).toBeInTheDocument()
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    }
  })

  it('keeps healthy member observations in a snapshot with one malformed member', async () => {
    const data = makeStatus()
    data.teams[0].snapshot!.members[0].elapsed_seconds = -1
    await renderLoaded(data)

    const team = screen.getAllByTestId('runtime-team')[0]
    expect(team).toHaveTextContent('worker-a')
    expect(team).toHaveTextContent('已运行 / 时长上限：1 分钟 / 10 分钟')
    expect(team).toHaveTextContent('成员 lead 的运行记录格式异常')
    expect(team).not.toHaveTextContent('-1 秒')
  })

  it('treats a null snapshot as not yet reported', async () => {
    const s = clone(makeStatus()) as unknown as { teams: { snapshot?: unknown }[] }
    s.teams[0].snapshot = null
    await renderLoaded(s)
    const teams = screen.getAllByTestId('runtime-team')
    expect(teams[0]).toHaveTextContent('当前运行尚未上报运行状态')
  })

  it('renders untrusted fields as plain text and never creates markup', async () => {
    const s = makeStatus()
    s.teams = []
    // Only the fixed UI icons may render as SVG, with exactly the same markup.
    const icons = (root: HTMLElement) => Array.from(root.querySelectorAll('svg'), (icon) => icon.outerHTML)
    const clean = await renderLoaded(s)
    const expectedIcons = icons(clean.container)
    clean.unmount()
    s.runners[0].id = '<img src=x onerror=window.__pwned=1>'
    s.projects[0].name = '<script>window.__pwned=1</script>'
    s.projects[0].queue[0].note = '"><svg onload=window.__pwned=1>'
    const { container } = await renderLoaded(s)
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('script')).toBeNull()
    expect(icons(container)).toEqual(expectedIcons)
    expect(container.querySelector('svg[onload], [onerror], [data-testid="runtime-queue-row"] svg')).toBeNull()
    expect(screen.getByText('<img src=x onerror=window.__pwned=1>')).toBeInTheDocument()
    expect(
      screen.getByText('<script>window.__pwned=1</script>'),
    ).toBeInTheDocument()
    expect(within(screen.getByLabelText('项目与合并队列')).getByText(/<svg onload=/)).toBeInTheDocument()
    expect((window as unknown as { __pwned?: unknown }).__pwned).toBeUndefined()
  })
})

describe('runtime status validation', () => {
  const badCases: [string, (d: Record<string, unknown>) => void][] = [
    ['non-object', () => {}],
    [
      'negative capacity',
      (d) => {
        ;(d.runners as Record<string, unknown>[])[0].capacity = -1
      },
    ],
    [
      'fractional capacity',
      (d) => {
        ;(d.runners as Record<string, unknown>[])[0].capacity = 1.5
      },
    ],
    [
      'invalid date',
      (d) => {
        ;(d.runners as Record<string, unknown>[])[0].last_seen = 'not-a-date'
      },
    ],
    [
      'invalid channel date',
      (d) => {
        ;((d.channels as Record<string, Record<string, unknown>>).feishu).at = 'nope'
      },
    ],
    [
      'toString wait kind',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'toString',
          fault: false,
          count: 1,
          next: '2026-12-22T09:50:03Z',
        }
      },
    ],
    [
      'wait null',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait =
          null
      },
    ],
    [
      'wait count zero',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 0,
          next: '2026-12-22T09:50:03Z',
        }
      },
    ],
    [
      'wait count fractional',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 1.5,
          next: '2026-12-22T09:50:03Z',
        }
      },
    ],
    [
      'wait next without timezone',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 1,
          next: '2026-12-22T09:50:03',
        }
      },
    ],
    [
      'wait next invalid calendar',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 1,
          next: '2026-02-30T09:50:03Z',
        }
      },
    ],
    [
      'wait next invalid offset',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 1,
          next: '2026-12-22T09:50:03+25:00',
        }
      },
    ],
    [
      'wait reason null',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: false,
          count: 1,
          next: '2026-12-22T09:50:03Z',
          reason: null,
        }
      },
    ],
    [
      'resolve wait name',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'resolve',
          fault: false,
          count: 1,
          next: '2026-12-22T09:50:03Z',
        }
      },
    ],
    [
      'wait fault non-boolean',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].wait = {
          kind: 'checks',
          fault: 'false',
          count: 1,
          next: '2026-12-22T09:50:03Z',
        }
      },
    ],
    [
      'unknown stage',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].stage =
          'deploy'
      },
    ],
    [
      'toString stage',
      (d) => {
        ;((d.projects as Record<string, unknown>[])[0].queue as Record<string, unknown>[])[0].stage =
          'toString'
      },
    ],
    [
      'unknown channel state',
      (d) => {
        ;((d.channels as Record<string, Record<string, unknown>>).intake).state = 'offline'
      },
    ],
    [
      'toString channel state',
      (d) => {
        ;((d.channels as Record<string, Record<string, unknown>>).intake).state = 'toString'
      },
    ],
    [
      'nested team type',
      (d) => {
        ;(d.teams as Record<string, unknown>[])[0].ttl_seconds = '60'
      },
    ],
  ]

  it('rejects non-objects and identifies the affected part of partial responses', () => {
    for (const [name, mutate] of badCases) {
      if (name === 'non-object') {
        expect(normalizeStatus('status')).toBeNull()
        expect(normalizeStatus(null)).toBeNull()
        expect(normalizeStatus([])).toBeNull()
        continue
      }
      const d = clone(makeStatus()) as unknown as Record<string, unknown>
      mutate(d)
      const normalized = normalizeStatus(d)
      expect(Object.values(normalized?.problems ?? {}).flat(), name).not.toHaveLength(0)
      expect(normalized?.runners.some(runner => runner.id === 'runner-b'), name).toBe(true)
      expect(normalized?.channels.feishu?.state ?? normalized?.channels.intake?.state, name).toBeTruthy()
    }
  })

  it('accepts legal wait boundaries and optional title/snapshot shapes', () => {
    const s = clone(makeStatus()) as unknown as {
      projects: { queue: { wait?: Record<string, unknown> }[] }[]
      teams: { title?: unknown; snapshot?: unknown }[]
    }
    s.projects[0].queue[1].wait = {
      kind: 'checks',
      fault: false,
      count: 1,
      next: '2026-12-22T09:50:03.123456789Z',
    }
    s.teams[0].title = 42
    s.teams[0].snapshot = 'bad-snapshot-is-a-card-level-issue'
    const normalized = normalizeStatus(s)
    expect(normalized).not.toBeNull()
    expect(isValidTeamSnapshot('bad-snapshot-is-a-card-level-issue')).toBe(false)
  })
})

it('isolates a project queue and refreshes it without showing system resources', async () => {
  const data = makeStatus()
  data.projects.push({ ...data.projects[0], name: 'bar', base: 'private-branch' })
  const fetchMock = stubStatus(data)
  render(<OpsRuntime {...props} project="foo" lockedProject />)
  expect(await screen.findByText('main')).toBeVisible()
  expect(screen.queryByText('项目与合并队列')).toBeNull()
  expect(screen.getAllByTestId('runtime-queue-row')).toHaveLength(2)
  const rules = screen.getByText('合并规则')
  expect(screen.getByTestId('project-rules-mode')).not.toBeVisible()
  fireEvent.click(rules)
  expect(screen.getByText('foo')).toBeVisible()
  expect(screen.getByText('自动交付：当前无需人工审批')).toBeVisible()
  expect(screen.getByTestId('project-rules-branches')).toHaveTextContent('未设置')
  expect(screen.getByTestId('project-rules-paths')).toHaveTextContent('未设置')
  expect(screen.queryByText('private-branch')).toBeNull()
  expect(screen.queryByText(/runner-a/)).toBeNull()
  data.projects[0].queue = []
  fireEvent.click(screen.getByRole('button', { name: '刷新合并队列' }))
  expect(await screen.findByRole('heading', { name: '暂无待合并工单' })).toBeVisible()
  expect(screen.queryByTestId('runtime-queue-row')).toBeNull()
  expect(screen.getByText('自动交付：当前无需人工审批')).toBeVisible()
  expect(fetchMock).toHaveBeenCalledTimes(2)
})

it.each(['missing', 'error'])('does not present an unavailable project queue as empty (%s)', async (state) => {
  const data = makeStatus()
  if (state === 'missing') data.projects = []
  else data.projects[0].queue_error = true
  stubStatus(data)
  render(<OpsRuntime {...props} project="foo" lockedProject />)
  expect(await screen.findByRole('alert')).toHaveTextContent('合并队列暂不可用')
  expect(screen.queryByText('暂无待合并工单')).toBeNull()
  expect(screen.queryByTestId('runtime-queue-row')).toBeNull()
})

describe('project merge queue (#846)', () => {
  it('keeps server order, stages, retry facts and opens the same-project issue from each source', async () => {
    const data = makeStatus()
    data.projects.push({
      ...data.projects[0],
      name: 'bar',
      base: 'bar-branch',
      queue: [{ issue: '12', stage: 'publish', drifts: 0, note: '另一个项目的队列' }],
    })
    const ciNext = '2026-12-22T09:00:00Z'
    const retryNext = '2026-12-22T09:05:00Z'
    data.projects[0].queue = [
      { issue: '9', stage: 'wait', drifts: 0, note: '目标分支推进，等待按序重验' },
      { issue: '3', stage: 'verify', drifts: 2, note: '队列重验进行中' },
      {
        issue: '7',
        stage: 'checks',
        drifts: 1,
        note: '等待托管 CI 结果',
        wait: {
          kind: 'checks',
          fault: false,
          count: 4,
          next: ciNext,
          reason: '必需检查尚未完成',
        },
      },
      {
        issue: '1',
        stage: 'publish',
        drifts: 0,
        note: '等待外部故障自动重试',
        wait: { kind: 'merge', fault: true, count: 2, next: retryNext, reason: 'HTTP 429' },
      },
    ]
    const onOpenIssue = vi.fn()
    stubStatus(data)
    render(
      <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={onOpenIssue} />,
    )
    const rows = await screen.findAllByTestId('runtime-queue-row')
    expect(rows.map((row) => row.getAttribute('data-issue'))).toEqual(['9', '3', '7', '1'])
    expect(rows[0]).toHaveTextContent('第 1 位')
    expect(rows[0]).toHaveTextContent('排队等待')
    expect(rows[0]).toHaveTextContent('说明：目标分支推进，等待按序重验')
    expect(rows[1]).toHaveTextContent('第 2 位')
    expect(rows[1]).toHaveTextContent('连续失败 2 次')
    expect(rows[1]).toHaveTextContent('说明：队列重验进行中')
    expect(rows[2]).toHaveTextContent('检查中')
    expect(rows[2]).not.toHaveTextContent('发布中')
    expect(rows[2]).toHaveTextContent('等待 CI 完成：已查询 4 次')
    expect(rows[2]).toHaveTextContent(`下次查询：${new Date(ciNext).toLocaleString()}`)
    expect(rows[2]).toHaveTextContent('原因：必需检查尚未完成')
    expect(rows[2]).not.toHaveTextContent('重试')
    expect(rows[3]).toHaveTextContent('发布中')
    expect(rows[3]).toHaveTextContent('外部故障自动重试（步骤：合入）')
    expect(rows[3]).toHaveTextContent('第 2 次重试')
    expect(rows[3]).toHaveTextContent(`下次重试：${new Date(retryNext).toLocaleString()}`)
    expect(rows[3]).toHaveTextContent('原因：HTTP 429')
    expect(rows[3]).not.toHaveTextContent('下次查询')
    expect(screen.queryByText('另一个项目的队列')).toBeNull()
    expect(screen.queryByRole('button', { name: '打开工单 bar #12' })).toBeNull()

    expect(screen.getByTestId('runtime-queue-note')).toHaveTextContent('不等于已合入')
    expect(screen.getByTestId('runtime-queue-note')).toHaveTextContent(
      '进入工单后点“协作记录”核对交付',
    )
    fireEvent.click(screen.getByRole('button', { name: '打开工单 foo #3' }))
    expect(onOpenIssue).toHaveBeenCalledTimes(1)
    expect(onOpenIssue).toHaveBeenCalledWith('foo', '3')
  })

  it('clarifies both normal and fault-backoff checks waits only query hosted check results', async () => {
    const data = makeStatus()
    const normalNext = '2026-12-22T09:00:00Z'
    const faultNext = '2026-12-22T09:05:00Z'
    data.projects[0].queue = [
      {
        issue: '7',
        stage: 'publish',
        drifts: 0,
        note: '等待托管 CI 结果',
        wait: {
          kind: 'checks',
          fault: false,
          count: 4,
          next: normalNext,
          reason: '必需检查尚未完成',
        },
      },
      {
        issue: '8',
        stage: 'publish',
        drifts: 0,
        note: '等待外部故障自动重试',
        wait: {
          kind: 'checks',
          fault: true,
          count: 2,
          next: faultNext,
          reason: '查询托管检查结果超时',
        },
      },
    ]
    stubStatus(data)
    render(
      <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={() => {}} />,
    )
    const rows = await screen.findAllByTestId('runtime-queue-row')
    const normalWait = within(rows[0]).getByTestId('runtime-queue-wait')
    expect(normalWait).toHaveTextContent('等待 CI 完成：已查询 4 次')
    expect(normalWait).toHaveTextContent('仅查询托管 CI 检查结果，不会重新执行检查')
    expect(normalWait).toHaveTextContent(`下次查询：${new Date(normalNext).toLocaleString()}`)
    expect(normalWait).toHaveTextContent('原因：必需检查尚未完成')
    expect(normalWait).toHaveClass('text-inkMuted')
    expect(normalWait).not.toHaveTextContent('重试')

    const faultWait = within(rows[1]).getByTestId('runtime-queue-wait')
    expect(faultWait).toHaveTextContent('外部故障退避')
    expect(faultWait).toHaveTextContent('仅查询托管 CI 检查结果，不会重新执行检查')
    expect(faultWait).toHaveTextContent('第 2 次重试')
    expect(faultWait).toHaveTextContent(`下次重试：${new Date(faultNext).toLocaleString()}`)
    expect(faultWait).toHaveTextContent('原因：查询托管检查结果超时')
    expect(faultWait).not.toHaveTextContent('外部故障自动重试（步骤：托管 CI 检查）')
    expect(faultWait).toHaveClass('text-danger')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('opens each system-overview row in its own project and keeps healthy queues beside failed ones', async () => {
    const data = makeStatus()
    data.projects = [
      {
        ...data.projects[0],
        name: 'alpha',
        queue: [{ issue: '42', stage: 'verify', drifts: 0, note: '队列重验进行中' }],
      },
      {
        ...data.projects[0],
        name: 'beta',
        queue: [{ issue: '42', stage: 'checks', drifts: 0, note: '等待托管 CI 结果' }],
      },
      {
        ...data.projects[0],
        name: 'broken',
        queue: [],
        queue_error: true,
      },
    ]
    const onOpenIssue = vi.fn()
    stubStatus(data)
    render(<OpsRuntime {...props} onOpenIssue={onOpenIssue} />)
    await screen.findByTestId('runtime-data')
    const alpha = within(screen.getByRole('article', { name: 'alpha' }))
    const beta = within(screen.getByRole('article', { name: 'beta' }))
    const broken = within(screen.getByRole('article', { name: 'broken' }))
    expect(broken.getByText('合并队列暂不可用')).toBeVisible()
    expect(broken.queryByTestId('runtime-queue-row')).toBeNull()
    expect(beta.getAllByTestId('runtime-queue-row')).toHaveLength(1)
    fireEvent.click(alpha.getByRole('button', { name: '打开工单 alpha #42' }))
    fireEvent.click(beta.getByRole('button', { name: '打开工单 beta #42' }))
    expect(onOpenIssue.mock.calls).toEqual([
      ['alpha', '42'],
      ['beta', '42'],
    ])
  })

  it('keeps legacy queue entries readable when optional note and wait fields are missing', async () => {
    const data = makeStatus()
    data.projects[0].queue = [
      { issue: '50', stage: 'wait', drifts: 0 },
      { issue: '51', stage: 'verify', drifts: 3, note: '队列重验进行中' },
    ]
    const onOpenIssue = vi.fn()
    stubStatus(data)
    render(
      <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={onOpenIssue} />,
    )
    const rows = await screen.findAllByTestId('runtime-queue-row')
    expect(rows[0]).toHaveTextContent('第 1 位')
    expect(rows[0]).toHaveTextContent('#50')
    expect(rows[0]).toHaveTextContent('排队等待')
    expect(rows[0]).not.toHaveTextContent('说明：')
    expect(rows[0]).not.toHaveTextContent('下次查询')
    expect(rows[0]).not.toHaveTextContent('下次重试')
    expect(rows[1]).toHaveTextContent('说明：队列重验进行中')
    expect(rows[1]).toHaveTextContent('连续失败 3 次')
    fireEvent.click(within(rows[0]).getByRole('button', { name: '打开工单 foo #50' }))
    expect(onOpenIssue).toHaveBeenCalledWith('foo', '50')
  })

  it.each(['request-error', 'malformed'] as const)(
    'names the project and merge-queue read scope on first stale-status failure (%s)',
    async (mode) => {
      const data = makeStatus()
      let call = 0
      const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/status')
        expect(init?.cache).toBe('no-store')
        call++
        if (call === 1) {
          if (mode === 'request-error') {
            return new Response(
              JSON.stringify({ error: 'CV_ADMIN_PASSWORD=hunter2 raw internal detail' }),
              { status: 503, headers: { 'Content-Type': 'application/json' } },
            )
          }
          return jsonResponse('not-a-status-document')
        }
        return jsonResponse(data)
      })
      vi.stubGlobal('fetch', fetchMock)
      render(
        <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={() => {}} />,
      )
      const alert = await screen.findByRole('alert')
      expect(alert).toHaveTextContent(
        mode === 'request-error'
          ? '运行态读取失败：服务暂时不可用，请稍后重试'
          : '运行态数据异常，未获得有效运行态数据',
      )
      expect(alert).not.toHaveTextContent('hunter2')
      const scope = within(alert).getByTestId('runtime-queue-error-scope')
      expect(scope).toHaveTextContent('项目 foo')
      expect(scope).toHaveTextContent('合并队列读取范围')
      expect(scope).toHaveTextContent('GET /api/status 项目列表')
      expect(screen.queryByTestId('runtime-queue-row')).toBeNull()
      expect(screen.queryByText('暂无待合并工单')).toBeNull()
      expect(screen.getByText('未显示运行态数据，可点击重试。')).toBeVisible()

      fireEvent.click(within(alert).getByRole('button', { name: '重试' }))
      expect(await screen.findByRole('button', { name: '打开工单 foo #12' })).toBeVisible()
      expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    },
  )

  it('reports a failed project-queue refresh while keeping the last valid queue, then recovers on retry', async () => {
    const data = makeStatus()
    let call = 0
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/status')
      expect(init?.cache).toBe('no-store')
      call++
      if (call === 2) {
        return new Response(
          JSON.stringify({ error: 'CV_ADMIN_PASSWORD=hunter2 raw internal detail' }),
          { status: 503, headers: { 'Content-Type': 'application/json' } },
        )
      }
      return jsonResponse(data)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(
      <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={() => {}} />,
    )
    expect(await screen.findByRole('button', { name: '打开工单 foo #12' })).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: '刷新合并队列' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('运行态读取失败：服务暂时不可用，请稍后重试')
    expect(alert).not.toHaveTextContent('hunter2')
    // Issue #1084: the failed refresh keeps the last valid queue rows
    // visible (no flash-to-empty) and the alert stays actionable.
    expect(screen.getAllByTestId('runtime-queue-row').length).toBeGreaterThan(0)
    expect(screen.getByRole('button', { name: '打开工单 foo #12' })).toBeVisible()

    fireEvent.click(screen.getByRole('button', { name: '重试' }))
    expect(await screen.findByRole('button', { name: '打开工单 foo #12' })).toBeVisible()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('keeps long notes, reasons and narrow-screen summaries readable and copy cannot imply merged', async () => {
    const data = makeStatus()
    const longNote = '长说明'.repeat(120)
    const longReason = '远端读取失败'.repeat(120)
    data.projects[0].queue = [
      {
        issue: '88',
        stage: 'publish',
        drifts: 0,
        note: longNote,
        wait: {
          kind: 'remote',
          fault: false,
          count: 5,
          next: '2026-12-22T09:00:00Z',
          reason: longReason,
        },
      },
    ]
    stubStatus(data)
    const { unmount } = render(
      <OpsRuntime {...props} project="foo" lockedProject onOpenIssue={() => {}} />,
    )
    const row = await screen.findByTestId('runtime-queue-row')
    expect(row).toHaveClass('min-w-0')
    expect(row.firstElementChild).toHaveClass('flex-wrap')
    expect(within(row).getByText(`说明：${longNote}`)).toHaveClass('break-words')
    expect(within(row).getByTestId('runtime-queue-wait')).toHaveClass('break-words')
    expect(row).toHaveTextContent(`原因：${longReason}`)
    expect(screen.getByText('合并规则').closest('summary')).toHaveClass('flex-wrap')

    unmount()
    const empty = makeStatus()
    empty.projects[0].queue = []
    stubStatus(empty)
    render(<OpsRuntime {...props} project="foo" lockedProject onOpenIssue={() => {}} />)
    expect(await screen.findByRole('heading', { name: '暂无待合并工单' })).toBeVisible()
    expect(screen.getByTestId('runtime-queue-note')).toHaveTextContent('队列中没有记录不等于已合入')
    expect(screen.getByTestId('runtime-queue-note')).toHaveTextContent('协作记录')
  })
})

describe('Runner 与 Team project task overview (#982)', () => {
  const runnerTeamPage = { id: 'runner-team', label: 'Runner 与 Team' } as const

  // The overview cross-checks rows against the configured project set, so
  // the fixture configures exactly the projects it reports.
  function optInStatus(): StatusResponse {
    const s = makeStatus()
    s.projects = ['甲', '乙', '丙'].map((name) => ({
      name,
      kind: 'local',
      base: 'main',
      manual: false,
      require_spec: false,
      approval: { mode: 'auto', protected_branches: [], protected_paths: [] },
      queue: [],
    }))
    return s
  }

  it('opts into project_tasks, renders per-project counts above the runner details and updates on refresh', async () => {
    vi.useFakeTimers()
    const paths: string[] = []
    let call = 0
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.startsWith('/api/status')) {
        expect(init?.cache).toBe('no-store')
        paths.push(path)
        call++
        const s = optInStatus() as StatusResponse & { project_tasks?: unknown }
        if (call === 1) {
          s.project_tasks = [
            { project: '甲', running: 1, available: 0, waiting_dependencies: 4 },
            { project: '乙', running: 2, available: 5, waiting_dependencies: 0 },
            { project: '丙', running: 1, available: 0, waiting_dependencies: 2 },
          ]
        } else {
          s.project_tasks = [
            { project: '甲', running: 0, available: 1, waiting_dependencies: 3 },
            { project: '乙', running: 2, available: 5, waiting_dependencies: 0 },
            { project: '丙', running: 1, available: 0, waiting_dependencies: 2 },
          ]
        }
        return jsonResponse(s)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} page={runnerTeamPage} />)

    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(paths).toEqual(['/api/status?project_tasks=1'])
    const overview = screen.getByRole('region', { name: '项目任务概况' })
    expect(overview).toBeInTheDocument()
    const cells = (row: HTMLElement) => Array.from(row.children, (cell) => cell.textContent)
    expect(within(overview).getAllByRole('columnheader').map((cell) => cell.textContent))
      .toEqual(['项目', '执行中', '待领取', '等待依赖'])
    expect(within(overview).getAllByTestId('project-task-row').map(cells))
      .toEqual([['甲', '1', '0', '4'], ['乙', '2', '5', '0'], ['丙', '1', '0', '2']])
    expect(cells(within(overview).getByTestId('project-task-total'))).toEqual(['合计', '4', '5', '6'])
    // Still above the existing runner / team details.
    expect(screen.getAllByTestId('runtime-runner').length).toBeGreaterThan(0)

    // The first issue closes and unlocks the next one on the existing poll.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
    })
    expect(paths).toEqual(['/api/status?project_tasks=1', '/api/status?project_tasks=1'])
    expect(within(overview).getAllByTestId('project-task-row').map(cells))
      .toEqual([['甲', '0', '1', '3'], ['乙', '2', '5', '0'], ['丙', '1', '0', '2']])
    expect(cells(within(overview).getByTestId('project-task-total'))).toEqual(['合计', '3', '6', '5'])
  })

  it('explains missing, malformed and failed dependency counts and restores them on refresh', async () => {
    let recovered = false
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse({
      ...optInStatus(),
      project_tasks: [
        { project: '甲', running: 1, available: 0, ...(recovered ? { waiting_dependencies: 4 } : {}) },
        { project: '乙', running: 2, available: 5, waiting_dependencies: recovered ? 0 : -1 },
        {
          project: '丙', running: 1, available: 2,
          ...(recovered ? { waiting_dependencies: 1 } : { waiting_dependencies_error: '等待依赖统计读取失败' }),
        },
      ],
    })))
    render(<OpsRuntime {...props} page={runnerTeamPage} />)

    const table = await screen.findByTestId('project-tasks')
    const cells = (row: HTMLElement) => Array.from(row.children, (cell) => cell.textContent)
    const rows = () => within(table).getAllByTestId('project-task-row').map(cells)
    const totals = () => cells(within(table).getByTestId('project-task-total'))
    expect(rows()).toEqual([
      ['甲', '1', '0', '—甲：缺少等待依赖工单数。'],
      ['乙', '2', '5', '—乙：等待依赖工单数格式异常。'],
      ['丙', '1', '2', '—丙：等待依赖统计读取失败'],
    ])
    expect(totals()).toEqual(['合计', '4', '7', '—'])

    recovered = true
    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    await waitFor(() => expect(rows()).toEqual([
      ['甲', '1', '0', '4'], ['乙', '2', '5', '0'], ['丙', '1', '2', '1'],
    ]))
    expect(totals()).toEqual(['合计', '4', '7', '5'])
  })

  it('surfaces per-project availability diagnostics in the cell and the shared warning banner, then recovers', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/status')) {
        const s = optInStatus() as StatusResponse & { project_tasks?: unknown }
        s.project_tasks = [
          { project: '甲', running: 4, available: 12 },
          { project: '乙', running: 2, available_error: '可用工单读取失败' },
          { project: '丙', running: 1, available: 'n/a' as unknown as number },
        ]
        return jsonResponse(s)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsRuntime {...props} page={runnerTeamPage} />)

    const overview = await screen.findByRole('region', { name: '项目任务概况' })
    expect(within(overview).getAllByTestId('project-task-row')[1]).toHaveTextContent('可用工单读取失败')
    expect(within(overview).getAllByTestId('project-task-available-unknown')).toHaveLength(2)
    expect(within(overview).getByTestId('project-task-total-available')).toHaveTextContent('—')
    expect(within(overview).getByTestId('project-task-total-running')).toHaveTextContent('7')
    // The affected projects are named by the existing runner-team warning banner.
    const warnings = screen.getByRole('alert')
    expect(warnings).toHaveTextContent('排队待领取工单数格式异常')
    expect(warnings).toHaveTextContent('丙')

    // Recovery: the next read shows the current value again.
    fetchMock.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/status')) {
        const s = optInStatus() as StatusResponse & { project_tasks?: unknown }
        s.project_tasks = [
          { project: '甲', running: 4, available: 12 },
          { project: '乙', running: 2, available: 5 },
          { project: '丙', running: 1, available: 0 },
        ]
        return jsonResponse(s)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    fireEvent.click(screen.getByRole('button', { name: '手动刷新运行态' }))
    await waitFor(() => {
      expect(within(screen.getByRole('region', { name: '项目任务概况' })).getByTestId('project-task-total-available')).toHaveTextContent('17')
    })
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('requests the opt-in overview immediately when switching to Runner 与 Team with a plain snapshot', async () => {
    const plainStatus = makeStatus()
    const optIn = optInStatus() as StatusResponse & { project_tasks?: unknown }
    optIn.project_tasks = [
      { project: '甲', running: 4, available: 12 },
      { project: '乙', running: 2, available: 5 },
      { project: '丙', running: 1, available: 0 },
    ]
    const paths: string[] = []
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(init?.cache).toBe('no-store')
      paths.push(path)
      return path === '/api/status' ? jsonResponse(plainStatus) : jsonResponse(optIn)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { rerender } = render(<OpsRuntime {...props} />)
    await screen.findByTestId('runtime-data')
    // Other pages keep the plain endpoint; the shared snapshot has no
    // project_tasks yet, so the overview section reads as unknown.
    expect(paths).toEqual(['/api/status'])
    expect(screen.getByTestId('project-tasks-missing')).toHaveTextContent('数据未返回')

    // Tab navigation reuses the shared snapshot and issues the opt-in read
    // at once instead of waiting for the next 10s poll.
    rerender(<OpsRuntime {...props} page={runnerTeamPage} />)
    const overview = await screen.findByRole('region', { name: '项目任务概况' })
    expect(paths).toEqual(['/api/status', '/api/status?project_tasks=1'])
    expect(within(overview).getByTestId('project-task-total')).toHaveTextContent('17')
    // Shared runner details stay visible throughout the switch.
    expect(screen.getAllByTestId('runtime-runner').length).toBeGreaterThan(0)
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('does not issue the opt-in read while hidden and does so once on becoming visible', async () => {
    const plainStatus = makeStatus()
    const optIn = optInStatus() as StatusResponse & { project_tasks?: unknown }
    optIn.project_tasks = [
      { project: '甲', running: 4, available: 12 },
      { project: '乙', running: 2, available: 5 },
      { project: '丙', running: 1, available: 0 },
    ]
    const paths: string[] = []
    const fetchMock = vi.fn(async (path: string) => {
      paths.push(path)
      return path === '/api/status' ? jsonResponse(plainStatus) : jsonResponse(optIn)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { rerender } = render(<OpsRuntime {...props} />)
    await screen.findByTestId('runtime-data')
    expect(paths).toEqual(['/api/status'])

    // Navigating to Runner 与 Team while the document is hidden issues no
    // extra request; the shared snapshot stays visible.
    Object.defineProperty(document, 'hidden', { configurable: true, value: true })
    act(() => { document.dispatchEvent(new Event('visibilitychange')) })
    rerender(<OpsRuntime {...props} page={runnerTeamPage} />)
    expect(screen.getByTestId('project-tasks-missing')).toBeInTheDocument()
    expect(paths).toEqual(['/api/status'])

    // Becoming visible again issues exactly one opt-in read.
    Object.defineProperty(document, 'hidden', { configurable: true, value: false })
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    const overview = await screen.findByRole('region', { name: '项目任务概况' })
    expect(paths).toEqual(['/api/status', '/api/status?project_tasks=1'])
    expect(within(overview).getByTestId('project-task-total')).toHaveTextContent('17')
  })
})
