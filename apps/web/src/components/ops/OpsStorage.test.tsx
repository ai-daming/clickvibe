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
    await screen.findByRole('region', { name: '按项目和类型查看占用' })

    // Title and scope note match the current project.
    expect(screen.getByRole('heading', { name: '存储与回收 · demo' })).toBeInTheDocument()
    expect(screen.getByTestId('storage-project-scope')).toHaveTextContent(
      '整机、Server、Runner 与共享缓存占用不计入项目',
    )
    // Attributable total: only demo groups count (1 GiB + 4 KiB).
    expect(screen.getByTestId('storage-project-total')).toHaveTextContent('1 GiB')
    expect(screen.getByTestId('storage-project-total')).not.toHaveTextContent('未知')

    // Inventory: no global groups and nothing from the other project.
    const inventory = screen.getByRole('region', { name: '按项目和类型查看占用' })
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
    await screen.findByRole('region', { name: '按项目和类型查看占用' })
    rerender(<OpsStorage {...props} project="other" />)

    expect(screen.getByRole('heading', { name: '存储与回收 · other' })).toBeInTheDocument()
    expect(screen.getByTestId('storage-project-scope')).toHaveTextContent('项目 other')
    // other has one group with unknown allocated bytes: it shows, and the
    // total honestly reports the unknown part instead of a fabricated 0.
    const inventory = screen.getByRole('region', { name: '按项目和类型查看占用' })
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
    await screen.findByRole('region', { name: '按项目和类型查看占用' })

    fail = true
    await userEvent.setup().click(screen.getByRole('button', { name: '手动刷新' }))
    await waitFor(() => expect(screen.getAllByRole('alert').length).toBeGreaterThanOrEqual(2))
    expect(screen.getByRole('region', { name: '按项目和类型查看占用' })).toHaveTextContent('demo #643')
    expect(screen.getByTestId('storage-project-total')).toBeInTheDocument()
  })

  it('labels machine scope on the system view', async () => {
    vi.stubGlobal('fetch', stubFetch({ '/api/storage': () => jsonResponse(storageResponse()) }))
    render(<OpsStorage projects={[]} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />)
    await screen.findByTestId('storage-trend')
    expect(screen.getByText(/整机总占用（Server 本机，跨项目共享）/)).toBeInTheDocument()
    expect(screen.getByTestId('storage-trend')).toHaveTextContent('整机范围，含共享缓存，不归属单一项目')
    expect(screen.getByTestId('storage-reclaim')).toHaveTextContent('回收记录（Server 本机回收事实）')
  })
})
