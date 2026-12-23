import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import AuditDecisions from './components/ops/AuditDecisions'
import { jsonResponse } from './test/helpers'

const head = '1234567890abcdef1234567890abcdef12345678'
const base = '8a0bacf10111cabc95919d32802508d8629dee12'
const approval = { head, base, source: 'web', actor: 'web:basic:alice', request_id: 'req-queue-approval' }
const event = {
  id: 'approval-1', time: '2026-12-20T00:00:00Z', kind: 'approve', role: 'human',
  project: 'alpha', issue: '12', candidate: head,
  audit: { outcome: 'accepted', source: approval.source, actor: approval.actor, request_id: approval.request_id },
}
const report = { project: 'alpha', issue: '12', members: [], review: { rounds: [], ready: true } }
const lane = { stage: 'wait', head, base, approval }
const collaborationPath = '/api/logs/collaboration?project=alpha&issue=12'

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

async function checkReceipt(response: Response) {
  const fetchFn = vi.fn(async (path: string) => {
    if (path === '/api/logs?kind=approve&page=1') return jsonResponse({ events: [event], complete: true })
    if (path === collaborationPath) return response
    throw new Error(`unexpected read: ${path}`)
  })
  vi.stubGlobal('fetch', fetchFn)
  render(<AuditDecisions onOpenIssue={vi.fn()} />)
  fireEvent.click(screen.getByRole('button', { name: '读取人工审批记录' }))
  const row = within(await screen.findByRole('article', { name: 'alpha #12' }))
  expect(row.queryByText('已核实批准凭据')).not.toBeInTheDocument()
  fireEvent.click(row.getByRole('button', { name: '核对批准凭据' }))
  expect(fetchFn).toHaveBeenLastCalledWith(collaborationPath, expect.anything())
  return row
}

it('verifies the original web approval when only the queue slot carries it', async () => {
  const row = await checkReceipt(jsonResponse({ ...report, lane }))
  expect(await row.findByText('已核实批准凭据')).toBeVisible()
  expect(row.getByText(base)).toBeVisible()
  expect(row.getByText(approval.actor)).toBeVisible()
  expect(row.getByText('凭据绑定的请求：').parentElement).toHaveTextContent(approval.request_id)
})

it('finds a matching queue receipt alongside unrelated delivery receipts and report gaps', async () => {
  const olderApproval = { ...approval, head: 'older-head', base: 'older-base' }
  const row = await checkReceipt(jsonResponse({
    ...report, lane, delivery: { approval: olderApproval, approvals: [olderApproval] },
    members: [null],
  }))
  expect(await row.findByText('已核实批准凭据')).toBeVisible()
  expect(row.getByText(base)).toBeVisible()
  expect(row.queryByText('older-base')).not.toBeInTheDocument()
})

it.each([
  ['different candidate', { ...approval, head: 'other-head' }],
  ['different channel', { ...approval, source: 'feishu' }],
  ['different actor', { ...approval, actor: 'web:basic:bob' }],
  ['different request', { ...approval, request_id: 'req-other' }],
  ['missing credential', undefined],
])('reports a readable queue slot with %s as no matching receipt', async (_name, receipt) => {
  const row = await checkReceipt(jsonResponse({ ...report, lane: { ...lane, approval: receipt } }))
  expect(await row.findByText('未找到与此动作匹配的批准回执。')).toBeVisible()
  expect(row.getByText('审批动作已受理')).toBeVisible()
  expect(row.queryByText('已核实批准凭据')).not.toBeInTheDocument()
  expect(row.queryByRole('alert')).not.toBeInTheDocument()
})

it.each([
  ['malformed queue credential', () => jsonResponse({ ...report, lane: { ...lane, approval: ['malformed'] } })],
  ['wrong issue', () => jsonResponse({ ...report, issue: '13', lane })],
  ['service failure', () => jsonResponse({ error: 'internal details' }, 503)],
])('reports %s as a read failure', async (_name, response) => {
  const row = await checkReceipt(response())
  expect(await row.findByRole('alert')).toHaveTextContent('批准凭据读取失败。alpha #12')
  expect(row.getByRole('button', { name: '重试核对批准凭据' })).toBeVisible()
  expect(row.queryByText('未找到与此动作匹配的批准回执。')).not.toBeInTheDocument()
  expect(row.queryByText('已核实批准凭据')).not.toBeInTheDocument()
})
