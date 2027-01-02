import { StrictMode } from 'react'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import App from '../../App'
import { jsonResponse } from '../../test/helpers'
import OpsArea from './OpsArea'
import type { CredentialSelectionView, UsageRuntimeExecutionView, UsageRuntimeReportView } from './usageRuntimeContract'

const livePath = '/api/usage/runtime'
const historyPath = '/api/usage/runtime?history=1'
const firstRead = '2026-12-01T08:00:00Z'
const nodeA = 'aaaaaaaaaaaaaaaa'
const nodeB = 'bbbbbbbbbbbbbbbb'
const credential = { state: 'identified', id: 'cred-1111111111111111', subject: 'api-key' }
const request = 'pi\x1fnative\x1freq:request-1'
const failedRequest = 'pi\x1fnative\x1freq:request-0'
const initial: CredentialSelectionView = {
  source: 'team', id: 'initial-42', launch: { session: 'team-42', member: 'worker-1', instance: 'team-instance', attempt: 1 },
  kind: 'initial', candidate_position: 0, credential, cli: 'pi', provider: 'first',
  model: 'shared-model', outcome: 'failed', project: 'demo', issue: '42', device: nodeA,
  record_channel: 'team', record_key: 'team-42', occurred_at: '2026-12-01T07:40:00Z', request_keys: [failedRequest],
}
const recovered: CredentialSelectionView = {
  ...initial, id: 'recovered-42', launch: { ...initial.launch, attempt: 2 },
  kind: 'failure-switch', candidate_position: 1, provider: 'second', model: 'rescue-model',
  previous_model: 'shared-model', previous_provider: 'first', switch_reason: '429',
  outcome: 'confirmed', requests: 1, reported: 1, request_keys: [request],
}
const executions: UsageRuntimeExecutionView[] = [
  { selection: recovered, attempts: [initial, recovered], plan_name: '恢复套餐', failure_class: 'rate_limited' },
  {
    selection: { ...recovered, id: 'cooled', issue: '43', kind: 'cooldown-skip', skipped: [{ position: 0, reason: '429 冷却' }], request_keys: [] },
    failure_class: 'cooldown_skipped',
  },
  {
    selection: { ...recovered, id: 'failed', issue: '44', occurred_at: '2026-12-01T07:55:00Z', outcome: 'failed', switch_reason: 'authorization failed', request_keys: [] },
    failure_class: 'auth_failed',
  },
  {
    selection: { ...initial, source: 'intake', id: 'private-call', project: 'demo', issue: '#48', device: undefined,
      record_channel: 'web', record_conversation: 'intake-conversation', record_key: 'call-key',
      launch: {}, outcome: 'unknown', request_keys: [request] },
  },
  {
    selection: { ...initial, id: 'old-team', issue: '46', outcome: 'confirmed', record_key: 'team-46',
      launch: { ...initial.launch, session: 'team-46' }, request_keys: [] },
  },
]

const member = {
  id: 'worker-1', role: 'worker', state: 'running', elapsed_seconds: 10, idle_seconds: 0,
  tool_active: false, context_bytes: 0, rotations: 0,
}
const live: UsageRuntimeReportView = {
  generated: firstRead, executions: [],
  sources: [
    { name: 'teams', state: 'ok', updated_at: '2026-12-01T07:59:59Z' },
    { name: 'defaults', state: 'stale', updated_at: '2026-12-01T07:54:00Z' },
    { name: 'executions', state: 'stale' },
  ],
  runners: [
    {
      id: nodeA, name: 'Alpha', online: true, last_seen: firstRead,
      defaults: [{
        scope: 'identity', role: 'worker', project: 'demo', identity: 'worker', reported_at: '2026-12-01T07:54:00Z',
        candidates: [
          { position: 0, credential, cli: 'pi', model: 'updated-model', provider: 'updated', plan_name: '主套餐' },
          { position: 1, credential, cli: 'codex', model: 'shared-model', provider: 'backup' },
        ],
      }],
    },
    {
      id: nodeB, name: 'Beta', online: false, last_seen: '2026-12-01T07:50:00Z',
      defaults: [{ scope: 'device', role: 'worker', candidates: [{ position: 0, credential, model: 'shared-model', provider: 'beta' }] }],
    },
  ],
  teams: [
    {
      project: 'demo', issue: '42', runner_id: nodeA, waiting: false, started: true,
      snapshot: { session: 'team-42', instance: 'team-instance', used_seconds: 10, limit_seconds: 100, paused: false, watchdog_seconds: 20, rotate_bytes: 0, members: [] },
      members: [{ ...member, model: 'shared-model', provider: 'first', default: 'updated-model', default_tier: 'identity' }],
    },
    {
      project: 'demo', issue: '45', runner_id: nodeB, waiting: false, started: false,
      members: [{ ...member, state: 'queued' }],
    },
    {
      project: 'demo', issue: '46', runner_id: nodeA, waiting: false, started: true,
      snapshot: { session: 'team-46', instance: 'team-instance', used_seconds: 10, limit_seconds: 100, paused: false, watchdog_seconds: 20, rotate_bytes: 0, members: [] },
      members: [{ ...member, model: 'shared-model', provider: 'first', default: 'updated-model', default_tier: 'identity' }],
    },
    {
      project: 'demo', issue: '47', runner_id: nodeA, waiting: false, started: true,
      members: [{ ...member, model: 'updated-model', provider: 'updated', default: 'updated-model', default_tier: 'identity' }],
    },
  ],
}
const history: UsageRuntimeReportView = {
  generated: '2026-12-01T08:01:00Z',
  sources: [{ name: 'teams', state: 'stale' }, { name: 'executions', state: 'ok', updated_at: firstRead }],
  runners: [], teams: [], executions,
}
const usageDetail = {
  project: 'demo', issue: '42', role: 'worker', agent: 'worker-1', device: nodeA,
  record_channel: 'team', record_key: 'team-42', record_kind: 'journal', record_digest: 'a'.repeat(64),
  credential_selection: recovered.id, credential_attribution: 'known', plan_name: '恢复套餐',
  fact: { cli: 'pi', native_session_id: 'native', request_id: 'request-1', input_tokens: 7, output_tokens: 3, cache_read_tokens: 2 },
}

let originalURL = '/'
afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  window.history.replaceState(null, '', originalURL)
})

function stub({ ordinary = false }: { ordinary?: boolean } = {}) {
  const failures = new Set<string>()
  const fetch = vi.fn(async (path: string, _init?: RequestInit) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'other'] })
    if (failures.has(path)) return jsonResponse({ error: 'private body' }, 503)
    if (path === livePath || path === historyPath) {
      if (ordinary) return jsonResponse({ error: 'private body' }, 401)
      return jsonResponse(path === livePath ? live : history)
    }
    if (path === '/api/model-quota-plans') return ordinary
      ? jsonResponse({ error: 'private body' }, 401)
      : jsonResponse({ revision: 0, plans: [] })
    if (path.startsWith('/api/usage?')) {
      const details = ordinary ? [{
        ...usageDetail, device: undefined, credential_selection: undefined, credential_attribution: undefined, plan_name: undefined,
      }] : path.includes('session=team-42') ? [
        usageDetail,
        {
          ...usageDetail, credential_selection: initial.id, plan_name: undefined,
          fact: { ...usageDetail.fact, request_id: 'request-0', input_tokens: undefined, output_tokens: undefined, cache_read_tokens: undefined, is_error: true, error_kind: '429' },
        },
        { ...usageDetail, record_key: 'other-team', fact: { ...usageDetail.fact, input_tokens: 900 } },
        { ...usageDetail, fact: { ...usageDetail.fact, request_id: 'unrelated', input_tokens: 901 } },
      ] : path.includes('conversation=intake-conversation') ? [{
        project: 'demo', issue: '#48', role: 'intake', record_channel: 'web', record_conversation: 'intake-conversation', record_key: 'call-key',
        fact: { ...usageDetail.fact, output_tokens: 5 },
      }, {
        project: 'demo', issue: '#48', role: 'intake', record_channel: 'web', record_conversation: 'intake-conversation', record_key: 'other-call',
        fact: { ...usageDetail.fact, output_tokens: 987 },
      }] : [
        usageDetail,
        {
          ...usageDetail, credential_selection: undefined, credential_attribution: 'unknown',
          credential_attribution_reason: 'pre-archive', plan_name: undefined,
          fact: { ...usageDetail.fact, request_id: 'legacy-request' },
        },
      ]
      const planFailure = failures.has('model_quota_plans')
      return jsonResponse({
        rows: [],
        details: planFailure ? details.map((detail) => ({ ...detail, plan_name: undefined })) : details,
        selections: ordinary ? undefined : [initial, recovered],
        gaps: planFailure ? [{ scope: 'model_quota_plans', reason: 'fixture unavailable' }] : [],
      })
    }
    if (path.startsWith('/api/logs/collaboration?')) return jsonResponse({ project: 'demo', issue: '42', members: [] })
    if (path === '/api/status') return jsonResponse({ items: [] })
    throw new Error('Unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetch)
  return { failures, fetch }
}

async function openRuntime() {
  const user = userEvent.setup()
  const onOpenIssue = vi.fn()
  render(<StrictMode><OpsArea onOpenIssue={onOpenIssue} scope={{ project: 'demo', page: 'usage' }} /></StrictMode>)
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  await screen.findByText('暂无套餐或凭据上报。')
  return { user, onOpenIssue }
}

describe('model usage runtime and quota entry', () => {
  it('shows separate Runner configuration, scoped member archive, waiting and offline evidence', async () => {
    stub()
    const { user, onOpenIssue } = await openRuntime()
    await user.click(await screen.findByText('Alpha · 在线 · 3 个团队'))
    const alpha = within(screen.getByText('Alpha · 在线 · 3 个团队').parentElement!)
    await user.click(alpha.getByText('worker', { exact: true }))
    const candidates = alpha.getByText(/当前候选 · 身份覆盖/).parentElement!
    expect(alpha.getByText(/候选上报 2026-12-01T07:54:00Z/)).toBeVisible()
    expect(within(candidates).getAllByRole('listitem').map((row) => row.textContent)).toEqual([
      '主用 · CLI pi · 模型 updated-model · Provider updated · 凭据 api-key · cred-1111111111111111 · 当前套餐 主套餐',
      '备用 1 · CLI codex · 模型 shared-model · Provider backup · 凭据 api-key · cred-1111111111111111 · 当前套餐 未知',
    ])
    await user.click(alpha.getByText('demo · #42'))
    const activeTeam = within(alpha.getByText('demo · #42').parentElement!)
    expect(activeTeam.getByText(/实际模型与当前配置不同/)).toBeVisible()
    expect(activeTeam.getByText(/成员快照 .* 模型 shared-model/)).toBeVisible()
    expect(alpha.queryByText(/失败切换/)).toBeInTheDocument() // Archived, inside a separate collapsed disclosure.
    expect(alpha.getByText(/失败切换/)).not.toBeVisible()
    await user.click(alpha.getAllByRole('button', { name: '打开工单' })[0])
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '42')
    await user.click(activeTeam.getByRole('button', { name: '查看成员详情' }))
    expect(await screen.findByRole('dialog', { name: /demo #42/ })).toBeVisible()
    await user.keyboard('{Escape}')
    await user.click(alpha.getByText('demo · #46'))
    const olderTeam = within(alpha.getByText('demo · #46').parentElement!)
    await user.click(olderTeam.getByText(/本轮成员归档/))
    expect(olderTeam.getByText(/初始选择 · 候选 1/)).toBeVisible()
    expect(olderTeam.queryByText(/失败切换/)).toBeNull()
    await user.click(alpha.getByText('demo · #47'))
    const newerTeam = within(alpha.getByText('demo · #47').parentElement!)
    expect(newerTeam.getByText(/成员快照 .* 模型 updated-model/)).toBeVisible()
    expect(newerTeam.queryByText(/实际模型与当前配置不同/)).toBeNull()
    await user.click(activeTeam.getByText(/本轮成员归档/))
    await user.click(activeTeam.getByRole('button', { name: '定位请求用量' }))
    expect(await screen.findByRole('list', { name: '用量明细列表' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: '运行与额度' }))
    await user.click(screen.getByText('Beta · 离线 · 1 个团队'))
    const beta = within(screen.getByText('Beta · 离线 · 1 个团队').parentElement!)
    await user.click(beta.getByText('worker', { exact: true }))
    expect(beta.getByText(/Provider beta/)).toBeVisible()
    expect(beta.getByText(/最后心跳 2026-12-01T07:50:00Z/)).toBeVisible()
    await user.click(beta.getByText('demo · #45'))
    expect(beta.getByText('等待或启动中，用量尚未确认。')).toBeVisible()
    expect(beta.queryByText(/已有用量证据/)).toBeNull()
  })

  it('groups attempts, retains real selection reasons and locates only exact requests without losing the original query', async () => {
    const { fetch } = stub()
    const { user } = await openRuntime()
    const recent = within(screen.getByRole('region', { name: '最近异常' }))
    const summaries = await recent.findAllByText(/Runner aaaaaaaaaaaaaaaa · demo · #4/).then((nodes) => nodes.map((node) => node as HTMLElement))
    expect(summaries).toHaveLength(3)
    for (const summary of summaries) await user.click(summary)
    expect(recent.getByText('最终观测：已有用量证据 · 限流 · 2 条尝试记录')).toBeVisible()
    expect(recent.getByText(/切换方向 first \/ shared-model → second \/ rescue-model · 原因 429/)).toBeVisible()
    expect(recent.getByText('跳过候选 1 · 原因 429 冷却')).toBeVisible()
    expect(recent.getByText('最终观测：失败 · 认证失败 · 1 条尝试记录')).toBeVisible()
    const intake = within(recent.getByRole('region', { name: 'Intake 归档' }))
    expect(intake.getByText(/Intake · demo/)).toBeVisible()
    expect(intake.queryByText(/Runner/)).toBeNull()

    const recoveredCard = within(recent.getByText(/Runner aaaaaaaaaaaaaaaa · demo · #42/).parentElement!)
    await user.click(recoveredCard.getByRole('button', { name: '定位请求用量' }))
    const detail = await screen.findByRole('list', { name: '用量明细列表' })
    expect(within(detail).getAllByTestId('usage-detail')).toHaveLength(2)
    expect(within(detail).getByText('7')).toBeVisible()
    expect(within(detail).getByText('2')).toBeVisible()
    expect(screen.getByText('已定位去重请求的用量 · 输入 7 · 输出 3 · 缓存读 2 · 缓存写 未知')).toBeVisible()
    expect(within(detail).getByText(/凭据 api-key · cred-1111111111111111 · 当前套餐 恢复套餐/)).toBeVisible()
    expect(within(detail).getByText(/请求标识：请求 request-0/)).toBeVisible()
    expect(within(detail).getAllByRole('button', { name: '在原始日志中定位该归档原件' })).toHaveLength(2)
    const paths = fetch.mock.calls.filter(([, init]) => !init?.signal?.aborted).map(([path]) => path)
    expect(paths.filter((path) => path.includes('session=team-42'))).toEqual([
      '/api/usage?project=demo&issue=42&channel=team&agent=worker-1&session=team-42',
    ])
    await user.click(screen.getByRole('button', { name: '返回原用量查询' }))
    expect(screen.getByText('凭据与套餐归属未知 · 旧归档未记录')).toBeVisible()
    await user.click(screen.getByRole('button', { name: '运行与额度' }))
    const intakeArchive = within(screen.getByRole('region', { name: 'Intake 归档' }))
    await user.click(intakeArchive.getByText(/Intake · demo/))
    await user.click(intakeArchive.getByRole('button', { name: '定位请求用量' }))
    const intakeDetails = await screen.findByRole('list', { name: '用量明细列表' })
    expect(within(intakeDetails).getAllByTestId('usage-detail')).toHaveLength(1)
    expect(within(intakeDetails).getByText('5')).toBeVisible()
    expect(fetch.mock.calls.map(([path]) => path)).toContain(
      '/api/usage?project=demo&issue=%2348&channel=web&conversation=intake-conversation&role=intake',
    )
  })

  it('preserves successful independent reads and their timestamps after each failed refresh', async () => {
    const { failures, fetch } = stub()
    const { user } = await openRuntime()
    await screen.findByText('Alpha · 在线 · 3 个团队')
    await screen.findByText(/Intake · demo/)
    const archiveCalls = () => fetch.mock.calls.filter(([path]) => path === historyPath).length
    const liveCalls = () => fetch.mock.calls.filter(([path]) => path === livePath).length
    const archiveBefore = archiveCalls()
    failures.add(livePath)
    await user.click(screen.getByRole('button', { name: '刷新实时运行' }))
    const runtime = within(screen.getByRole('region', { name: '实时运行' }))
    expect(runtime.queryByText(/近期执行归档/)).toBeNull()
    expect(await runtime.findByRole('alert')).toHaveTextContent('仍显示上次读取结果')
    expect(runtime.getByText(`最近取得响应 ${firstRead}`)).toBeVisible()
    expect(runtime.getByText('Alpha · 在线 · 3 个团队')).toBeVisible()
    expect(archiveCalls()).toBe(archiveBefore)
    const liveBefore = liveCalls()
    failures.add(historyPath)
    await user.click(screen.getByRole('button', { name: '刷新最近异常' }))
    const recent = within(screen.getByRole('region', { name: '最近异常' }))
    expect(recent.queryByText(/Team 快照/)).toBeNull()
    expect(await recent.findByRole('alert')).toHaveTextContent('仍显示上次读取结果')
    expect(recent.getByText(`最近取得响应 ${history.generated}`)).toBeVisible()
    expect(recent.getByText(/Intake · demo/)).toBeVisible()
    expect(liveCalls()).toBe(liveBefore)
    failures.delete(livePath)
    await user.click(screen.getByRole('button', { name: '刷新实时运行' }))
    await waitFor(() => expect(runtime.queryByRole('alert')).toBeNull())
    expect(recent.getByRole('alert')).toHaveTextContent('仍显示上次读取结果')
  })

  it('keeps direct ordinary usage and original evidence available when runtime and quota endpoints deny access', async () => {
    originalURL = window.location.pathname + window.location.search
    window.history.replaceState(null, '', '/system/usage?project=demo')
    const { fetch } = stub({ ordinary: true })
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByTestId('usage-detail')).toBeVisible()
    expect(screen.queryByRole('region', { name: '请求运行归属' })).toBeNull()
    expect(fetch.mock.calls.every(([path]) => !path.startsWith(livePath))).toBe(true)
    await user.click(screen.getByRole('button', { name: '运行与额度' }))
    await waitFor(() => expect(screen.getAllByText(/运行数据需要通过管理认证/)).toHaveLength(2))
    expect(screen.queryByText('private body')).toBeNull()
    expect(screen.queryByRole('button', { name: '定位请求用量' })).toBeNull()
    await user.click(screen.getByRole('button', { name: '用量明细' }))
    expect(screen.getByTestId('usage-detail')).toBeVisible()
  })

  it('shows a proven plan from an admin usage response on direct entry without reading recent history', async () => {
    originalURL = window.location.pathname + window.location.search
    window.history.replaceState(null, '', '/system/usage?project=demo')
    const { fetch, failures } = stub()
    const user = userEvent.setup()
    render(<App />)
    expect(await screen.findByText(/凭据 api-key · cred-1111111111111111 · 当前套餐 恢复套餐/)).toBeVisible()
    expect(screen.getByText('凭据与套餐归属未知 · 旧归档未记录')).toBeVisible()
    expect(fetch.mock.calls.map(([path]) => path)).not.toContain(historyPath)
    expect(fetch.mock.calls.map(([path]) => path)).not.toContain('/api/model-quota-plans')
    failures.add('model_quota_plans')
    await user.click(screen.getByRole('button', { name: '查询用量' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('套餐关联读取失败：fixture unavailable')
    expect(screen.getByText(/凭据 api-key · cred-1111111111111111 · 当前套餐 未知/)).toBeVisible()
    expect(screen.queryByTestId('usage-gaps')).toBeNull()
  })
})
