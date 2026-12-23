import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsStorage from './OpsStorage'
import { jsonResponse } from '../../test/helpers'
import type { StorageResponse } from '../../api/types'
import { detailedStorage } from './storageFixture'

// 存储与回收 view tests (issue #628): GET /api/storage with no-store,
// 30s auto refresh + manual refresh, growth trend, reclaim records and
// always-visible capacity alerts. A failed refresh keeps the previously
// rendered alerts on screen and surfaces only a redacted error.

function storageResponse(patch: Partial<StorageResponse> = {}): StorageResponse {
  return {
    generated_at: '2025-06-02T10:00:00+08:00',
    total_bytes: 12 * 1024 * 1024 * 1024,
    total_state: 'measured',
    runners: [
      {
        id: 'runner-1',
        at: '2025-06-02T09:50:00+08:00',
        stale: false,
        admin_bytes: 4 * 1024 * 1024 * 1024,
        admin_state: 'measured',
        workspaces: [],
        disk: {
          state: 'measured',
          total_bytes: 100 * 1024 * 1024 * 1024,
          free_bytes: 20 * 1024 * 1024 * 1024,
          inodes_total: 1000,
          inodes_free: 100,
        },
        consecutive_failures: 0,
        last_reclaim_at: '2025-06-01T22:00:00+08:00',
        freed_bytes: 512 * 1024 * 1024,
        truncated: false,
      },
    ],
    deploy: {
      at: '2025-06-01T21:00:00+08:00',
      freed_bytes: 100 * 1024 * 1024,
      reclaimable_bytes: null,
      consecutive_failures: 0,
      reason: 'ok',
      stale: false,
    },
    git: {
      clickvibe: {
        at: '2025-06-01T20:00:00+08:00',
        freed_bytes: 64 * 1024 * 1024,
        reclaimable_bytes: null,
        consecutive_failures: 1,
        reason: 'branch advanced',
        stale: false,
      },
    },
    trend: [
      {
        at: '2025-06-01T10:00:00+08:00',
        total_bytes: 10 * 1024 * 1024 * 1024,
        admin_bytes: 3 * 1024 * 1024 * 1024,
        build_cache_bytes: 1 * 1024 * 1024 * 1024,
        disk_used_pct: 70,
        inode_used_pct: 30,
      },
      {
        at: '2025-06-02T09:00:00+08:00',
        total_bytes: 11 * 1024 * 1024 * 1024,
        admin_bytes: 4 * 1024 * 1024 * 1024,
        build_cache_bytes: null,
        cache_state: 'unknown',
        disk_used_pct: 80,
        inode_used_pct: 40,
        disk_state: 'measured',
        inode_state: 'measured',
      },
    ],
    alerts: [
      {
        kind: 'disk',
        label: 'runner-1',
        detail: 'measured usage 80% over 80%',
      },
    ],
    notes: [],
    ...patch,
  }
}

function stubFetch(routes: Record<string, () => Response>) {
  return vi.fn(async (path: string, init?: RequestInit) => {
    const key = path.split('?')[0]
    if (!(key in routes)) throw new Error('unexpected fetch: ' + path)
    expect(init?.cache).toBe('no-store')
    const make = routes[key]
    return make()
  })
}

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('OpsStorage', () => {
  it('fetches /api/storage with no-store and renders trend, reclaim records and alerts', async () => {
    const fetchMock = stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)

    // Capacity alerts are prominent and visible (role="alert").
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('整盘空间或 inode 使用率超过 80%')
    expect(alert).toHaveTextContent('runner-1')

    // Growth trend: calendar-day grouping, unknown build cache stays 未知.
    const trend = screen.getByTestId('storage-trend')
    expect(screen.getByRole('region', { name: '本机日志预算' })).toHaveTextContent('接口未提供')
    expect(screen.getByRole('region', { name: '系统与回收历史' })).toHaveTextContent('接口未提供')
    expect(trend).toHaveTextContent('总量 11 GiB')
    expect(trend).toHaveTextContent('构建缓存 未知')
    expect(trend).toHaveTextContent('磁盘 80%')
    expect(trend).toHaveTextContent('Server 与各 Runner 运行目录加去重共享缓存')
    expect(trend).toHaveTextContent('各 Runner 中的最大使用率')
    expect(screen.getByTestId('storage-inventory-source')).toHaveTextContent('目录清单由 Server 采集')

    // Reclaim records: deploy fact and git fact, redacted reason mapping.
    const reclaim = screen.getByTestId('storage-reclaim')
    expect(reclaim).toHaveTextContent('部署回收（release-gc）最近一轮')
    expect(reclaim).toHaveTextContent('实际释放 100 MiB')
    expect(reclaim).toHaveTextContent('Git 维护回收 clickvibe')
    expect(reclaim).toHaveTextContent('连续失败 1 次')
    expect(reclaim).toHaveTextContent('分支已推进（branch advanced）')

    // Runner detail.
    expect(screen.getByTestId('ops-storage')).toHaveTextContent('Runner runner-1')
    expect(screen.getByTestId('ops-storage')).toHaveTextContent('最近回收')
  })

  it('shows a redacted error and no data when the first load fails', async () => {
    vi.stubGlobal(
      'fetch',
      stubFetch({ '/api/storage': () => jsonResponse({ error: 'boom' }, 500) }),
    )
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    const alert = await screen.findByRole('alert')
    // Local readable wording only; the server body never reaches the UI.
    expect(alert).toHaveTextContent('存储视图加载失败')
    expect(alert).toHaveTextContent('内部错误')
    expect(alert).not.toHaveTextContent('boom')
    expect(screen.queryByTestId('storage-alerts')).not.toBeInTheDocument()
  })

  it('keeps previously rendered alerts when a later refresh fails', async () => {
    let fail = false
    vi.stubGlobal(
      'fetch',
      stubFetch({
        '/api/storage': () =>
          fail ? jsonResponse({ error: 'boom' }, 500) : jsonResponse(storageResponse()),
      }),
    )
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)

    await screen.findByRole('alert')
    expect(screen.getByTestId('storage-alerts')).toBeInTheDocument()

    fail = true
    await userEvent.setup().click(screen.getByRole('button', { name: '手动刷新' }))
    await waitFor(() => {
      expect(screen.getAllByRole('alert').length).toBeGreaterThanOrEqual(2)
    })
    // The old alerts survive the failed refresh.
    expect(screen.getByTestId('storage-alerts')).toBeInTheDocument()
    expect(screen.getByTestId('storage-alerts')).toHaveTextContent(
      '整盘空间或 inode 使用率超过 80%',
    )
    // The data sections are still on screen.
    expect(screen.getByTestId('storage-trend')).toBeInTheDocument()
    expect(screen.getByTestId('storage-reclaim')).toBeInTheDocument()
  })

  it('auto refreshes every 30 seconds', async () => {
    vi.useFakeTimers()
    const fetchMock = stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    await act(() => vi.advanceTimersByTimeAsync(0))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await act(() => vi.advanceTimersByTimeAsync(29_999))
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await act(() => vi.advanceTimersByTimeAsync(1))
    expect(fetchMock).toHaveBeenCalledTimes(2)
    await act(() => vi.advanceTimersByTimeAsync(30_000))
    expect(fetchMock).toHaveBeenCalledTimes(3)
  })

  it('manual refresh re-fetches immediately', async () => {
    const fetchMock = stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    await screen.findByRole('alert')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await userEvent.setup().click(screen.getByRole('button', { name: '手动刷新' }))
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2))
  })

  it('stops refreshing after unmount', async () => {
    vi.useFakeTimers()
    const fetchMock = stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) })
    vi.stubGlobal('fetch', fetchMock)
    const { unmount } = render(
      <OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await act(() => vi.advanceTimersByTimeAsync(0))
    unmount()
    await vi.advanceTimersByTimeAsync(120_000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})

describe('OpsStorage detailed storage contract', () => {
  function renderDetailed() {
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(storageResponse(detailedStorage)) }))
    const props = {
      projects: ['demo', 'other'], onProjectChange: vi.fn(), onOpenIssue: vi.fn(),
    }
    return { props, ...render(<OpsStorage {...props} project="" />) }
  }

  it('compares group totals and largest entries and filters them by project and type', async () => {
    const { props, rerender } = renderDetailed()
    const inventory = await screen.findByRole('region', { name: '按项目和类型查看占用' })
    expect(inventory).toHaveTextContent('采集已过期')
    expect(inventory).toHaveTextContent('截断')
    expect(within(inventory).getByRole('table', { name: '分组实占' })).toHaveTextContent('1 GiB')
    expect(inventory).toHaveTextContent('−1.5 KiB/天')
    expect(inventory).toHaveTextContent('+2 GiB/天')
    const entries = within(inventory).getByRole('table', { name: '最大工单及其他占用明细' })
    for (const value of ['1 KiB', '576 B', '4 KiB', '永久保留', '限期保留', '可重建', '到期日',
      '待补送 0 条', '待补送未知', '0 B', '未知', '已归档的工单证据', '写入或处理中间数据']) {
      expect(entries).toHaveTextContent(value)
    }
    const user = userEvent.setup()
    await user.selectOptions(within(inventory).getByLabelText('项目'), 'demo')
    expect(props.onProjectChange).toHaveBeenCalledWith('demo')
    rerender(<OpsStorage {...props} project="demo" />)
    expect(entries).not.toHaveTextContent('other')
    await user.selectOptions(within(inventory).getByLabelText('留存原因'), 'rolling_storage_samples')
    expect(entries).not.toHaveTextContent('工单日志归档')
    expect(entries).not.toHaveTextContent('写入或处理中间数据')
    expect(within(inventory).getByRole('table', { name: '分组实占' })).toHaveTextContent('1 GiB')
    await user.selectOptions(within(inventory).getByLabelText('存储类型'), 'issue_archive')
    expect(entries).not.toHaveTextContent('临时副本')
    await user.click(within(entries).getByRole('button', { name: '打开 demo #643' }))
    expect(props.onOpenIssue).toHaveBeenCalledWith('demo', '643')
  })

  it('keeps budget and pressure separate and locates preview, history and actual cleanup facts', async () => {
    renderDetailed()
    const alerts = await screen.findByTestId('storage-alerts')
    const budget = screen.getByRole('region', { name: '本机日志预算' })
    for (const value of ['100 GiB', '实占未知', '触线时间未知', '样本不足', '整机磁盘余量']) {
      expect(budget).toHaveTextContent(value)
    }
    const failures = screen.getByRole('region', { name: '当前异常与安全处置' })
    for (const value of ['磁盘空间紧张', 'inode 紧张', '核查采集权限', '待补送 2 条',
      '写入受阻', '唯一原件', 'demo #643']) {
      expect(failures).toHaveTextContent(value)
    }
    const user = userEvent.setup()
    await user.click(within(alerts).getByRole('button', { name: '查看清理预览' }))
    const preview = screen.getByRole('region', { name: '清理预览' })
    expect(preview).toHaveFocus()
    expect(preview).toHaveTextContent('demo #643')
    expect(preview).not.toHaveTextContent('other')
    expect(preview).toHaveTextContent('预计释放实占 4 KiB')
    expect(preview).toHaveTextContent('预计回收内容 576 B')
    await user.click(within(preview).getByText('条目明细（2 项）'))
    expect(preview).toHaveTextContent('only-original')
    expect(preview).toHaveTextContent('保留')
    await user.click(within(alerts).getByRole('button', { name: '查看系统历史' }))
    const history = screen.getByRole('region', { name: '系统与回收历史' })
    expect(history).toHaveFocus()
    for (const value of ['进程故障', 'v1.2.3', '增大采集间隔', '归档缺口', '补送', '恢复', '已中断', '截断']) {
      expect(history).toHaveTextContent(value)
    }
    expect(history).not.toHaveTextContent('其他项目历史')
    expect(history).toHaveTextContent('已核实物理释放 4096 字节')
    expect(history).toHaveTextContent('批次 retained-fact · 执行明细未随本次接口返回')
    expect(within(history).queryByRole('button', { name: '查看执行批次 retained-fact' })).toBeNull()
    await user.click(within(history).getByRole('button', { name: '查看执行批次 cleanup-demo' }))
    const run = screen.getByRole('article', { name: '清理执行批次 cleanup-demo' })
    expect(run).toHaveFocus()
    expect(run).toHaveTextContent('目录不可写')
    expect(run).toHaveTextContent('预计释放实占 4 KiB')
    expect(run).toHaveTextContent('已核实释放实占 0 B')
    const runs = screen.getByRole('region', { name: '清理执行记录' })
    expect(runs).not.toHaveTextContent('old-record')
    await user.click(within(runs).getByRole('button', { name: '清除定位' }))
    const old = within(runs).getByRole('article', { name: '清理执行批次 old-record' })
    expect(old).toHaveTextContent('实际释放内容 512 B')
    expect(old).toHaveTextContent('已核实释放实占 未知')
    const verified = within(runs).getByRole('article', { name: '清理执行批次 verified' })
    expect(verified).toHaveTextContent('已核实释放实占 8 KiB')
  })

  it.each([
    ['verified', ['实际释放内容 576 B', '已核实释放实占 8 KiB']],
    ['cleanup-demo', ['失败：权限不足', '已核实释放实占 0 B']],
    ['shared-copy', ['实际释放内容 576 B', '已核实释放实占 0 B']],
    ['old-record', ['实际释放内容 512 B', '已核实释放实占 未知']],
  ] as const)('displays execution facts for %s without preview labels', async (batch, facts) => {
    renderDetailed()
    const run = await screen.findByRole('article', { name: `清理执行批次 ${batch}` })
    await userEvent.setup().click(within(run).getByText('条目明细（1 项）'))
    const entry = within(run).getByRole('listitem')
    expect(entry).toHaveTextContent('临时副本已到期')
    for (const fact of facts) expect(entry).toHaveTextContent(fact)
    expect(entry).not.toHaveTextContent(/保留 ·|符合回收条件/)
  })
})

describe('OpsStorage project scope (lockedProject)', () => {
  function renderProject(project: string) {
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(storageResponse(detailedStorage)) }))
    const props = {
      projects: [project], project, onProjectChange: vi.fn(), onOpenIssue: vi.fn(), lockedProject: true as const,
    }
    return { props, ...render(<OpsStorage {...props} />) }
  }

  it('shows only project-attributable details and hides machine/shared sections', async () => {
    renderProject('demo')
    await screen.findByRole('region', { name: '当前项目占用明细' })

    // Heading plus adjacent project title and scope note match the project.
    expect(screen.getByRole('heading', { name: '存储与回收 · demo' })).toBeInTheDocument()
    expect(screen.getByTestId('storage-project-title')).toHaveTextContent('demo')
    expect(screen.getByTestId('storage-project-scope')).toHaveTextContent(
      'Server 与各 Runner 运行目录及共享缓存占用不计入项目',
    )
    expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('目录清单由 Server 采集')
    expect(screen.getByTestId('storage-inventory-source')).toHaveTextContent('目录清单由 Server 采集')
    // Attributable total: only demo groups count (1 GiB + 4 KiB). The
    // fixture inventory is stale, so the total states it is a snapshot.
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('1 GiB')
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('采集已过期，为上次快照')
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('未知')

    // Inventory: real project-scope title and copy, no project selector or
    // all-projects option, no global groups and nothing from other projects.
    const inventory = screen.getByRole('region', { name: '当前项目占用明细' })
    expect(within(inventory).getByRole('heading', { name: '当前项目占用明细' })).toBeInTheDocument()
    expect(inventory).toHaveTextContent('仅显示可核实归属到项目 demo 的占用')
    expect(inventory).toHaveTextContent('共享缓存、系统占用等无项目归属的数据不归入单个项目')
    expect(inventory).not.toHaveTextContent('已按项目 demo 筛选')
    expect(within(inventory).queryByLabelText('项目')).toBeNull()
    expect(within(inventory).queryByRole('combobox', { name: '项目' })).toBeNull()
    expect(within(inventory).queryByText('全部项目')).toBeNull()
    expect(inventory).not.toHaveTextContent('other')

    // Failures, history and cleanup batches only where scope.project === demo.
    const failures = screen.getByRole('region', { name: '当前异常与安全处置' })
    expect(failures).toHaveTextContent('demo #643')
    const history = screen.getByRole('region', { name: '系统与回收历史' })
    expect(history).not.toHaveTextContent('其他项目历史')
    expect(history).toHaveTextContent('进程故障')
    const preview = screen.getByRole('region', { name: '清理预览' })
    expect(preview).not.toHaveTextContent('cleanup-other')
    const runs = screen.getByRole('region', { name: '清理执行记录' })
    expect(runs).not.toHaveTextContent('cleanup-other')

    // Machine-only sections stay out of the project view.
    expect(screen.queryByTestId('storage-trend')).toBeNull()
    expect(screen.queryByTestId('storage-reclaim')).toBeNull()
    expect(screen.queryByRole('region', { name: '本机日志预算' })).toBeNull()
    expect(screen.queryByText(/整机总占用/)).toBeNull()
    expect(screen.queryByText(/Runner 存储明细/)).toBeNull()
  })

  it('switching project updates title, numbers and details to the current object', async () => {
    const { props, rerender } = renderProject('demo')
    await screen.findByRole('region', { name: '当前项目占用明细' })
    rerender(<OpsStorage {...props} project="other" />)

    expect(screen.getByRole('heading', { name: '存储与回收 · other' })).toBeInTheDocument()
    expect(screen.getByTestId('storage-project-title')).toHaveTextContent('other')
    expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('项目 other')
    // other has one group with unknown allocated bytes: it shows, and the
    // total honestly reports the unknown part instead of a fabricated 0.
    const inventory = screen.getByRole('region', { name: '当前项目占用明细' })
    expect(inventory).toHaveTextContent('仅显示可核实归属到项目 other 的占用')
    expect(within(inventory).queryByLabelText('项目')).toBeNull()
    expect(within(inventory).queryByText('全部项目')).toBeNull()
    expect(inventory).not.toHaveTextContent('demo #643')
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('未知')
  })

  it('a failed load surfaces the error without inventing project facts', async () => {
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse({ error: 'boom' }, 500) }))
    render(<OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('存储视图加载失败')
    expect(screen.queryByTestId('storage-project-total')).toBeNull()
    expect(screen.queryByTestId('storage-project-scope')).toBeInTheDocument()
    expect(screen.queryByText(/已释放/)).toBeNull()
  })

  it('a failed refresh keeps the previously rendered project details', async () => {
    let fail = false
    vi.stubGlobal('fetch', stubFetch({
      '/api/storage': () => fail ? jsonResponse({ error: 'boom' }, 500) : jsonResponse(storageResponse(detailedStorage)),
    }))
    render(<OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />)
    await screen.findByRole('region', { name: '当前项目占用明细' })

    fail = true
    await userEvent.setup().click(screen.getByRole('button', { name: '手动刷新' }))
    await waitFor(() => expect(screen.getAllByRole('alert').length).toBeGreaterThanOrEqual(2))
    expect(screen.getByRole('region', { name: '当前项目占用明细' })).toHaveTextContent('demo #643')
    expect(screen.getByTestId('storage-project-total')).toBeInTheDocument()
  })

  it('labels machine scope on the system view without calling it Server-local or whole-machine', async () => {
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) }))
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    await screen.findByTestId('storage-trend')
    const total = screen.getByTestId('storage-system-total')
    expect(total).toHaveTextContent('系统共享总占用（Server 与各 Runner 运行目录 + 去重后共享缓存）')
    expect(total).toHaveTextContent('Server 目录清单由 Server 采集')
    expect(total).toHaveTextContent('Runner 运行目录由各 Runner 上报')
    expect(total).not.toHaveTextContent('整机总占用')
    expect(total).not.toHaveTextContent('Server 本机')
    const trend = screen.getByTestId('storage-trend')
    expect(trend).toHaveTextContent('总量为 Server 与各 Runner 运行目录加去重共享缓存')
    expect(trend).toHaveTextContent('磁盘与 inode 取各 Runner 中的最大使用率')
    expect(trend).not.toHaveTextContent('整机范围')
    expect(screen.getByTestId('storage-reclaim')).toHaveTextContent('回收记录（Server 维护的部署与 Git 回收事实）')
    expect(screen.getByTestId('storage-reclaim')).not.toHaveTextContent('Server 本机回收事实')
    expect(screen.getByText(/Runner 存储明细（各 Runner 上报的运行目录与磁盘）/)).toBeInTheDocument()
  })

  it('does not fall back to the system view when locked without a project', async () => {
    const fetchMock = stubFetch({ '/api/storage': () => jsonResponse(storageResponse(detailedStorage)) })
    vi.stubGlobal('fetch', fetchMock)
    render(<OpsStorage projects={['demo']} project="" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />)
    expect(screen.getByTestId('storage-locked-no-project')).toHaveTextContent(
      '不显示系统或共享存储数据',
    )
    expect(screen.getByTestId('storage-project-title')).toHaveTextContent('未选择项目')
    expect(screen.queryByTestId('storage-alerts')).toBeNull()
    expect(screen.queryByTestId('storage-system-total')).toBeNull()
    expect(screen.queryByTestId('storage-inventory-source')).toBeNull()
    expect(screen.queryByTestId('storage-trend')).toBeNull()
    expect(screen.queryByTestId('storage-reclaim')).toBeNull()
    expect(screen.queryByText(/Runner 存储明细/)).toBeNull()
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('clears a previous project locate when switching projects', async () => {
    const { props, rerender } = renderProject('demo')
    await screen.findByRole('region', { name: '当前项目占用明细' })
    const user = userEvent.setup()
    await user.click(within(screen.getByTestId('storage-alerts')).getByRole('button', { name: '查看清理预览' }))
    expect(screen.getByText(/定位范围：Server 本机 · demo/)).toBeInTheDocument()

    rerender(<OpsStorage {...props} project="other" />)
    expect(screen.queryByText(/定位范围/)).toBeNull()
    const preview = screen.getByRole('region', { name: '清理预览' })
    expect(preview).not.toHaveTextContent('demo #643')
    expect(preview).toHaveTextContent('other #9')
  })

  it('holds project totals honest for partial and stale group data', async () => {
    const partial = storageResponse({
      ...detailedStorage,
      inventory: {
        at: '2025-06-02T10:00:00+08:00',
        stale: true,
        truncated: false,
        groups: [
          { scope: { source: 'server', project: 'demo' }, kind: 'issue_archive', allocated_bytes: 2 * 1024 ** 3 },
          { scope: { source: 'server', project: 'demo' }, kind: 'temporary_copy', allocated_bytes: null },
          { scope: { source: 'server', project: 'other' }, kind: 'cache', allocated_bytes: 5 * 1024 ** 3 },
        ],
        entries: [],
      },
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(partial) }))
    render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    await screen.findByRole('region', { name: '当前项目占用明细' })
    const total = screen.getByTestId('storage-project-total')
    expect(total).toHaveTextContent('至少 2 GiB（部分分组实占未知，未计入合计）')
    expect(total).toHaveTextContent('采集已过期，为上次快照')
    expect(total).not.toHaveTextContent('5 GiB')
  })

  it('shows an unknown project total when inventory or its groups are missing', async () => {
    const noGroups = storageResponse({
      ...detailedStorage,
      inventory: {
        at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, entries: [],
      } as unknown as StorageResponse['inventory'],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(noGroups) }))
    const first = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（分组清单未随本次采集返回）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    first.unmount()

    const noInventory = storageResponse({ ...detailedStorage, inventory: undefined })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(noInventory) }))
    render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（当前接口未提供目录清单）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
  })

  it('does not claim 0 B without evidence: entries without groups or failed collection stay unknown, a real 0 stays 0', async () => {
    // Groups missing but the listing still carries project-attributable
    // entries: the total cannot be 0 B because the entries occupy space.
    const entriesOnly = storageResponse({
      ...detailedStorage,
      inventory: { at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, groups: [], entries: detailedStorage.inventory?.entries ?? [] },
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(entriesOnly) }))
    const first = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（无分组合计，但清单中存在该项目的',
    )
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('条实占条目）')
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    first.unmount()

    // Empty groups with no entries list at all cannot prove 0 B either.
    const entriesMissing = storageResponse({
      ...detailedStorage,
      inventory: {
        at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, groups: [],
      } as unknown as StorageResponse['inventory'],
      failures: [],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(entriesMissing) }))
    const missing = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（占用明细未随本次采集返回，不能确认 0 占用）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    missing.unmount()

    // Neither groups nor entries, but collection for this project failed:
    // an empty listing from a failed read is not evidence of release.
    const collectionFailed = storageResponse({
      ...detailedStorage,
      inventory: { at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, groups: [], entries: [] },
      failures: [{
        kind: 'collection_failed',
        scope: { source: 'server', project: 'demo' },
        at: '2025-06-02T09:00:00+08:00',
        reason: '清单采集失败',
      }],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(collectionFailed) }))
    const second = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（该项目采集未成功，不能确认 0 占用）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    second.unmount()

    // A Server-wide collection failure has no project scope, so it is not in
    // the project-scoped failure list; it still blocks inferring 0 B.
    const serverCollectionFailed = storageResponse({
      ...detailedStorage,
      inventory: { at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, groups: [], entries: [] },
      failures: [{
        kind: 'collection_failed',
        scope: { source: 'server' },
        at: '2025-06-02T09:00:00+08:00',
        reason: 'Server 目录清单采集失败',
      }],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(serverCollectionFailed) }))
    const serverFailed = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（Server 目录采集未成功或已过期，不能确认 0 占用）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    serverFailed.unmount()

    // A stale Server snapshot (collection_stale, no project scope) likewise
    // cannot prove the current project is zero.
    const serverStale = storageResponse({
      ...detailedStorage,
      inventory: { at: '2025-06-02T10:00:00+08:00', stale: true, truncated: false, groups: [], entries: [] },
      failures: [{
        kind: 'collection_stale',
        scope: { source: 'server' },
        at: '2025-06-02T09:00:00+08:00',
        reason: 'Server 目录占用采集已过期',
      }],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(serverStale) }))
    const stale = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '未知（Server 目录采集未成功或已过期，不能确认 0 占用）',
    )
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('0 B')
    stale.unmount()

    // Verified project content survives a Server-wide failure instead of
    // being replaced by an unknown total.
    const verifiedWithServerFailure = storageResponse({
      ...detailedStorage,
      failures: [{
        kind: 'permission_denied',
        scope: { source: 'server' },
        at: '2025-06-02T09:00:00+08:00',
        reason: 'Server 目录读取权限不足',
      }],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(verifiedWithServerFailure) }))
    const verified = render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent('1 GiB')
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('采集已过期，为上次快照')
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('未知')
    verified.unmount()

    // A complete listing with no groups and no project entries is a real 0.
    const measuredZero = storageResponse({
      ...detailedStorage,
      inventory: { at: '2025-06-02T10:00:00+08:00', stale: false, truncated: false, groups: [], entries: [] },
      failures: [],
      alerts: [],
    })
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(measuredZero) }))
    render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    expect(await screen.findByTestId('storage-project-total')).toHaveTextContent(
      '0 B（当前目录清单中无该项目的实占分组）',
    )
  })

  it('preserves missing activity lists and guards empty rows in project mode, hiding global notes', async () => {
    const base = storageResponse(detailedStorage)
    const withMissing = {
      ...base,
      notes: ['全局提示：服务器目录占用已过期'],
      inventory: {
        ...base.inventory!,
        groups: undefined,
        entries: [null, base.inventory!.entries![0], base.inventory!.entries![3]],
      },
      retention: { ...base.retention!, batches: undefined, runs: undefined },
      history: { ...base.history!, events: undefined },
      failures: [null, ...(base.failures ?? [])],
      alerts: [null, ...(base.alerts ?? [])],
    } as unknown as StorageResponse
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(withMissing) }))
    render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    await screen.findByRole('region', { name: '当前项目占用明细' })
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent(
      '未知（分组清单未随本次采集返回）',
    )
    expect(screen.getByRole('region', { name: '系统与回收历史' })).toHaveTextContent('历史事件列表缺失')
    expect(screen.getByRole('region', { name: '清理预览' })).toHaveTextContent('清理预览列表缺失')
    expect(screen.getByRole('region', { name: '清理执行记录' })).toHaveTextContent('清理执行记录列表缺失')
    expect(screen.getByTestId('storage-alerts')).toHaveTextContent('磁盘读数 95%')
    expect(screen.getByTestId('ops-storage')).not.toHaveTextContent('全局提示：服务器目录占用已过期')
    expect(screen.getByRole('region', { name: '当前项目占用明细' })).not.toHaveTextContent('other')
  })

  it('guards against empty rows while filtering project data', async () => {
    const base = storageResponse(detailedStorage)
    const withEmptyRows = {
      ...base,
      inventory: {
        ...base.inventory!,
        groups: [null, ...base.inventory!.groups],
        entries: [null, ...base.inventory!.entries],
      },
      retention: {
        ...base.retention!,
        batches: [null, ...base.retention!.batches],
        runs: [null, ...base.retention!.runs],
      },
      history: { ...base.history!, events: [null, ...base.history!.events] },
      failures: [null, ...(base.failures ?? [])],
      alerts: [null, ...(base.alerts ?? [])],
    } as unknown as StorageResponse
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(withEmptyRows) }))
    render(
      <OpsStorage projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} lockedProject />,
    )
    await screen.findByRole('region', { name: '当前项目占用明细' })
    expect(screen.getByTestId('storage-alerts')).toHaveTextContent('磁盘读数 95%')
    expect(screen.getByRole('region', { name: '清理预览' })).toHaveTextContent('demo #643')
    expect(screen.getByRole('region', { name: '清理执行记录' })).toHaveTextContent('cleanup-demo')
    expect(screen.getByRole('region', { name: '系统与回收历史' })).toHaveTextContent('进程故障')
    expect(screen.getByTestId('ops-storage')).not.toHaveTextContent('other #9')
  })
})

describe('OpsStorage legacy fields, delay and single-day samples', () => {
  it('keeps one measured day but states it is insufficient to judge a trend, and surfaces stale notes', async () => {
    const gib = 1024 ** 3
    vi.stubGlobal('fetch', stubFetch({
      '/api/storage': () => jsonResponse(storageResponse({
        server: {
          at: '2025-06-02T09:00:00+08:00',
          stale: true,
          total_bytes: 3 * gib,
          state: 'measured',
          dirs: [],
        },
        trend: [{
          at: '2025-06-02T09:00:00+08:00',
          total_bytes: 11 * gib,
          admin_bytes: 4 * gib,
          build_cache_bytes: null,
          cache_state: 'unknown',
          disk_used_pct: 80,
          inode_used_pct: 40,
          disk_state: 'measured',
          inode_state: 'measured',
          total_state: 'measured',
        }],
        notes: ['1 个日历日的趋势，7 天未满按实际采集展示', '服务器目录占用已过期，等待下一轮采集'],
      })),
    }))
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    const trend = await screen.findByTestId('storage-trend')
    expect(trend).toHaveTextContent('总量 11 GiB')
    expect(trend).toHaveTextContent('磁盘 80%')
    expect(trend).toHaveTextContent('覆盖天数 1/7 天')
    expect(trend).toHaveTextContent('无采样（缺失）')
    expect(screen.getByTestId('storage-trend-insufficient')).toHaveTextContent(
      '仅 1 天有实测样本，已保留该日实测值，但不足以判断趋势',
    )
    expect(screen.getByTestId('storage-notes')).toHaveTextContent('服务器目录占用已过期')
    expect(screen.getByTestId('storage-system-total')).toHaveTextContent('Server 目录采集已过期')
  })

  it('handles missing legacy fields without fabricating zero values', async () => {
    const raw = {
      generated_at: '2025-06-02T10:00:00+08:00',
      total_bytes: 5 * 1024 ** 3,
      runners: [
        null,
        {
          id: 'r-missing',
          at: '2025-06-02T09:50:00+08:00',
          stale: false,
          admin_bytes: null,
          admin_state: 'unknown',
          workspaces: [],
          disk: null,
          consecutive_failures: 0,
          last_reclaim_at: null,
          freed_bytes: null,
          truncated: false,
        },
      ],
      deploy: null,
      git: {},
      trend: [
        { at: '2025-06-02T09:00:00+08:00' },
        {
          at: '2025-06-01T09:00:00+08:00',
          total_bytes: 11,
          admin_bytes: 4,
          total_state: 'unknown',
          build_cache_bytes: 1024,
          cache_state: 'unknown',
          disk_used_pct: 99,
          disk_state: 'unknown',
          inode_used_pct: 99,
          inode_state: 'unknown',
        },
      ],
      alerts: undefined,
      notes: undefined,
    } as unknown as StorageResponse
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(raw) }))
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    const trend = await screen.findByTestId('storage-trend')
    expect(screen.getByTestId('storage-system-total')).toHaveTextContent('总量（实测）：5 GiB')
    expect(trend).toHaveTextContent('总量 未知')
    expect(trend).toHaveTextContent('构建缓存 未知')
    expect(trend).toHaveTextContent('磁盘 未知')
    expect(trend).toHaveTextContent('inode 未知')
    expect(trend).not.toHaveTextContent('99%')
    const section = screen.getByTestId('ops-storage')
    expect(section).toHaveTextContent('Runner r-missing')
    expect(section).toHaveTextContent('磁盘 未知')
    expect(section).toHaveTextContent('运行目录总占用（未知）')
    expect(section).toHaveTextContent('磁盘 未知 · 磁盘余量 未知 · inode 未知')
  })
})
