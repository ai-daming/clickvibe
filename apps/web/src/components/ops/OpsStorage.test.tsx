import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsStorage from './OpsStorage'
import { jsonResponse } from '../../test/helpers'
import type { StorageResponse } from '../../api/types'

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
    await vi.advanceTimersByTimeAsync(0)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(29_999)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(30_000)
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
    await vi.advanceTimersByTimeAsync(0)
    unmount()
    await vi.advanceTimersByTimeAsync(120_000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})
