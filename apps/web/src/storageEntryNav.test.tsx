import { afterEach, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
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

const mib = 1024 * 1024
const storageAt = '2026-07-13T10:00:00+08:00'
const issueScope = (project: string) => ({ source: 'server', project, issue: '42' })

function cleanup(project: string, batch: string, bytes: number, target: string) {
  return {
    batch,
    scope: 'server_artifact',
    project,
    issue: '42',
    at: storageAt,
    state: 'completed',
    entries: [
      {
        scope: 'server_artifact',
        owner: `${project}#42`,
        target,
        reason: 'temporary_expired',
        reclaimable: true,
        eligible_at: storageAt,
        estimated_bytes: bytes,
        estimated_allocated_bytes: bytes,
        released_bytes: bytes,
        released_allocated_bytes: bytes,
      },
    ],
    estimated_bytes: bytes,
    estimated_allocated_bytes: bytes,
    released_bytes: bytes,
    released_allocated_bytes: bytes,
  }
}

function setup(opts?: { storageError?: Error }) {
  const calls: string[] = []
  const projects = ['alpha', 'beta']
  const conversations = projects.map((project) => makeConv({ id: project, project, issue_id: '42' }))
  const items = projects.map((project) => makeItem({ project, issue: { id: '42', title: project + ' 的任务', body: '' } }))
  const storage = {
    generated_at: storageAt,
    total_bytes: 64 * mib,
    total_state: 'measured',
    runners: [],
    deploy: null,
    git: {},
    trend: [],
    alerts: [],
    inventory: {
      at: storageAt,
      stale: false,
      truncated: false,
      groups: [
        { scope: issueScope('alpha'), kind: 'issue_archive', allocated_bytes: 3 * mib },
        { scope: issueScope('beta'), kind: 'issue_archive', allocated_bytes: 7 * mib },
        // Same global shared cache on every scope: never attributed to a project.
        { scope: { source: 'runner-1' }, kind: 'cache', allocated_bytes: 20 * mib },
      ],
      entries: [
        {
          scope: issueScope('alpha'), kind: 'issue_archive', retention: 'permanent',
          reason: 'archived_issue_evidence', logical_bytes: 4 * mib, stored_bytes: 3 * mib,
          allocated_bytes: 3 * mib,
        },
        {
          scope: issueScope('beta'), kind: 'issue_archive', retention: 'permanent',
          reason: 'archived_issue_evidence', logical_bytes: 8 * mib, stored_bytes: 7 * mib,
          allocated_bytes: 7 * mib,
        },
        {
          scope: { source: 'runner-1' }, kind: 'cache', retention: 'rebuildable',
          reason: 'runner_git_cache', logical_bytes: null, stored_bytes: 20 * mib,
          allocated_bytes: 20 * mib,
        },
      ],
    },
    retention: {
      at: storageAt,
      batches: [
        cleanup('alpha', 'cleanup-alpha', 512 * 1024, 'expired-alpha'),
        cleanup('beta', 'cleanup-beta', 2 * mib, 'expired-beta'),
      ],
      runs: [
        cleanup('alpha', 'run-alpha', 512 * 1024, 'released-alpha'),
        cleanup('beta', 'run-beta', 2 * mib, 'released-beta'),
      ],
    },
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
  expect(screen.getByRole('heading', { name: '存储与回收 · alpha' })).toBeInTheDocument()
})

it('stays on the storage page across a project switch and reloads the current scope', async () => {
  const user = userEvent.setup()
  const { calls } = setup()
  await screen.findByLabelText('选择项目')
  await user.click(screen.getByRole('button', { name: '存储占用' }))
  await screen.findByTestId('ops-storage')
  const before = calls.filter((p) => p === '/api/storage').length

  // alpha scope: only alpha's #42 occupancy counts. beta #42 and the
  // global shared cache group (20 MiB) stay out of alpha's usage/details.
  expect(screen.getByRole('heading', { name: '存储与回收 · alpha' })).toBeInTheDocument()
  expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('项目 alpha')
  expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('共享缓存占用不计入项目')
  expect(screen.getByTestId('storage-project-total')).toHaveTextContent('3 MiB')
  expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('7 MiB')
  expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('20 MiB')
  const inventory = await screen.findByRole('region', { name: '当前项目占用明细' })
  expect(within(inventory).getByRole('heading', { name: '当前项目占用明细' })).toBeInTheDocument()
  expect(inventory).toHaveTextContent('仅显示可核实归属到项目 alpha 的占用')
  expect(inventory).toHaveTextContent('共享缓存、系统占用等无项目归属的数据不归入单个项目')
  expect(inventory).not.toHaveTextContent('已按项目 alpha 筛选')
  expect(within(inventory).queryByLabelText('项目')).toBeNull()
  expect(within(inventory).queryByRole('combobox', { name: '项目' })).toBeNull()
  expect(within(inventory).queryByText('全部项目')).toBeNull()
  const alphaGroups = within(inventory).getByRole('table', { name: '分组实占' })
  expect(alphaGroups).toHaveTextContent('Server 本机 · alpha #42')
  expect(alphaGroups).not.toHaveTextContent('beta')
  expect(alphaGroups).not.toHaveTextContent('runner-1')
  expect(alphaGroups).not.toHaveTextContent('20 MiB')
  expect(alphaGroups).not.toHaveTextContent('缓存')
  const alphaEntries = within(inventory).getByRole('table', { name: '最大工单及其他占用明细' })
  expect(alphaEntries).toHaveTextContent('Server 本机 · alpha #42')
  expect(alphaEntries).toHaveTextContent('4 MiB')
  expect(alphaEntries).not.toHaveTextContent('beta')
  expect(alphaEntries).not.toHaveTextContent('runner-1')
  expect(alphaEntries).not.toHaveTextContent('20 MiB')
  expect(alphaEntries).not.toHaveTextContent('缓存')
  expect(within(alphaEntries).getByRole('button', { name: '打开 alpha #42' })).toBeInTheDocument()
  expect(within(alphaEntries).queryByRole('button', { name: '打开 beta #42' })).toBeNull()
  const alphaPreview = within(screen.getByRole('region', { name: '清理预览' }))
  expect(alphaPreview.getByRole('article', { name: '清理预览批次 cleanup-alpha' })).toHaveTextContent('alpha #42')
  expect(alphaPreview.queryByRole('article', { name: '清理预览批次 cleanup-beta' })).toBeNull()
  const alphaRuns = within(screen.getByRole('region', { name: '清理执行记录' }))
  expect(alphaRuns.getByRole('article', { name: '清理执行批次 run-alpha' })).toHaveTextContent('批次 run-alpha')
  expect(alphaRuns.queryByRole('article', { name: '清理执行批次 run-beta' })).toBeNull()
  expect(screen.queryByTestId('storage-trend')).toBeNull()
  expect(screen.queryByTestId('storage-reclaim')).toBeNull()
  expect(screen.queryByRole('region', { name: '本机日志预算' })).toBeNull()

  const pick = screen.getByLabelText('选择项目')
  await user.selectOptions(pick, 'beta')
  expect(screen.getByLabelText('选择项目')).toHaveValue('beta')
  expect(screen.getByTestId('ops-storage')).toBeInTheDocument()
  expect(screen.queryByText('alpha-branch')).toBeNull()
  await waitFor(() => {
    expect(calls.filter((p) => p === '/api/storage').length).toBeGreaterThan(before)
  })

  // Switch to beta: title, attributable usage, entries and reclaim records
  // all re-scope to beta #42 and still exclude alpha #42 and shared cache.
  await waitFor(() => {
    expect(screen.getByRole('heading', { name: '存储与回收 · beta' })).toBeInTheDocument()
  })
  await waitFor(() => {
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('7 MiB')
  })
  expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('项目 beta')
  expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('3 MiB')
  expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('20 MiB')
  const betaInventory = screen.getByRole('region', { name: '当前项目占用明细' })
  expect(betaInventory).toHaveTextContent('仅显示可核实归属到项目 beta 的占用')
  expect(within(betaInventory).queryByLabelText('项目')).toBeNull()
  expect(within(betaInventory).queryByText('全部项目')).toBeNull()
  const betaGroups = within(betaInventory).getByRole('table', { name: '分组实占' })
  expect(betaGroups).toHaveTextContent('Server 本机 · beta #42')
  expect(betaGroups).not.toHaveTextContent('alpha')
  expect(betaGroups).not.toHaveTextContent('runner-1')
  expect(betaGroups).not.toHaveTextContent('20 MiB')
  expect(betaGroups).not.toHaveTextContent('缓存')
  const betaEntries = within(betaInventory).getByRole('table', { name: '最大工单及其他占用明细' })
  expect(betaEntries).toHaveTextContent('Server 本机 · beta #42')
  expect(betaEntries).toHaveTextContent('8 MiB')
  expect(betaEntries).not.toHaveTextContent('alpha')
  expect(betaEntries).not.toHaveTextContent('4 MiB')
  expect(betaEntries).not.toHaveTextContent('runner-1')
  expect(betaEntries).not.toHaveTextContent('20 MiB')
  expect(betaEntries).not.toHaveTextContent('缓存')
  expect(within(betaEntries).getByRole('button', { name: '打开 beta #42' })).toBeInTheDocument()
  expect(within(betaEntries).queryByRole('button', { name: '打开 alpha #42' })).toBeNull()
  const betaPreview = within(screen.getByRole('region', { name: '清理预览' }))
  expect(betaPreview.getByRole('article', { name: '清理预览批次 cleanup-beta' })).toHaveTextContent('beta #42')
  expect(betaPreview.queryByRole('article', { name: '清理预览批次 cleanup-alpha' })).toBeNull()
  const betaRuns = within(screen.getByRole('region', { name: '清理执行记录' }))
  expect(betaRuns.getByRole('article', { name: '清理执行批次 run-beta' })).toHaveTextContent('批次 run-beta')
  expect(betaRuns.queryByRole('article', { name: '清理执行批次 run-alpha' })).toBeNull()
  expect(screen.queryByTestId('storage-trend')).toBeNull()
  expect(screen.queryByTestId('storage-reclaim')).toBeNull()
  expect(screen.queryByRole('region', { name: '本机日志预算' })).toBeNull()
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
