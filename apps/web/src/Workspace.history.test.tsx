import { afterEach, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Workspace from './components/Workspace'
import { flushInitialLoad, openFixtureButton, jsonResponse, makeConv, makeItem } from './test/helpers'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

it('finds unbound, bound and archived conversations through the current project’s full list', async () => {
  const newer = Array.from({ length: 5 }, (_, index) => makeConv({
    id: `newer-${index}`,
    messages: [{ at: '', role: 'user', text: `近期讨论 ${index}` }],
  }))
  const draft = makeConv({
    id: 'draft',
    messages: [
      { at: '', role: 'user', text: '便捷导出。' },
      { at: '', role: 'assistant', text: '支持 CSV_DOWNLOAD 选项' },
    ],
  })
  const bound = makeConv({ id: 'bound', issue_id: '42' })
  const archived = makeConv({ id: 'legacy-id', archived_at: '2024-12-01T12:00:00Z', updated_at: '2024-10-01T12:00:00Z' })
  const legacySummary = { ...archived, messages: null, drafts: null, confirms: null }
  const archivedDetail = {
    ...archived,
    messages: [{ at: '', role: 'user', text: '从归档读取的历史正文' }],
  }
  const beta = makeConv({ id: 'beta-bound', project: 'beta', issue_id: '42' })
  const demoItem = makeItem({ issue: { id: '42', title: 'Demo 绑定工单', body: '' } })
  const betaItem = makeItem({ project: 'beta', issue: { id: '42', title: 'Beta 绑定工单', body: '' } })
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['demo', 'beta'], model_enabled: false })
    if (path === '/api/status') return jsonResponse({ projects: [] })
    if (path === '/api/conversations') {
      return jsonResponse({ conversations: [...newer, draft, bound, legacySummary, beta] })
    }
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [demoItem] })
    if (path.startsWith('/api/items?project=beta')) return jsonResponse({ items: [betaItem] })
    if (path === '/api/conversations/draft') return jsonResponse(draft)
    if (path === '/api/conversations/bound') return jsonResponse(bound)
    if (path === '/api/conversations/beta-bound') return jsonResponse(beta)
    if (path === '/api/conversations/legacy-id') return jsonResponse(archivedDetail)
    if (path === '/api/issues/discussion?project=demo&issue=42') return jsonResponse({ item: demoItem, messages: [] })
    if (path === '/api/issues/discussion?project=beta&issue=42') return jsonResponse({ item: betaItem, messages: [] })
    throw new Error(`unexpected: ${path}`)
  })
  vi.stubGlobal('fetch', fetchMock)
  const user = userEvent.setup()
  render(<Workspace />)
  // Deterministic initial-load sync (act flush) + fixture-ready barrier;
  // see openFixtureButton in test/helpers.
  await openFixtureButton(/近期讨论 0/)
  const sidebar = screen.getByRole('complementary', { name: '会话列表' })
  expect(within(sidebar).queryByRole('button', { name: /便捷导出/ })).not.toBeInTheDocument()
  const openAll = () => user.click(within(sidebar).getByRole('button', { name: '全部会话' }))
  await openAll()
  const workspace = screen.getByTestId('workspace')
  const search = within(workspace).getByRole('searchbox', { name: '搜索会话' })
  await user.type(search, 'csv_download')
  await user.click(within(workspace).getByRole('button', { name: /便捷导出/ }))
  expect(await within(workspace).findByText('支持 CSV_DOWNLOAD 选项')).toBeInTheDocument()
  expect(within(sidebar).getByRole('button', { name: /便捷导出/ })).toHaveAttribute('aria-current', 'true')

  await user.click(within(sidebar).getByRole('button', { name: '新建需求' }))
  expect(within(sidebar).getByRole('button', { name: /便捷导出/ })).toHaveAttribute('aria-current', 'false')
  expect(within(sidebar).queryByText('当前会话')).not.toBeInTheDocument()

  await openAll()
  await user.type(within(workspace).getByRole('searchbox', { name: '搜索会话' }), 'legacy-id')
  expect(fetchMock).not.toHaveBeenCalledWith('/api/conversations/legacy-id', expect.anything())
  await user.click(within(workspace).getByRole('button', { name: /已归档/ }))
  expect(await within(workspace).findByText('从归档读取的历史正文')).toBeInTheDocument()

  await openAll()
  await user.type(within(workspace).getByRole('searchbox', { name: '搜索会话' }), '#42')
  expect(within(workspace).queryByRole('button', { name: /Beta 绑定工单/ })).not.toBeInTheDocument()
  await user.click(within(workspace).getByRole('button', { name: /Demo 绑定工单/ }))
  // #1145: the conversation stays pure intake; continue to the ticket page
  // through its read-only record.
  await user.click(await within(workspace).findByRole('button', { name: '关联工单 #42，查看工单' }))
  await waitFor(() => expect(fetchMock).toHaveBeenCalledWith('/api/issues/discussion?project=demo&issue=42', expect.anything()))

  await user.selectOptions(within(sidebar).getByLabelText('选择项目'), 'beta')
  const betaSide = screen.getByRole('complementary', { name: '会话列表' })
  await user.click(within(betaSide).getByRole('button', { name: '全部会话' }))
  const betaDesk = screen.getByTestId('workspace')
  expect(within(betaDesk).queryByRole('button', { name: /Demo 绑定工单/ })).not.toBeInTheDocument()
  await user.type(within(betaDesk).getByRole('searchbox', { name: '搜索会话' }), '#42')
  await user.click(await within(betaDesk).findByRole('button', { name: /Beta 绑定工单/ }))
  await user.click(await within(betaDesk).findByRole('button', { name: '关联工单 #42，查看工单' }))
  await waitFor(() => expect(fetchMock).toHaveBeenCalledWith('/api/issues/discussion?project=beta&issue=42', expect.anything()))
  await user.selectOptions(within(betaSide).getByLabelText('选择项目'), 'demo')
  const demoSide = screen.getByRole('complementary', { name: '会话列表' })
  expect(await within(demoSide).findByRole('button', { name: /便捷导出/ })).toHaveAttribute('aria-current', 'false')
  expect(within(demoSide).queryByRole('button', { name: /Beta 绑定工单/ })).not.toBeInTheDocument()

  fireEvent.keyDown(document, { key: 'k', ctrlKey: true })
  const issueSearch = screen.getByRole('searchbox', { name: '搜索当前项目工单' })
  await waitFor(() => expect(issueSearch).toHaveFocus())
  expect(screen.queryByRole('searchbox', { name: '搜索会话' })).not.toBeInTheDocument()
})

it('keeps the last readable history and identifies the affected project when refreshing fails', async () => {
  const saved = makeConv({ id: 'saved', messages: [{ at: '', role: 'user', text: '已载入的讨论' }] })
  let conversationsRead = 0
  vi.stubGlobal('fetch', vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['demo'] })
    if (path === '/api/status') return jsonResponse({ projects: [] })
    if (path.startsWith('/api/items?project=demo')) return jsonResponse({ items: [] })
    if (path === '/api/conversations/saved') return jsonResponse(saved)
    if (path === '/api/conversations') {
      conversationsRead++
      if (conversationsRead === 2) return new Response(null, { status: 503 })
      return jsonResponse({ conversations: [saved] })
    }
    throw new Error(`unexpected: ${path}`)
  }))
  const user = userEvent.setup()
  render(<Workspace />)
  await flushInitialLoad()
  await user.click(screen.getByRole('button', { name: '全部会话' }))
  const main = within(screen.getByTestId('workspace'))
  await main.findByRole('button', { name: /已载入的讨论/ })
  const refresh = main.getByRole('button', { name: '刷新' })
  await user.click(refresh)
  expect(await main.findByRole('alert')).toHaveTextContent('读取 demo 的会话列表失败')
  expect(main.getByRole('button', { name: /已载入的讨论/ })).toBeInTheDocument()
  await user.click(refresh)
  await waitFor(() => expect(main.queryByRole('alert')).not.toBeInTheDocument())
  await user.click(main.getByRole('button', { name: /已载入的讨论/ }))
  expect(await main.findByText('已载入的讨论')).toBeInTheDocument()
})
