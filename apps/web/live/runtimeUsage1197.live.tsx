import { transferableAbortController } from 'node:util'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import App from '../src/App'
import type { UsageReportView } from '../src/components/ops/usageContract'
import type { UsageRuntimeReportView } from '../src/components/ops/usageRuntimeContract'

const origin = process.env.WORKBENCH_SERVER
const project = 'demo'
const issue = 't1'
const runner = '0123456789abcdef'
const otherRunner = 'fedcba9876543210'
const session = 'sess-1197'
const member = 'worker'
const requestId = 'req-7b'
const historyPath = '/api/usage/runtime?history=1'
const planName = 'Pro 计划'
const credentialA = 'cvv1-' + 'aba'.repeat(22).slice(0, 64)
const credentialB = 'cvv1-' + 'abb'.repeat(22).slice(0, 64)

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
  window.history.replaceState(null, '', '/')
})

/** The wrapper only adds the fixture origin and credentials, and bridges jsdom's AbortSignal. */
function consoleFetch(admin: boolean) {
  if (!origin) throw new Error('Set WORKBENCH_SERVER to the isolated #1197 Server fixture URL')
  const fetchFromServer = globalThis.fetch
  const requests: { path: string; status: number }[] = []
  const reports = new Map<string, UsageReportView>()
  const historyReports: UsageRuntimeReportView[] = []
  vi.stubGlobal('fetch', async (path: string, options: RequestInit = {}) => {
    const headers = new Headers(options.headers)
    if (admin) headers.set('Authorization', 'Basic ' + btoa('admin:pw'))
    const controller = transferableAbortController()
    const abort = () => controller.abort(options.signal?.reason)
    if (options.signal?.aborted) abort()
    options.signal?.addEventListener('abort', abort, { once: true })
    try {
      const response = await fetchFromServer(origin + path, { ...options, headers, signal: controller.signal })
      requests.push({ path, status: response.status })
      if (response.ok && path.startsWith('/api/usage?')) {
        reports.set(path, await response.clone().json())
      }
      if (response.ok && path === historyPath) {
        historyReports.push(await response.clone().json())
      }
      return response
    } finally {
      options.signal?.removeEventListener('abort', abort)
    }
  })
  window.history.replaceState(null, '', `/system/usage?project=${project}`)
  return { requests, reports, historyReports }
}

async function openDisclosure(user: ReturnType<typeof userEvent.setup>, summary: HTMLElement) {
  await user.click(summary)
  const details = summary.closest('details')!
  expect(details).toHaveAttribute('open')
  return within(details)
}

it('keeps direct ordinary usage available through the real Server while its runtime and plan actions require admin', async () => {
  const { requests, reports } = consoleFetch(false)
  const user = userEvent.setup()
  render(<App />)
  expect(await screen.findByTestId('usage-report')).toBeVisible()
  expect(requests).toContainEqual({ path: `/api/usage?project=${project}`, status: 200 })
  const ordinary = reports.get(`/api/usage?project=${project}`)!
  expect(ordinary.selections).toBeUndefined()
  expect(ordinary.details.length).toBeGreaterThan(0)
  expect((ordinary.details ?? []).every((row) => !row.credential_attribution && !row.credential_selection && !row.plan_id)).toBe(true)
  expect(screen.queryByRole('region', { name: '请求运行归属' })).toBeNull()
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  await waitFor(() => {
    expect(requests).toContainEqual({ path: '/api/usage/runtime', status: 401 })
    expect(requests).toContainEqual({ path: historyPath, status: 401 })
    expect(requests).toContainEqual({ path: '/api/model-quota-plans', status: 401 })
  })
  expect(screen.queryByRole('button', { name: '定位请求用量' })).toBeNull()
  await user.click(screen.getByRole('button', { name: '用量明细' }))
  expect(screen.getByTestId('usage-report')).toBeVisible()
})

it('opens a grouped rate-limit recovery and locates its deduplicated request through the real Server', async () => {
  const { requests, reports, historyReports } = consoleFetch(true)
  const user = userEvent.setup()
  render(<App />)
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  const recent = within(screen.getByRole('region', { name: '最近异常' }))
  const recovered = await recent.findByText(new RegExp(`Runner ${runner} · ${project} · #${issue} · ${member} · .*已有用量证据 · 限流`))
  await user.click(recovered)
  const execution = within(recovered.closest('details')!)
  expect(execution.getByText('最终观测：已有用量证据 · 限流 · 2 条尝试记录')).toBeVisible()
  expect(execution.getByText(/初始选择 .* 失败/)).toBeVisible()
  expect(execution.getByText(/失败切换 .* 已有用量证据/)).toBeVisible()
  expect(execution.getByText(/切换方向 .* → .*原因 .*429/)).toBeVisible()
  expect(execution.getByText(new RegExp(`套餐 ${planName}`))).toBeVisible()

  expect(requests).toContainEqual({ path: '/api/usage/runtime', status: 200 })
  expect(requests).toContainEqual({ path: historyPath, status: 200 })
  await waitFor(() => expect(requests).toContainEqual({ path: '/api/model-quota-plans', status: 200 }))
  const workerLineage = historyReports[0].executions.filter(({ selection }) =>
    selection.project === project && selection.issue === issue && selection.device === runner &&
    selection.launch.session === session && selection.launch.member === member &&
    selection.launch.launch === 8,
  )
  expect(workerLineage).toHaveLength(1)
  expect(workerLineage[0].attempts?.map(({ launch, kind, outcome }) => [launch.launch, launch.attempt, kind, outcome])).toEqual([
    [7, 1, 'initial', 'failed'],
    [8, 2, 'failure-switch', 'confirmed'],
  ])
  expect(workerLineage[0].selection.request_keys).toContain(`codex\x1f${session}\x1freq:${requestId}`)
  const historyReads = requests.filter(({ path }) => path === historyPath).length
  await user.click(screen.getByRole('button', { name: '刷新实时运行' }))
  await waitFor(() => expect(requests.filter(({ path }) => path === '/api/usage/runtime')).toHaveLength(2))
  expect(requests.filter(({ path }) => path === historyPath)).toHaveLength(historyReads)

  await user.click(execution.getByRole('button', { name: '定位请求用量' }))
  const list = within(await screen.findByRole('list', { name: '用量明细列表' }))
  const located = [...reports.keys()].find((path) => new URL(path, origin).searchParams.has('session'))!
  const params = new URL(located, origin).searchParams
  expect(params.get('project')).toBe(project)
  expect(params.get('channel')).toBe('team')
  expect(params.get('session')).toBe(session)
  expect(params.get('issue')).toBe(issue)
  expect(params.get('agent')).toBe(member)
  expect(requests).toContainEqual({ path: located, status: 200 })
  const report = reports.get(located)!
  const recoveredRequests = report.details.filter(({ fact }) => fact.request_id === requestId)
  expect(recoveredRequests).toHaveLength(1)
  expect(recoveredRequests[0]).toMatchObject({
    agent: member,
    device: runner,
    credential_attribution: 'known',
    plan_name: planName,
    fact: { input_tokens: 100, output_tokens: 20 },
  })
  const archived = within(list.getAllByTestId('usage-detail').find((card) =>
    within(card).queryByText((text) => text.startsWith(`请求标识：请求 ${requestId}`)),
  )!)
  expect(archived.getByText(new RegExp(`套餐 ${planName}`))).toBeVisible()
  expect(archived.getByText(new RegExp(`凭据 api-key · ${credentialA}`))).toBeVisible()
  expect(archived.getByRole('button', { name: '在原始日志中定位该归档原件' })).toBeVisible()
})

it('keeps same-model Runner defaults, old member selections, and new team configuration distinct', async () => {
  const { requests } = consoleFetch(true)
  const user = userEvent.setup()
  render(<App />)
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  const live = within(screen.getByRole('region', { name: '实时运行' }))
  const first = await openDisclosure(user, await live.findByText('runner-a · 在线 · 1 个团队'))
  expect(first.getByText(new RegExp(`^Runner ${runner} ·`))).toBeVisible()
  const second = await openDisclosure(user, await live.findByText(`${otherRunner} · 离线 · 1 个团队`))
  const firstRole = await openDisclosure(user, first.getByText('worker', { exact: true }))
  const secondRole = await openDisclosure(user, second.getByText('worker', { exact: true }))
  expect(firstRole.getByText('当前候选 · 设备默认')).toBeVisible()
  expect(firstRole.getByText(`主用 · CLI codex · 模型 same-model · Provider openai · 凭据 api-key · ${credentialA} · 当前套餐 ${planName}`)).toBeVisible()
  expect(secondRole.getByText('最后上报候选 · 设备默认')).toBeVisible()
  expect(second.getByText(new RegExp(`Runner ${otherRunner} · 最后心跳 \\d{4}-.* · 候选上报 \\d{4}-`))).toBeVisible()
  expect(secondRole.getByText(`主用 · CLI codex · 模型 same-model · Provider openai · 凭据 api-key · ${credentialB} · 当前套餐 未知`)).toBeVisible()
  expect(secondRole.queryByText(new RegExp(credentialA))).toBeNull()

  const old = await openDisclosure(user, firstRole.getByText('demo · #t1 · work'))
  const priorMember = within(old.getByRole('heading', { name: 'ident-worker · 运行中' }).closest('li')!)
  expect(priorMember.getByText('成员快照 · 模型 same-model · Provider openai')).toBeVisible()
  expect(priorMember.getByText('当前配置 · proj-x · 项目覆盖 · 实际模型与当前配置不同')).toBeVisible()
  const original = await openDisclosure(user, await priorMember.findByText('本轮成员归档 · 1 次执行'))
  expect(original.getByText(/初始选择 · 候选 1 · 请求已执行，用量缺报/)).toBeVisible()
  expect(original.queryByText(/失败切换/)).toBeNull()
  const fallbackMember = within(old.getByRole('heading', { name: 'worker · 运行中' }).closest('li')!)
  const fallback = await openDisclosure(user, fallbackMember.getByText('本轮成员归档 · 1 次执行'))
  expect(fallback.getByText(/失败切换 · 候选 2 · 已有用量证据/)).toBeVisible()

  const next = await openDisclosure(user, secondRole.getByText('demo · #t2 · work'))
  expect(next.getByText('成员快照 · 模型 proj-x · Provider openai')).toBeVisible()
  expect(next.getByText('当前配置 · proj-x · 项目覆盖')).toBeVisible()
  expect(next.queryByText(/失败切换|已有用量证据/)).toBeNull()

  await user.click(priorMember.getByRole('button', { name: '查看成员详情' }))
  expect(await screen.findByRole('dialog', { name: /demo #t1/ })).toBeVisible()
  await user.keyboard('{Escape}')
  await user.click(priorMember.getByRole('button', { name: '打开工单' }))
  expect(window.location.pathname).toBe('/projects/demo/issues/t1')
  await waitFor(() => expect(requests).toContainEqual({ path: '/api/issues/discussion?project=demo&issue=t1', status: 200 }))
  expect(await screen.findByRole('dialog', { name: '工单详情 demo #t1' })).toBeVisible()
})

it('distinguishes cooldown and terminal failure and exposes a scoped archive gap', async () => {
  const { historyReports } = consoleFetch(true)
  const user = userEvent.setup()
  render(<App />)
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  const recent = within(screen.getByRole('region', { name: '最近异常' }))
  const cooldown = await openDisclosure(user, await recent.findByText(
    `Runner ${otherRunner} · demo · #t1 · worker-2 · 2026-03-01T02:02:00Z · 请求已执行，用量缺报 · 冷却跳过`,
  ))
  expect(cooldown.getByText('最终观测：请求已执行，用量缺报 · 冷却跳过 · 1 条尝试记录')).toBeVisible()
  expect(cooldown.getByText('跳过候选 1 · 原因 cooling down until 02:05 after 429')).toBeVisible()
  expect(cooldown.getByText('暂无可定位的请求证据')).toBeVisible()
  expect(cooldown.queryByText(/失败切换|已有用量证据/)).toBeNull()

  const failedSummaries = recent.getAllByText(/#t1 · worker-3 · /)
  expect(failedSummaries).toHaveLength(1)
  const failed = await openDisclosure(user, failedSummaries[0])
  expect(failed.getByText('最终观测：失败 · 超时 · 2 条尝试记录')).toBeVisible()
  expect(failed.getByText(/终止结果 timeout · 终止原因 context deadline exceeded/)).toBeVisible()
  expect(failed.getByText(/初始选择 · 候选 1 · 失败 · 尝试 1/)).toBeVisible()
  expect(failed.getByText(/失败切换 · 候选 2 · 失败 · 尝试 2/)).toBeVisible()
  expect(failed.getByText(/切换方向 openai \/ same-model → openai \/ same-model · 原因 rate_limit: upstream 429/)).toBeVisible()
  expect(failed.getByText('暂无可定位的请求证据')).toBeVisible()

  expect(recent.getByText(/读取缺口 journal:.*ghost.*credential selection original is not a marked private original.*2026-03-01T02:00:00Z 至 2026-03-01T02:06:00Z/)).toBeVisible()
  const history = historyReports[0]
  expect(history.executions.filter(({ selection }) => selection.launch.member === 'ghost')).toHaveLength(0)
  expect(history.executions.filter(({ selection }) => selection.launch.member === 'worker-3').map(
    ({ failure_class, attempts }) => [failure_class, attempts?.map(({ launch, outcome }) => [launch.launch, outcome])],
  )).toEqual([['timeout', [[10, 'failed'], [11, 'failed']]]])
})
