import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import OpsArea from './components/ops/OpsArea'
import OpsRuntime from './components/ops/OpsRuntime'
import { RUNTIME_SUBVIEWS } from './components/ops/contracts'
import { jsonResponse } from './test/helpers'

const head = '1234567890abcdef1234567890abcdef12345678'
const time = '2026-12-20T00:00:00Z'
const status = {
  runners: [], teams: [], projects: [],
  channels: { intake: { state: 'ok' }, feishu: { state: 'webhook' } },
  audit_preservation: { pending: 1, complete: false, gaps: [{ scope: '*', reason: '归档待补' }] },
}
const alpha = {
  id: 'decision-alpha', time, kind: 'approve', role: 'human', project: 'alpha', issue: '12', candidate: head,
  audit: { outcome: 'accepted', source: 'feishu', actor: 'feishu-operator', request_id: 'om_alpha', message_id: 'om_alpha' },
}
const beta = {
  ...alpha, id: 'decision-beta', project: 'beta', audit: { outcome: 'accepted', source: 'web' },
}

const collaboration = (project: string, approval: object) => ({
  project, issue: '12', members: [], review: { rounds: [], ready: true },
  delivery: { approvals: [approval] },
})
const approval = {
  head, base: 'baseline', source: 'feishu', actor: 'feishu-operator', request_id: 'om_alpha', message_id: 'om_alpha',
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

async function renderAudit(logs: Response, report?: Response) {
  const fetchFn = vi.fn(async (path: string) => {
    if (path === '/api/status') return jsonResponse(status)
    if (path === '/api/logs?kind=approve&page=1') return logs
    if (path === '/api/logs/collaboration?project=alpha&issue=12' && report) return report
    throw new Error(`unexpected read: ${path}`)
  })
  vi.stubGlobal('fetch', fetchFn)
  const onOpenIssue = vi.fn()
  const onLocate = vi.fn()
  render(<OpsRuntime
    projects={['alpha', 'beta']} project="beta" onOpenIssue={onOpenIssue} onProjectChange={() => {}}
    onLocate={onLocate} page={RUNTIME_SUBVIEWS[4]}
  />)
  await screen.findByTestId('runtime-audit-pending')
  expect(fetchFn.mock.calls).toEqual([['/api/status', expect.objectContaining({ cache: 'no-store' })]])
  fireEvent.click(screen.getByRole('button', { name: '读取人工审批记录' }))
  return { onOpenIssue, onLocate }
}

it('reads only on demand and traces matching persisted approval back to its source and card', async () => {
  const { onOpenIssue, onLocate } = await renderAudit(
    jsonResponse({ events: [alpha, beta], complete: true }),
    jsonResponse(collaboration('alpha', approval)),
  )
  const row = await screen.findByRole('article', { name: 'alpha #12' })
  const sibling = screen.getByRole('article', { name: 'beta #12' })
  expect(row).toHaveTextContent(head)
  expect(row).toHaveTextContent('原始卡片消息')
  expect(row).toHaveTextContent('审批动作已受理')
  expect(row).not.toHaveTextContent('已核实批准凭据')
  expect(sibling).toHaveTextContent('未记录可关联的批准回执')
  fireEvent.click(within(row).getByRole('button', { name: '打开来源工单' }))
  expect(onOpenIssue).toHaveBeenCalledWith('alpha', '12')
  fireEvent.click(within(row).getByRole('button', { name: '核对批准凭据' }))
  expect(await within(row).findByText('已核实批准凭据')).toBeVisible()
  expect(row).toHaveTextContent('baseline')
  expect(sibling).not.toHaveTextContent('已核实批准凭据')
  fireEvent.click(within(row).getByRole('button', { name: '按原始消息定位日志' }))
  expect(onLocate).toHaveBeenCalledWith({
    view: 'logs', locate: { project: 'alpha', issue: '12', messageId: 'om_alpha' },
  })
  fireEvent.click(within(row).getByRole('button', { name: '查看候选渠道回执日志' }))
  expect(onLocate).toHaveBeenLastCalledWith({
    view: 'logs', locate: { project: 'alpha', issue: '12', candidate: head, kind: 'channel' },
  })
})

it.each([
  ['另一候选', { head: 'older-head' }],
  ['同一卡片的其他操作者', { actor: 'other-operator' }],
])('keeps scoped facts without treating %s as a matching receipt', async (_name, different) => {
  await renderAudit(
    jsonResponse({ events: [alpha], complete: false, incomplete: [{ scope: '*', reason: '另一段归档无法读取' }] }),
    jsonResponse(collaboration('alpha', { ...approval, ...different })),
  )
  const row = await screen.findByRole('article', { name: 'alpha #12' })
  expect(screen.getByText('另一段归档无法读取')).toBeVisible()
  fireEvent.click(within(row).getByRole('button', { name: '核对批准凭据' }))
  expect(await within(row).findByText('未找到与此动作匹配的批准回执。')).toBeVisible()
  expect(row).not.toHaveTextContent('已核实批准凭据')
})

it.each([
  ['跨项目响应', () => jsonResponse(collaboration('beta', approval))],
  ['请求失败', () => jsonResponse({ error: 'private server details' }, 503)],
])('reports %s as a scoped receipt read failure', async (_name, report) => {
  await renderAudit(jsonResponse({ events: [alpha], complete: true }), report())
  const row = await screen.findByRole('article', { name: 'alpha #12' })
  fireEvent.click(within(row).getByRole('button', { name: '核对批准凭据' }))
  const alert = await within(row).findByRole('alert')
  expect(alert).toHaveTextContent('批准凭据读取失败')
  expect(alert).toHaveTextContent('alpha #12')
  expect(alert).not.toHaveTextContent('private server details')
  expect(row).not.toHaveTextContent('已核实批准凭据')
})

it.each([
  ['空记录', () => jsonResponse({ events: [], complete: true }), '本次未查到人工审批记录。'],
  ['未完整读取', () => jsonResponse({ events: [], complete: false }), '人工审批日志未完整读取'],
  ['读取失败', () => jsonResponse({ error: 'private server details' }, 403), '人工审批日志读取失败'],
])('distinguishes an empty result from %s while leaving the audit snapshot visible', async (_name, response, copy) => {
  await renderAudit(response())
  expect(await screen.findByText(new RegExp(copy))).toBeVisible()
  expect(screen.getByTestId('runtime-audit-pending')).toBeVisible()
  expect(screen.queryByText(/private server details|已核实批准凭据/)).not.toBeInTheDocument()
})

it.each([
  ['在原始日志查看更多审批记录', { kind: 'approve', page: '1' }],
  ['查看候选渠道回执日志', { project: 'alpha', issue: '12', kind: 'channel', candidate: head, page: '1' }],
])('opens the intended log scope from audit via %s', async (label, expectedQuery) => {
  const queries: URLSearchParams[] = []
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'] })
    if (path === '/api/status') return jsonResponse(status)
    const url = new URL(path, 'http://localhost')
    if (url.pathname !== '/api/logs') throw new Error(`unexpected read: ${path}`)
    queries.push(url.searchParams)
    return jsonResponse({ events: [alpha, beta], next_cursor: 'next', complete: true })
  }))
  render(<OpsArea scope={{ page: 'audit', project: 'beta' }} onOpenIssue={() => {}} />)
  fireEvent.click(await screen.findByRole('button', { name: '读取人工审批记录' }))
  const button = 'project' in expectedQuery
    ? within(await screen.findByRole('article', { name: 'alpha #12' })).getByRole('button', { name: label })
    : await screen.findByRole('button', { name: label })
  fireEvent.click(button)
  await waitFor(() => expect(queries).toHaveLength(2))
  expect(Object.fromEntries(queries[1])).toEqual(expectedQuery)
})
