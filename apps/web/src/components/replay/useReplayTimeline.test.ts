import { act, renderHook, waitFor } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, apiGet } from '../../api/client'
import { useReplayTimeline } from './useReplayTimeline'

vi.mock('../../api/client', async (importOriginal) => ({
  ...await importOriginal<typeof import('../../api/client')>(),
  apiGet: vi.fn(),
}))

const get = vi.mocked(apiGet)
const firstPath = '/api/logs?project=alpha&issue=840&page=1&limit=200'
const olderPath = (cursor: string) => '/api/logs?project=alpha&issue=840&limit=200&cursor=' + cursor

function event(id: string, seconds: string, scope: { project?: string; issue?: string } = {}) {
  return { id, kind: 'message', time: `2026-12-24T00:00:${seconds}Z`, ...scope }
}

function page(events: unknown[], next_cursor?: string, snapshot = 'first') {
  return { events, next_cursor, complete: true, coverage: { snapshot } }
}

function pendingPage() {
  let resolve!: (value: unknown) => void
  const response = new Promise((done) => { resolve = done })
  return { response, resolve }
}

type Replay = ReturnType<typeof useReplayTimeline>
const ids = (replay: Replay) => replay.state.events.map((row) => row.id)

describe('useReplayTimeline', () => {
  beforeEach(() => { get.mockReset() })

  it('loads on demand, retains old rows during refresh, and follows the new snapshot to fill gaps', async () => {
    const pending = pendingPage()
    get.mockResolvedValueOnce(page([event('recent', '30')], 'old-2'))
      .mockResolvedValueOnce(page([event('old', '10')], 'old-3'))
      .mockReturnValueOnce(pending.response)
      .mockResolvedValueOnce(page([event('recent', '30'), event('middle', '40')], 'new-3', 'new'))
    const { result } = renderHook(() => useReplayTimeline('alpha', '840'))

    expect(result.current.state.status).toBe('idle')
    expect(get).not.toHaveBeenCalled()
    await act(() => result.current.load())
    act(() => result.current.loadOlder())
    await waitFor(() => expect(ids(result.current)).toEqual(['old', 'recent']))

    act(() => { void result.current.refresh() })
    expect(result.current.state.status).toBe('ready')
    expect(ids(result.current)).toEqual(['old', 'recent'])
    await act(async () => pending.resolve(page([event('latest', '50')], 'new-2', 'new')))
    expect(ids(result.current)).toEqual(['old', 'recent', 'latest'])
    expect(result.current.state.coverage?.snapshot).toBe('new')
    expect(get.mock.calls.map(([path]) => path)).toEqual([firstPath, olderPath('old-2'), firstPath])

    act(() => result.current.loadOlder())
    await waitFor(() => expect(ids(result.current)).toEqual(['old', 'recent', 'middle', 'latest']))
    expect(get).toHaveBeenLastCalledWith(olderPath('new-2'))
  })

  it('retains the advanced cursor for an unchanged snapshot and avoids duplicate pending reads', async () => {
    const first = pendingPage()
    const older = pendingPage()
    const latest = page([event('recent', '30')], 'same-2')
    get.mockReturnValueOnce(first.response).mockReturnValueOnce(older.response)
      .mockResolvedValueOnce(latest).mockResolvedValueOnce(page([event('first', '00')]))
    const { result } = renderHook(() => useReplayTimeline('alpha', '840'))

    act(() => {
      void result.current.load()
      void result.current.refresh()
    })
    expect(get).toHaveBeenCalledTimes(1)
    await act(async () => first.resolve(latest))
    act(() => {
      result.current.loadOlder()
      result.current.loadOlder()
      void result.current.refresh()
    })
    expect(get).toHaveBeenCalledTimes(2)
    await act(async () => older.resolve(page([event('old', '10')], 'same-3')))
    await act(() => result.current.refresh())
    expect(result.current.state.nextCursor).toBe('same-3')

    act(() => result.current.loadOlder())
    await waitFor(() => expect(result.current.state.nextCursor).toBeUndefined())
    expect(get.mock.calls.map(([path]) => path)).toEqual([
      firstPath, olderPath('same-2'), firstPath, olderPath('same-3'),
    ])
  })

  it('retains verified rows and the retry cursor on refresh and pagination failures', async () => {
    get.mockResolvedValueOnce(page([event('recent', '30')], 'older'))
      .mockRejectedValueOnce(new ApiError(503, '服务暂时不可用'))
      .mockResolvedValueOnce({ invalid: 'envelope' })
      .mockResolvedValueOnce(page([event('recent', '30')], 'older'))
      .mockResolvedValueOnce(page([event('old', '10')]))
    const { result } = renderHook(() => useReplayTimeline('alpha', '840'))

    await act(() => result.current.load())
    const verified = result.current.state.events
    await act(() => result.current.refresh())
    expect(result.current.state).toMatchObject({ status: 'ready', nextCursor: 'older', coverage: { snapshot: 'first' } })
    expect(result.current.state.events).toBe(verified)
    expect(result.current.state.notice).toContain('服务暂时不可用')

    act(() => result.current.loadOlder())
    await waitFor(() => expect(result.current.state.olderError).toContain('数据异常'))
    expect(result.current.state.events).toBe(verified)
    expect(result.current.state.nextCursor).toBe('older')

    await act(() => result.current.refresh())
    expect(result.current.state.olderError).toContain('数据异常')
    act(() => result.current.loadOlder())
    await waitFor(() => expect(ids(result.current)).toEqual(['old', 'recent']))
    expect(result.current.state.olderError).toBeNull()
    expect(get.mock.calls.map(([path]) => path)).toEqual([
      firstPath, firstPath, olderPath('older'), firstPath, olderPath('older'),
    ])
  })

  it('isolates same-number projects across scope changes and filters foreign records on each page', async () => {
    const older = pendingPage()
    get.mockResolvedValueOnce(page([event('alpha-recent', '10')], 'alpha-2'))
      .mockReturnValueOnce(older.response)
      .mockResolvedValueOnce(page([
        event('foreign-project', '10', { project: 'alpha', issue: '840' }),
        event('foreign-issue', '10', { project: 'beta', issue: '841' }),
        event('beta-recent', '30', { project: 'beta', issue: '840' }),
        event('metadata-missing', '40'),
      ], 'beta-2'))
      .mockResolvedValueOnce(page([
        event('foreign-older', '00', { project: 'alpha', issue: '840' }),
        event('beta-older', '01', { project: 'beta' }),
      ]))
    const { result, rerender } = renderHook(({ project }) => useReplayTimeline(project, '840'), {
      initialProps: { project: 'alpha' },
    })

    await act(() => result.current.load())
    act(() => result.current.loadOlder())
    rerender({ project: 'beta' })
    expect(result.current.state).toMatchObject({ status: 'idle', events: [] })
    expect(get).toHaveBeenCalledTimes(2)

    await act(() => result.current.load())
    await act(async () => older.resolve(page([event('alpha-older', '01')])))
    expect(ids(result.current)).toEqual(['beta-recent', 'metadata-missing'])
    act(() => result.current.loadOlder())
    await waitFor(() => expect(ids(result.current)).toEqual(['beta-older', 'beta-recent', 'metadata-missing']))
  })

  it('filters foreign records on legacy fallback and keeps records with missing scope metadata', async () => {
    get.mockRejectedValueOnce(new ApiError(501, '索引不可用'))
      .mockResolvedValueOnce({ events: [
        event('foreign-project', '01', { project: 'beta', issue: '840' }),
        event('foreign-issue', '02', { issue: '841' }),
        event('legacy', '03', { issue: '840' }),
      ] })
    const { result } = renderHook(() => useReplayTimeline('alpha', '840'))

    await act(() => result.current.refresh())
    expect(result.current.state).toMatchObject({ status: 'ready', legacy: true })
    expect(ids(result.current)).toEqual(['legacy'])
    expect(get.mock.calls.map(([path]) => path)).toEqual([firstPath, '/api/logs?project=alpha&issue=840'])
  })
})
