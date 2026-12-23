import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'
import { jsonResponse, makeConv, makeItem } from './test/helpers'

// Entry-side navigation and routing for the project storage page (issue
// #850): the workspace sidebar gains a 存储占用 entry that routes to
// OpsStorage through ProjectPage's existing lockedProject contract, while
// the system center keeps its own view. Only entry files are exercised.

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

function setup(opts?: { storageError?: Error }) {
  const calls: string[] = []
  const projects = ['alpha', 'beta']
  const conversations = projects.map((project) => makeConv({ id: project, project, issue_id: '42' }))
  const items = projects.map((project) => makeItem({ project, issue: { id: '42', title: project + ' 的任务', body: '' } }))
  const storage = {
    generated_at: '2026-07-13T10:00:00+08:00',
    total_bytes: 1024,
    total_state: 'measured',
    runners: [],
    deploy: null,
    git: {},
    trend: [],
    alerts: [],
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string) => {
      calls.push(path)
      const base = path.split('?')[0]
      if (base === '/api/projects') return jsonResponse({ projects, model_enabled: true, version: 'v1.0' })
      if (base === '/api/status')
        return jsonResponse({ projects: projects.map((name) => ({ name, base: name + '-branch' })) })
      if (base === '/api/items') return jsonResponse({ items })
      if (base === '/api/conversations') return jsonResponse({ conversations })
      if (base === '/api/issues/discussion') return jsonResponse({ messages: [] })
      const c = conversations.find((v) => base === '/api/conversations/' + v.id)
      if (c) return jsonResponse(c)
      if (base === '/api/storage') {
        if (opts?.storageError) throw opts.storageError
        return jsonResponse(storage)
      }
      throw new Error(path)
    }),
  )
  render(<App />)
  return { calls }
}

it('sidebar offers the project storage entry and routes to OpsStorage', async () => {
  const user = userEvent.setup()
  const { calls } = setup()
  await screen.findByLabelText('选择项目')
  const entry = screen.getByRole('button', { name: '存储占用' })
  await user.click(entry)
  await waitFor(() => {
    expect(calls.filter((p) => p === '/api/storage').length).toBeGreaterThan(0)
  })
  expect(screen.getByTestId('ops-storage')).toBeInTheDocument()
  expect(screen.getByRole('heading', { name: '存储与回收' })).toBeInTheDocument()
})

it('stays on the storage page across a project switch and reloads the current scope', async () => {
  const user = userEvent.setup()
  const { calls } = setup()
  await screen.findByLabelText('选择项目')
  await user.click(screen.getByRole('button', { name: '存储占用' }))
  await screen.findByTestId('ops-storage')
  const before = calls.filter((p) => p === '/api/storage').length
  const pick = screen.getByLabelText('选择项目')
  await user.selectOptions(pick, 'beta')
  expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
  expect(screen.getByTestId('ops-storage')).toBeInTheDocument()
  expect(screen.queryByText('alpha-branch')).toBeNull()
  await waitFor(() => {
    expect(calls.filter((p) => p === '/api/storage').length).toBeGreaterThan(before)
  })
})

it('keeps other project pages intact and labels the page scope', async () => {
  const user = userEvent.setup()
  const { calls } = setup()
  await screen.findByLabelText('选择项目')
  await user.click(screen.getByRole('button', { name: '模型用量' }))
  await waitFor(() => {
    expect(calls.some((p) => p.startsWith('/api/usage'))).toBe(true)
  })
  await user.click(screen.getByRole('button', { name: '存储占用' }))
  await screen.findByTestId('ops-storage')
  // Switching back to the work list still works after visiting storage.
  await user.click(screen.getByRole('button', { name: '工单列表' }))
  expect(await screen.findByText('#42 alpha 的任务')).toBeInTheDocument()
  expect(screen.queryByTestId('ops-storage')).toBeNull()
})

it('reports a storage read failure without presenting it as reclaimed data', async () => {
  const user = userEvent.setup()
  setup({ storageError: new Error('runner offline') })
  await screen.findByLabelText('选择项目')
  await user.click(screen.getByRole('button', { name: '存储占用' }))
  const section = await screen.findByTestId('ops-storage')
  await waitFor(() => {
    expect(section.textContent).toContain('存储视图加载失败')
  })
  // The failure is stated as a read failure, not as reclaimed space.
  expect(section.textContent).not.toContain('已释放')
  expect(section.textContent).toContain('可点击手动刷新重试')
})
