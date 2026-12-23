import { afterEach, it, expect, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import CollabView from './components/CollabView'
import { jsonResponse } from './test/helpers'

const time = (second: number) => `2026-12-23T08:20:${String(second).padStart(2, '0')}Z`
const message = (id: string, from: string, to: string, second: number) => ({
  id, from, to, time: time(second),
})
const incoming = message('lead-to-api', 'lead', 'api', 2)
const outgoing = message('api-to-lead', 'api', 'lead', 3)
const report = {
  project: 'demo', issue: '840', archive_incomplete: true,
  review: { ready: true, rounds: [{ round: 4, member: 'review', decision: 'approve', message: '独立验收通过' }] },
  members: [
    {
      id: 'lead', session: 'run-new', role: 'lead',
      actions: [{ id: 'assign-api', kind: 'assign', to: 'api', time: time(1), round: 1, text: '实现读取接口' }],
      conversation: [incoming, outgoing],
      messages: [{ with: 'api', sent: 1, received: 1 }],
    },
    {
      id: 'api', session: 'run-new', role: 'worker', name: '工程师',
      actions: [{ id: 'done-api', kind: 'done', time: time(4), round: 1, text: '完成读取接口' }],
      conversation: [incoming, outgoing], messages: [{ with: 'lead', sent: 1, received: 1 }],
      rounds: [{ round: 1, done: true, commits: ['aaaa'] }],
    },
    {
      id: 'ui', session: 'run-new', role: 'worker', name: '工程师',
      actions: [{ id: 'done-ui', kind: 'done', time: time(5), round: 1, text: '完成窄屏布局' }],
      rounds: [{ round: 1, done: true, commits: ['bbbb'] }],
    },
    { id: 'review', session: 'run-new', role: 'reviewer' },
    { id: 'api', session: 'run-old', role: 'worker', conversation: [
      { ...message('missing', 'api', 'lead', 8), missing: true },
    ], messages: [{ with: 'ui', sent: 9 }] },
  ],
}

afterEach(() => vi.unstubAllGlobals())

function fixtures(getReport = () => jsonResponse(report)) {
  const fetcher = vi.fn(async (url: string) => {
    const { pathname, searchParams } = new URL(url, 'http://localhost')
    if (pathname === '/api/logs/collaboration') return getReport()
    if (pathname === '/api/logs/event') {
      const id = searchParams.get('id')
      if (id === 'missing') return jsonResponse({}, 404)
      return jsonResponse({
        event: { id, project: 'demo', issue: '840', kind: 'message', agent: 'lead', role: 'lead', time: time(2), text: '请复用已授权接口\n并核对历史字段。' },
        origin: { storage: 'segment' },
      })
    }
    if (pathname === '/api/logs') return jsonResponse({ complete: false, incomplete: [{ scope: 'demo', reason: '归档分段暂不可读' }], events: [
      { id: 'feedback', kind: 'comment', time: time(6), agent: 'lead', role: 'lead', session: 'run-new' },
      { id: 'adopt', kind: 'adopt', time: time(7), agent: 'team', role: 'system', to: 'ui', session: 'run-new', candidate: 'cccc' },
      { id: 'review', kind: 'decision', time: time(8), agent: 'review', role: 'reviewer', review_round: 4, session: 'run-new' },
      { id: 'receipt', project: 'demo', issue: '840', kind: 'delivery', time: time(9), agent: 'server', role: 'server', to: 'deliver/confirmed' },
      { id: 'pending', project: 'demo', issue: '840', kind: 'delivery', time: time(10), agent: 'server', role: 'server', to: 'notify/attempt' },
      { id: 'shared', kind: 'delivery', time: time(12), agent: 'server', role: 'server', to: 'merge/confirmed' },
      { id: 'user', kind: 'message', time: time(1), agent: 'operator', role: 'human', to: 'lead', session: 'run-new' },
      { id: 'user2', kind: 'message', time: time(11), agent: 'user', to: 'lead', session: 'run-new' },
      { id: 'foreign', project: 'other', issue: '840', kind: 'message', time: time(1), agent: 'foreign', role: 'worker', to: 'lead', session: 'run-new' },
    ] })
    throw new Error(`Unexpected URL ${url}`)
  })
  vi.stubGlobal('fetch', fetcher)
  return fetcher
}

it('reads recorded conversations from both sides with exact, on-demand evidence', async () => {
  const fetcher = fixtures()
  const user = userEvent.setup()
  render(<CollabView project="demo" issue="840" />)
  const section = within(await screen.findByRole('region', { name: '按运行和成员查看协作记录' }))
  await user.selectOptions(section.getByLabelText('运行'), section.getByRole('option', { name: 'run-new' }))
  await user.selectOptions(section.getByLabelText('成员'), section.getByRole('option', { name: /api/ }))
  const rows = section.getAllByRole('listitem')
  expect(rows).toHaveLength(4)
  expect(rows[0]).toHaveTextContent('派工')
  expect(rows[1]).toHaveTextContent(/lead.*→.*api/)
  expect(rows[1]).toHaveTextContent(time(2))
  expect(rows[2]).toHaveTextContent(/api.*→.*lead/)
  expect(rows[3]).toHaveTextContent('完成读取接口')
  expect(section.queryByText('完成窄屏布局')).not.toBeInTheDocument()
  expect(fetcher.mock.calls.map(([url]) => url)).toEqual(['/api/logs/collaboration?project=demo&issue=840'])
  await user.click(within(rows[1]).getByRole('button', { name: '展开原文' }))
  expect(await within(rows[1]).findByText(/请复用已授权接口/)).toBeInTheDocument()
  expect(fetcher).toHaveBeenLastCalledWith('/api/logs/event?project=demo&issue=840&id=lead-to-api', expect.anything())

  await user.selectOptions(section.getByLabelText('运行'), section.getByRole('option', { name: 'run-old' }))
  expect(section.queryByText('完成读取接口')).not.toBeInTheDocument()
  expect(section.getByText(/原文未保留或不可读/)).toBeInTheDocument()
  expect(section.getByText(/api.*→.*ui.*9 次/)).toBeInTheDocument()
  expect(section.getByText(/旧归档不完整/)).toBeInTheDocument()
  await user.click(section.getByRole('button', { name: '展开原文' }))
  expect(await section.findByRole('alert')).toHaveTextContent(/可能已缺失或当前不可见/)
})

it('combines indexed facts with report evidence and keeps distinct delivery outcomes', async () => {
  fixtures()
  const user = userEvent.setup()
  render(<CollabView project="demo" issue="840" />)
  const section = within(await screen.findByRole('region', { name: '按运行和成员查看协作记录' }))
  await user.click(section.getByRole('button', { name: '加载更多协作记录' }))
  expect(await section.findByText('成员反馈')).toBeInTheDocument()
  expect(section.getByText('成果采纳')).toBeInTheDocument()
  expect(section.getByText('独立审查结论')).toBeInTheDocument()
  expect(section.getByText(/交付回执 ·.*交付完成/)).toBeInTheDocument()
  expect(section.getByText(/交付链 完成通知.*未构成回执/)).toBeInTheDocument()
  expect(section.getByText(/归档分段暂不可读/)).toBeInTheDocument()
  expect(section.queryByText(/operator|foreign|user →/)).not.toBeInTheDocument()
  expect(section.queryByText(/交付回执 · 合入/)).not.toBeInTheDocument()
  expect(screen.getByTestId('collab-timeline')).toBeInTheDocument()
  expect(screen.getByText('独立验收通过')).toBeInTheDocument()
})

it('keeps verified records on refresh failure and drops them when the project changes', async () => {
  let refresh: () => void = () => {}
  vi.stubGlobal('EventSource', class {
    constructor() {
      refresh = () => this.onmessage?.({ data: '{"type":"update"}' })
    }
    onmessage?: (event: { data: string }) => void
    close() {}
  })
  let calls = 0
  fixtures(() => {
    calls += 1
    if (calls === 1) return jsonResponse({ ...report, active_session: 'run-new' })
    if (calls === 2) return jsonResponse({}, 503)
    return jsonResponse({ project: 'other', issue: '840', members: [], review: { ready: false, rounds: [] } })
  })
  const user = userEvent.setup()
  const { rerender } = render(<CollabView project="demo" issue="840" />)
  const section = within(await screen.findByRole('region', { name: '按运行和成员查看协作记录' }))
  const row = section.getAllByRole('listitem')[1]
  await user.click(within(row).getByRole('button', { name: '展开原文' }))
  expect(await within(row).findByText(/请复用已授权接口/)).toBeInTheDocument()
  refresh()
  expect(await screen.findByText(/保留上次已读取的记录/, {}, { timeout: 3000 })).toBeInTheDocument()
  expect(within(row).getByText(/请复用已授权接口/)).toBeInTheDocument()
  rerender(<CollabView project="other" issue="840" />)
  expect(screen.queryByText(/请复用已授权接口/)).not.toBeInTheDocument()
  expect(await screen.findByText(/other #840/)).toBeInTheDocument()
  expect(screen.queryByText(/run-new/)).not.toBeInTheDocument()
})
