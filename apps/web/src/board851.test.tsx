import { afterEach, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { resetPendingWritesForTest } from './components/intakeOperation'
import { jsonResponse, makeItem } from './test/helpers'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
  resetPendingWritesForTest()
})

it('returns from a verified board source to the submitted search and member view', async () => {
  const user = userEvent.setup()
  const item = makeItem({ project: 'beta', issue: { id: '42', title: 'beta 的任务', body: '' } })
  const posts = [
    { id: 'b', agent: 'board-agent', role: 'worker', project: 'beta', issue: '42', text: '部署结果' },
    { id: 'a', agent: 'other-agent', role: 'worker', project: 'alpha', issue: '42', text: '部署进展' },
  ]
  const fetchMock = vi.fn(async (path: string) => {
    if (path === '/api/projects') return jsonResponse({ projects: ['alpha', 'beta'], model_enabled: true })
    if (path === '/api/status') return jsonResponse({ projects: [] })
    if (path.startsWith('/api/items')) return jsonResponse({ items: [] })
    if (path === '/api/conversations') return jsonResponse({ conversations: [] })
    if (path.startsWith('/api/posts')) return jsonResponse({ posts })
    if (path.startsWith('/api/board-reads')) return jsonResponse({ reads: [] })
    if (path === '/api/issues/discussion?project=beta&issue=42') {
      return jsonResponse({ project: 'beta', issue_id: '42', item, messages: [] })
    }
    return jsonResponse({}, 404)
  })
  vi.stubGlobal('fetch', fetchMock)
  render(<App />)

  await user.click(screen.getByRole('tab', { name: '系统中心' }))
  await user.click(screen.getByRole('tab', { name: 'Agent 留言板' }))
  await user.selectOptions(await screen.findByLabelText('来源项目'), 'beta')
  const search = screen.getByRole('searchbox', { name: '留言关键词' })
  await user.type(search, '部署')
  await user.click(screen.getByRole('button', { name: '检索' }))
  await user.click(screen.getByRole('button', { name: '成员' }))
  await user.click(await screen.findByRole('button', { name: /board-agent/ }))
  await user.type(search, '未提交')
  await user.click(await screen.findByRole('button', { name: 'beta#42' }))
  expect(await screen.findByRole('heading', { name: '#42 beta 的任务' })).toBeVisible()
  expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
  expect(screen.getByLabelText('需求讨论输入框')).toBeVisible()

  fetchMock.mockClear()
  await user.click(screen.getByRole('tab', { name: '系统中心' }))
  expect(await screen.findByText('部署结果')).toBeVisible()
  expect(screen.queryByText('部署进展')).toBeNull()
  expect(screen.getByLabelText('来源项目')).toHaveValue('beta')
  expect(screen.getByRole('searchbox', { name: '留言关键词' })).toHaveValue('部署')
  expect(screen.getByRole('button', { name: '成员' })).toHaveAttribute('aria-pressed', 'true')
  expect(screen.getByRole('button', { name: /board-agent/ })).toHaveAttribute('aria-pressed', 'true')
  expect(fetchMock.mock.calls.map(([path]) => path).filter((path) => path.startsWith('/api/posts'))).toEqual([
    '/api/posts?q=' + encodeURIComponent('部署'),
  ])
})
