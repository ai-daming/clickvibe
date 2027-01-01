import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import OpsArea from './components/ops/OpsArea'
import OpsOverview from './components/ops/OpsOverview'
import { itemStatusLabel, stallLine } from './components/ops/overviewModel'
import type { Item } from './api/types'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { itemsResponse, jsonResponse, makeConv, makeItem, projectsResponse } from './test/helpers'

// 工单总览 (issue #628): GET /api/items with no-store, project filter,
// status + redacted stall summaries, and the shared workspace jump
// (including the conversation-less development dialog).

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})


function renderOverview(overrides: Partial<Parameters<typeof OpsOverview>[0]> = {}) {
  const onOpenIssue = vi.fn()
  const onProjectChange = vi.fn()
  render(
    <OpsOverview
      projects={['demo', 'other']}
      project=""
      onProjectChange={onProjectChange}
      onOpenIssue={onOpenIssue}
      {...overrides}
    />,
  )
  return { onOpenIssue, onProjectChange }
}

describe('OpsOverview data and navigation', () => {
  it('fetches /api/items with no-store, shows statuses and jumps through onOpenIssue', async () => {
    const items = [
      makeItem({ issue: { id: '42', title: '登录页记住我', body: '' }, status: 'running' }),
      makeItem({ project: 'other', issue: { id: '7', title: '导出日志', body: '' }, status: 'approval' }),
    ]
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      if (path === '/api/items') return jsonResponse(itemsResponse(items))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const { onOpenIssue } = renderOverview()

    const card42 = await screen.findByTestId('ops-item-demo-42')
    expect(within(card42).getByText('进行中')).toBeInTheDocument()
    expect(within(card42).getByText('登录页记住我')).toBeInTheDocument()
    expect(within(card42).getByText('demo')).toBeInTheDocument()
    expect(within(card42).getByText('#42')).toBeInTheDocument()

    const card7 = screen.getByTestId('ops-item-other-7')
    expect(within(card7).getByText('待批准')).toBeInTheDocument()

    expect(fetchMock).toHaveBeenCalledWith(
      '/api/items',
      expect.objectContaining({ cache: 'no-store' }),
    )

    await user.click(card42)
    expect(onOpenIssue).toHaveBeenCalledWith('demo', '42')
    await user.click(card7)
    expect(onOpenIssue).toHaveBeenCalledWith('other', '7')
  })

  it('shows the empty state when the desk has no open items', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ items: [] })),
    )
    renderOverview()
    expect(await screen.findByText('暂无开放工单')).toBeInTheDocument()
  })

  it('filters by the shared project selection and refetches with no-store', async () => {
    const items = [
      makeItem({ project: 'demo', issue: { id: '42', title: 'demo 工单', body: '' } }),
      makeItem({ project: 'other', issue: { id: '7', title: 'other 工单', body: '' } }),
    ]
    const fetchMock = vi.fn(async (path: string, _init?: RequestInit) => {
      if (path.startsWith('/api/projects')) {
        return jsonResponse({ projects: ['demo', 'other'], model_enabled: true })
      }
      if (path.startsWith('/api/items')) return jsonResponse(itemsResponse(items))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    const onOpenIssue = vi.fn()
    render(<OpsArea onOpenIssue={onOpenIssue} />)

    expect(await screen.findByTestId('ops-item-demo-42')).toBeInTheDocument()
    const select = await screen.findByLabelText('项目筛选')
    await screen.findByRole('option', { name: 'other' })
    await user.selectOptions(select, 'other')

    expect(await screen.findByTestId('ops-item-other-7')).toBeInTheDocument()
    expect(screen.queryByTestId('ops-item-demo-42')).not.toBeInTheDocument()

    const itemCalls = fetchMock.mock.calls.filter(([path]) => String(path).startsWith('/api/items'))
    expect(itemCalls.length).toBeGreaterThanOrEqual(2)
    expect(itemCalls[itemCalls.length - 1]?.[0]).toBe('/api/items?project=other')
    for (const [, init] of itemCalls) {
      expect((init as RequestInit | undefined)?.cache).toBe('no-store')
    }
  })

  it('refreshes manually and keeps last items visible when a refresh fails', async () => {
    let call = 0
    const fetchMock = vi.fn(async () => {
      call++
      if (call === 1) {
        return jsonResponse(
          itemsResponse([
            makeItem({ issue: { id: '42', title: '第一次读取', body: '' }, status: 'running' }),
          ]),
        )
      }
      return jsonResponse({ error: 'server secret internal detail' }, 500)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    renderOverview()

    expect(await screen.findByText('第一次读取')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '刷新' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('服务出现内部错误，请稍后重试')
    expect(screen.getByText('第一次读取')).toBeInTheDocument()
    expect(document.body.textContent).not.toContain('server secret internal detail')
  })
})

describe('OpsOverview status and redacted stall summaries', () => {
  it('renders status badges and each stalled state with authoritative/placeholder summaries', async () => {
    const items: Item[] = [
      makeItem({ issue: { id: '1', title: '阻塞', body: '' }, status: 'blocked', detail: '等待依赖 #602 完成，暂不领取' }),
      makeItem({ issue: { id: '2', title: '暂停', body: '' }, status: 'paused', detail: '已暂停：CI 修复轮次达上限' }),
      makeItem({ issue: { id: '3', title: '批准', body: '' }, status: 'approval', detail: '等待批准合并 PR' }),
      // #1006/F1: a card that says 等待你答复 carries a verified question body.
      makeItem({ issue: { id: '4', title: '等待', body: '' }, status: 'needs_input', question_id: 'q-1', detail: '', result: { kind: 'needs_input', question: '采用哪个方案？', wait_id: 'q-1' } }),
      makeItem({ issue: { id: '5', title: '旧响应', body: '' }, status: 'blocked', detail: '' }),
      makeItem({ issue: { id: '6', title: '运行', body: '' }, status: 'running', detail: '不应出现在列表摘要' }),
      // #1006/F1: card 7 is a handback without a verified question — a 待确认
      // human decision whose folded detail is the shown summary.
      makeItem({ issue: { id: '7', title: '空白', body: '' }, status: 'needs_input', question_id: 'q-7', detail: '多  \n 行\t空白折叠' }),
      makeItem({ issue: { id: '8', title: '超长', body: '' }, status: 'blocked', detail: '长'.repeat(200) }),
    ]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(itemsResponse(items))))
    renderOverview()

    const card1 = await screen.findByTestId('ops-item-demo-1')
    expect(within(card1).getByText('受阻')).toBeInTheDocument()
    expect(within(card1).getByText('等待依赖 #602 完成，暂不领取')).toBeInTheDocument()

    expect(within(screen.getByTestId('ops-item-demo-2')).getByText('已暂停：CI 修复轮次达上限')).toBeInTheDocument()
    expect(within(screen.getByTestId('ops-item-demo-3')).getByText('等待批准合并 PR')).toBeInTheDocument()

    const card4 = screen.getByTestId('ops-item-demo-4')
    expect(within(card4).getByText('等待你答复')).toBeInTheDocument()
    expect(within(card4).getByText('Lead 正在等待你的答复，请点开工单处理')).toBeInTheDocument()

    // #1006/F1: a hold-identity question_id without a verified body is a
    // 待确认 human decision, not a reply request.
    const card7 = screen.getByTestId('ops-item-demo-7')
    expect(within(card7).getByText('待确认')).toBeInTheDocument()
    expect(within(card7).getByText('多 行 空白折叠')).toBeInTheDocument()

    expect(within(screen.getByTestId('ops-item-demo-5')).getByText('等待依赖或项目条件满足，暂不领取')).toBeInTheDocument()

    const card6 = screen.getByTestId('ops-item-demo-6')
    expect(within(card6).getByText('进行中')).toBeInTheDocument()
    expect(within(card6).queryByText('不应出现在列表摘要')).not.toBeInTheDocument()

    expect(within(card7).getByText('多 行 空白折叠')).toBeInTheDocument()

    const card8 = screen.getByTestId('ops-item-demo-8')
    const long = within(card8).getByText('长'.repeat(160) + '…')
    expect(long.textContent).toHaveLength(161)
  })

  it('exposes next retry/check time locally and keeps legacy responses safe', () => {
    const local = new Date('2026-12-22T06:05:09Z').toLocaleString('zh-CN', { hour12: false })
    const fault: Item = makeItem({
      status: 'blocked',
      wait_kind: 'remote',
      wait_next: '2026-12-22T06:05:09Z',
      detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503',
    })
    const checks: Item = makeItem({
      status: 'blocked',
      wait_kind: 'checks',
      wait_next: '2026-12-22T06:05:09Z',
      detail: '正在等待 CI 检查完成，通过后自动合入，无需人工介入（已查询 1 次）：必需检查尚未上报',
    })
    const legacy: Item = makeItem({
      status: 'blocked',
      wait_kind: 'remote',
      detail: '外部服务暂时不可用，正在自动退避重试，暂无需人工介入（第 2 次）：HTTP 503',
    })
    const invalid: Item = makeItem({
      status: 'blocked',
      wait_kind: 'remote',
      wait_next: 'not-a-time',
      detail: '外部服务暂时不可用',
    })

    expect(itemStatusLabel(fault)).toBe('等待重试')
    expect(itemStatusLabel(checks)).toBe('等待 CI')
    expect(stallLine(fault)).toContain('下次重试：' + local)
    expect(stallLine(fault)).not.toMatch(/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/)
    expect(stallLine(checks)).toContain('下次查询：' + local)
    expect(stallLine(checks)).not.toContain('复检')
    expect(stallLine(legacy)).toBe(legacy.detail)
    const legacyChecks: Item = makeItem({
      status: 'blocked',
      wait_kind: 'checks',
      detail: '正在等待 CI 检查完成，通过后自动合入，无需人工介入（第 2 次复检）：必需检查尚未上报',
    })
    expect(stallLine(legacyChecks)).toBe(legacyChecks.detail)
    expect(stallLine(invalid)).toBe('外部服务暂时不可用')

    // Long diagnostics reserve room so the structured suffix is never cut.
    const long: Item = makeItem({
      status: 'blocked',
      wait_kind: 'remote',
      wait_next: '2026-12-22T06:05:09Z',
      detail: '长'.repeat(200),
    })
    const line = stallLine(long)
    expect(line.endsWith('下次重试：' + local)).toBe(true)
    expect(line).toHaveLength(160)
  })

  it('escapes item text instead of injecting HTML', async () => {
    const items = [
      makeItem({
        issue: { id: '9', title: '<img src=x onerror=alert(1)>', body: '' },
        status: 'blocked',
        detail: '<script>alert(1)</script>',
      }),
    ]
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(itemsResponse(items))))
    renderOverview()
    const card = await screen.findByTestId('ops-item-demo-9')
    expect(within(card).getByText('<img src=x onerror=alert(1)>')).toBeInTheDocument()
    expect(within(card).getByText('<script>alert(1)</script>')).toBeInTheDocument()
    expect(card.querySelector('img')).toBeNull()
    expect(card.querySelector('script')).toBeNull()
  })
})

describe('OpsOverview failure paths', () => {
  it('shows a redacted alert on server failure without leaking the response body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ error: 'token=secret-internal-diagnostic' }, 503)),
    )
    renderOverview()
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(document.body.textContent).not.toContain('secret-internal-diagnostic')
    expect(screen.queryByText('暂无开放工单')).not.toBeInTheDocument()
  })

  it('shows a redacted alert when the network is unavailable', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new Error('ECONNREFUSED secret path /internal')
      }),
    )
    renderOverview()
    expect(await screen.findByRole('alert')).toHaveTextContent('网络异常，请检查网络连接后重试')
    expect(document.body.textContent).not.toContain('secret path')
  })
})

describe('OpsOverview jumps into the requirement workspace', () => {
  it('opens an existing conversation for the clicked project+issue', async () => {
    const item = makeItem({ issue: { id: '42', title: '已建会话工单', body: '' }, status: 'running' })
    const conv = makeConv({
      id: 'c42',
      project: 'demo',
      issue_id: '42',
      messages: [{ at: '', role: 'user', text: '工单42的会话内容' }],
    })
    const fetchMock = vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (url.startsWith('/api/items')) return jsonResponse(itemsResponse([item]))
      if (url === '/api/conversations') return jsonResponse({ conversations: [conv] })
      if (url.startsWith('/api/conversations/c42')) return jsonResponse(conv)
      // #1145: the jump lands on the exact (project, issue) standalone
      // ticket work page, which reads the discussion.
      if (url.startsWith('/api/issues/discussion')) {
        return jsonResponse({ ...conv, messages: conv.messages })
      }
      throw new Error('unexpected fetch: ' + url)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<App />)

    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    await user.click(await screen.findByTestId('ops-item-demo-42'))

    expect(await screen.findByText('工单42的会话内容')).toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining('/api/issues/discussion?project=demo&issue=42'),
      expect.anything(),
    )
  })

  it('opens the development dialog when the clicked issue has no related session', async () => {
    const item = makeItem({ issue: { id: '99', title: '无会话工单', body: '' }, status: 'needs_input' })
    const fetchMock = vi.fn(async (path: string) => {
      const url = String(path)
      if (url.startsWith('/api/projects')) return jsonResponse(projectsResponse())
      if (url.startsWith('/api/items')) return jsonResponse(itemsResponse([item]))
      if (url === '/api/conversations') return jsonResponse({ conversations: [] })
      if (url.startsWith('/api/issues/discussion?project=demo&issue=99')) {
        return jsonResponse({
          id: '',
          project: 'demo',
          issue_id: '99',
          messages: [
            { at: '2025-01-01T01:00:00Z', role: 'user', text: '补充开发说明' },
            { at: '2025-01-01T02:00:00Z', role: 'lead', text: 'Lead 提问：是否兼容旧接口？' },
          ],
          item: makeItem({ issue: { id: '99', title: '无会话工单', body: '' }, status: 'needs_input' }),
        })
      }
      throw new Error('unexpected fetch: ' + url)
    })
    vi.stubGlobal('fetch', fetchMock)
    const user = userEvent.setup()
    render(<App />)

    await user.click(screen.getByRole('tab', { name: '系统与管理' }))
    await user.click(await screen.findByTestId('ops-item-demo-99'))

    // #953: the plain Lead reply reads back in the detail comments as well
    // as the underlying view, so the same confirmed text may render twice.
    expect((await screen.findAllByText('Lead 提问：是否兼容旧接口？')).length).toBeGreaterThan(0)
    expect(screen.getByLabelText('需求讨论输入框')).toBeInTheDocument()
    expect(screen.getByTestId('canvas-issue')).toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledWith(
      expect.stringContaining('/api/issues/discussion?project=demo&issue=99'),
      expect.anything(),
    )
  })
})
