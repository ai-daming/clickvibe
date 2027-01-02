import { transferableAbortController } from 'node:util'
import { cleanup, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import App from '../src/App'
import type { UsageReportView } from '../src/components/ops/usageContract'

const origin = process.env.WORKBENCH_SERVER
const project = 'demo'
const issue = 't1'
const runner = '0123456789abcdef'
const session = 'sess-1197'
const planName = 'Pro 计划'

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
      return response
    } finally {
      options.signal?.removeEventListener('abort', abort)
    }
  })
  window.history.replaceState(null, '', `/system/usage?project=${project}`)
  return { requests, reports }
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
    expect(requests).toContainEqual({ path: '/api/usage/runtime?history=1', status: 401 })
    expect(requests).toContainEqual({ path: '/api/model-quota-plans', status: 401 })
  })
  expect(screen.queryByRole('button', { name: '定位请求用量' })).toBeNull()
  await user.click(screen.getByRole('button', { name: '用量明细' }))
  expect(screen.getByTestId('usage-report')).toBeVisible()
})

it('opens a grouped rate-limit recovery and locates its deduplicated request through the real Server', async () => {
  const { requests, reports } = consoleFetch(true)
  const user = userEvent.setup()
  render(<App />)
  await user.click(screen.getByRole('button', { name: '运行与额度' }))
  const recent = within(screen.getByRole('region', { name: '最近异常' }))
  const recovered = await recent.findByText(new RegExp(`Runner ${runner} .*已有用量证据 · 限流`))
  await user.click(recovered)
  const execution = within(recovered.closest('details')!)
  expect(execution.getByText(/最终观测：已有用量证据 · 限流 · [2-9] 条尝试记录/)).toBeVisible()
  expect(execution.getByText(/初始选择 .* 失败/)).toBeVisible()
  expect(execution.getByText(/失败切换 .* 已有用量证据/)).toBeVisible()
  expect(execution.getByText(/切换方向 .* → .*原因 .*429/)).toBeVisible()
  expect(execution.getByText(new RegExp(`套餐 ${planName}`))).toBeVisible()

  expect(requests).toContainEqual({ path: '/api/usage/runtime', status: 200 })
  expect(requests).toContainEqual({ path: '/api/usage/runtime?history=1', status: 200 })
  const historyReads = requests.filter(({ path }) => path === '/api/usage/runtime?history=1').length
  await user.click(screen.getByRole('button', { name: '刷新实时运行' }))
  await waitFor(() => expect(requests.filter(({ path }) => path === '/api/usage/runtime')).toHaveLength(2))
  expect(requests.filter(({ path }) => path === '/api/usage/runtime?history=1')).toHaveLength(historyReads)

  await user.click(execution.getByRole('button', { name: '定位请求用量' }))
  const list = within(await screen.findByRole('list', { name: '用量明细列表' }))
  const located = [...reports.keys()].find((path) => new URL(path, origin).searchParams.has('session'))!
  const params = new URL(located, origin).searchParams
  expect(params.get('project')).toBe(project)
  expect(params.get('channel')).toBe('team')
  expect(params.get('session')).toBe(session)
  expect(params.get('issue')).toBe(issue)
  expect(params.get('agent')).toBeTruthy()
  const report = reports.get(located)!
  const recoveredRequests = report.details.filter((detail) => detail.fact.request_id && detail.fact.input_tokens === 100)
  expect(recoveredRequests).toHaveLength(1)
  expect(recoveredRequests[0].fact.output_tokens).toBe(20)
  expect(recoveredRequests[0].device).toBe(runner)
  expect(recoveredRequests[0].credential_attribution).toBe('known')
  expect(recoveredRequests[0].plan_name).toBe(planName)
  const requestId = recoveredRequests[0].fact.request_id
  const archived = within(list.getAllByTestId('usage-detail').find((card) =>
    within(card).queryByText((text) => text.startsWith(`请求标识：请求 ${requestId}`)),
  )!)
  expect(archived.getByText(new RegExp(`套餐 ${planName}`))).toBeVisible()
  expect(archived.getByRole('button', { name: '在原始日志中定位该归档原件' })).toBeVisible()
})
