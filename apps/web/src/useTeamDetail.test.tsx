import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { makeItem, jsonResponse } from './test/helpers'
import { useTeamDetail } from './components/team/useTeamDetail'

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((done) => {
    resolve = done
  })
  return { promise, resolve }
}

function demoReport(patch: Record<string, unknown> = {}) {
  return {
    project: 'demo',
    issue: '42',
    active_session: 's2',
    members: [
      { id: 'dev', session: 's2', role: 'worker', actions: [
        { id: 'd1', kind: 'command', time: '2026-03-01T02:30:00Z' },
      ] },
    ],
    review: { rounds: [], ready: false },
    runtime: {
      first_start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's2' },
      runs: [
        { session: 's2', start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's2' }, seconds: 30 },
      ],
      members: [
        {
          session: 's2',
          id: 'dev',
          role: 'worker',
          seconds: 60,
          usage: { requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 20 },
          latest_model: { model: 'zai/glm-5.3', source: 'last-reported', session: 's2' },
        },
      ],
      usage: {
        generated: '2026-03-01T03:00:00Z',
        time_zone: 'UTC',
        rows: [{ requests: 1, reported: 1, true_zero: 0, missing: 0, input_tokens: 20 }],
        details: [
          {
            project: 'demo',
            issue: '42',
            record_channel: 'team',
            record_key: 's2',
            agent: 'dev',
            fact: { occurred_at: '2026-03-01T02:30:00Z', model: 'zai/glm-5.3', input_tokens: 20 },
          },
        ],
      },
    },
    snapshot: {
      session: 's2',
      used_seconds: 30,
      limit_seconds: 3600,
      paused: false,
      watchdog_seconds: 300,
      rotate_bytes: 100000,
      members: [
        {
          id: 'dev',
          role: 'worker',
          state: 'running',
          activity: 'cv_exec',
          elapsed_seconds: 15,
          idle_seconds: 2,
          tool_active: false,
          context_bytes: 10,
          rotations: 0,
        },
      ],
    },
    ...patch,
  }
}

function demoStatus(patch: Record<string, unknown> = {}) {
  return {
    runners: [{ id: 'r1', name: 'Builder One', capacity: 2, active: 1, version: 'v1' }],
    teams: [
      { project: 'beta', issue: '42', runner_id: 'r9', runner_name: 'Other Project' },
      { project: 'demo', issue: '42', runner_id: 'r1', runner_name: 'Builder One' },
    ],
    projects: [],
    channels: {},
    ...patch,
  }
}

const COLLAB = '/api/logs/collaboration?project=demo&issue=42'

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('useTeamDetail', () => {
  it('loads collaboration/runtime plus the exact-project Runner and merges a matching Item', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(demoReport())
      if (path === '/api/status') return jsonResponse(demoStatus())
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result, rerender } = renderHook(
      ({ item }) => useTeamDetail({ project: 'demo', issue: '42', item }),
      {
        initialProps: {
          item: makeItem({
            run_seconds: 120,
            run_started_at: '2026-03-01T02:00:00Z',
            usage: { requests: 3, reported: 3, true_zero: 0, missing: 0, input_tokens: 40 },
          }),
        },
      },
    )
    expect(result.current.loading).toBe(true)
    expect(result.current.data).toBeNull()

    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.error).toBeNull()
    const data = result.current.data
    expect(data).not.toBeNull()
    expect(data?.project).toBe('demo')
    expect(data?.runner).toEqual({ id: 'r1', name: 'Builder One' })
    expect(data?.runSeconds).toBe(120)
    expect(data?.runStartedAt).toBe('2026-03-01T02:00:00Z')
    expect(data?.usage?.requests).toBe(3)
    expect(data?.usageDetails).toHaveLength(1)
    const current = data?.groups.find((group) => group.current)
    expect(current?.session).toBe('s2')
    expect(current?.members[0]).toMatchObject({
      id: 'dev',
      state: 'running',
      activity: 'cv_exec',
      elapsedSeconds: 15,
      cumulativeSeconds: 60,
    })
    expect(fetchMock.mock.calls.map(([path]) => path).sort()).toEqual([COLLAB, '/api/status'])

    // A new Item snapshot refreshes the derived data without a new read.
    rerender({
      item: makeItem({
        run_seconds: 150,
        usage: { requests: 4, reported: 4, true_zero: 0, missing: 0, input_tokens: 50 },
      }),
    })
    await waitFor(() => expect(result.current.data?.runSeconds).toBe(150))
    expect(result.current.data?.usage?.requests).toBe(4)
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('keeps the issue team data when /api/status fails and retries the Runner locally', async () => {
    let failStatus = true
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(demoReport())
      if (path === '/api/status') {
        if (failStatus) throw new TypeError('offline')
        return jsonResponse(demoStatus())
      }
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result } = renderHook(() => useTeamDetail({ project: 'demo', issue: '42' }))

    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.error).toBeNull()
    expect(result.current.data?.groups[0].members[0].id).toBe('dev')
    expect(result.current.data?.runner).toBeUndefined()
    const notice = result.current.data?.notices?.find((n) => n.section === 'runner')
    expect(notice).toMatchObject({ section: 'runner', request: '/api/status' })
    expect(notice?.message).toContain('读取 Runner 状态失败')
    expect(notice?.message).toContain('当前 Runner 未知')

    failStatus = false
    act(() => result.current.onRetry())
    await waitFor(() => expect(result.current.data?.runner).toEqual({ id: 'r1', name: 'Builder One' }))
    expect(result.current.error).toBeNull()
    expect(result.current.data?.notices?.some((n) => n.section === 'runner') ?? false).toBe(false)
    expect(fetchMock).toHaveBeenCalledTimes(4)
  })

  it('isolates a whole collaboration failure, supports retry, and keeps verified data on refresh failure', async () => {
    let mode: 'fail' | 'ok' = 'fail'
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) {
        if (mode === 'fail') return jsonResponse({ error: 'down' }, 503)
        return jsonResponse(demoReport())
      }
      if (path === '/api/status') return jsonResponse(demoStatus())
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result } = renderHook(() => useTeamDetail({ project: 'demo', issue: '42' }))

    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.data).toBeNull()
    expect(result.current.error).toContain('读取协作记录失败')
    expect(result.current.error).toContain('demo #42')
    expect(result.current.error).toContain(COLLAB)
    expect(result.current.error).toContain('服务暂时不可用，请稍后重试')

    mode = 'ok'
    act(() => result.current.onRetry())
    await waitFor(() => expect(result.current.data?.project).toBe('demo'))
    expect(result.current.error).toBeNull()
    const verified = result.current.data
    expect(verified?.runner).toEqual({ id: 'r1', name: 'Builder One' })

    mode = 'fail'
    act(() => result.current.onRetry())
    await waitFor(() => expect(result.current.error).toContain('读取协作记录失败'))
    expect(result.current.loading).toBe(false)
    expect(result.current.data).toEqual(verified)
    expect(fetchMock).toHaveBeenCalledTimes(6)

    // A malformed answer is also a local error, never a wipe of verified data.
    const badAnswer = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse({ ...demoReport(), project: 'beta' })
      if (path === '/api/status') return jsonResponse(demoStatus())
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', badAnswer)
    act(() => result.current.onRetry())
    await waitFor(() => expect(result.current.error).toContain('协作记录数据异常'))
    expect(result.current.data).toEqual(verified)
  })

  it('retains the last verified Runner on a status refresh failure and clears it on a complete no-team read', async () => {
    let status: 'ok' | 'fail' | 'empty' = 'ok'
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(demoReport())
      if (path === '/api/status') {
        if (status === 'fail') return jsonResponse({}, 503)
        if (status === 'empty') return jsonResponse(demoStatus({ teams: [] }))
        return jsonResponse(demoStatus())
      }
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result } = renderHook(() => useTeamDetail({ project: 'demo', issue: '42' }))
    await waitFor(() => expect(result.current.data?.runner?.id).toBe('r1'))

    status = 'fail'
    act(() => result.current.onRetry())
    await waitFor(() =>
      expect(result.current.data?.notices?.some((n) => n.section === 'runner' && n.message.includes('暂保留上次已核实'))).toBe(true),
    )
    expect(result.current.error).toBeNull()
    expect(result.current.data?.runner).toEqual({ id: 'r1', name: 'Builder One' })
    expect(result.current.data?.groups[0].members[0].id).toBe('dev')

    status = 'empty'
    act(() => result.current.onRetry())
    await waitFor(() => expect(result.current.data?.runner).toBeUndefined())
    expect(result.current.data?.notices?.some((n) => n.section === 'runner') ?? false).toBe(false)
    expect(result.current.error).toBeNull()
  })

  it('discards late responses from a superseded project/issue scope', async () => {
    const alphaCollab = deferred<Response>()
    const alphaStatus = deferred<Response>()
    const betaCollab = deferred<Response>()
    const betaStatus = deferred<Response>()
    // The status endpoint is shared, so route each call to the pending
    // response of the scope that issued it.
    let statusCall = 0
    const routed = vi.fn((path: string) => {
      if (path === '/api/logs/collaboration?project=alpha&issue=42') return alphaCollab.promise
      if (path === '/api/logs/collaboration?project=beta&issue=42') return betaCollab.promise
      if (path === '/api/status') {
        statusCall++
        return statusCall === 1 ? alphaStatus.promise : betaStatus.promise
      }
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', routed)
    const { result, rerender } = renderHook(
      ({ project }) => useTeamDetail({ project, issue: '42' }),
      { initialProps: { project: 'alpha' } },
    )
    expect(result.current.loading).toBe(true)
    expect(result.current.data).toBeNull()

    rerender({ project: 'beta' })
    expect(result.current.loading).toBe(true)
    expect(result.current.data).toBeNull()

    betaCollab.resolve(
      jsonResponse({
        ...demoReport(),
        project: 'beta',
        members: [{ id: 'beta-dev', session: 's2', role: 'worker' }],
        snapshot: undefined,
        runtime: {
          runs: [{ session: 's2', start: { started_at: '2026-03-01T02:00:00Z', kind: 'team-start', session: 's2' } }],
          members: [{ session: 's2', id: 'beta-dev', role: 'worker' }],
        },
      }),
    )
    betaStatus.resolve(
      jsonResponse(demoStatus({
        teams: [{ project: 'beta', issue: '42', runner_id: 'r2', runner_name: 'Beta Runner' }],
      })),
    )
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.data?.project).toBe('beta')
    expect(result.current.data?.runner?.name).toBe('Beta Runner')
    expect(result.current.data?.groups[0].members[0].id).toBe('beta-dev')

    alphaCollab.resolve(
      jsonResponse({
        ...demoReport(),
        project: 'alpha',
        members: [{ id: 'alpha-dev', session: 's2', role: 'worker' }],
      }),
    )
    alphaStatus.resolve(
      jsonResponse(demoStatus({
        teams: [{ project: 'alpha', issue: '42', runner_id: 'r1', runner_name: 'Alpha Runner' }],
      })),
    )
    await Promise.resolve()
    await Promise.resolve()
    expect(result.current.data?.project).toBe('beta')
    expect(result.current.data?.runner?.name).toBe('Beta Runner')
    expect(result.current.data?.groups[0].members.map((m) => m.id)).toEqual(['beta-dev'])
  })

  it('does not fetch for an empty project or issue and starts once both are present', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) return jsonResponse(demoReport())
      if (path === '/api/status') return jsonResponse(demoStatus())
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result, rerender } = renderHook(
      ({ project, issue }) => useTeamDetail({ project, issue }),
      { initialProps: { project: '', issue: '42' } },
    )
    expect(result.current.loading).toBe(false)
    expect(result.current.data).toBeNull()
    expect(result.current.error).toBeNull()
    act(() => result.current.onRetry())
    expect(fetchMock).not.toHaveBeenCalled()

    rerender({ project: 'demo', issue: '42' })
    expect(result.current.loading).toBe(true)
    await waitFor(() => expect(result.current.data?.project).toBe('demo'))
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('keeps verified runtime facts and notes when snapshot/usage sections are malformed, with provable progress fallback', async () => {
    const fetchMock = vi.fn(async (path: string) => {
      if (path === COLLAB) {
        return jsonResponse({
          project: 'demo',
          issue: '42',
          active_session: 's2',
          members: [{ id: 'dev', session: 's2', role: 'worker' }],
          review: { rounds: [], ready: false },
          runtime: {
            start_missing: 'unstarted',
            members: [
              {
                session: 's2',
                id: 'dev',
                seconds: 5,
                latest_model: { model: 'zai/glm-5.1', source: 'last-reported', session: 's2' },
              },
            ],
            usage: { rows: 'bad' },
          },
          snapshot: 'bad-snapshot',
          progress: {
            stage: '执行中',
            pulse: '团队正在执行任务',
            needs_action: false,
            members: [{ id: 'dev', role: 'worker', state: 'running', elapsed_seconds: 9 }],
          },
        })
      }
      if (path === '/api/status') return jsonResponse(demoStatus())
      throw new Error('unexpected ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const { result } = renderHook(() => useTeamDetail({ project: 'demo', issue: '42' }))
    await waitFor(() => expect(result.current.loading).toBe(false))
    expect(result.current.error).toBeNull()
    const data = result.current.data
    expect(data?.snapshot).toBeUndefined()
    expect(data?.usageDetails).toBeUndefined()
    expect(data?.startMissing).toBe('unstarted')
    expect(data?.groups[0].members[0]).toMatchObject({
      id: 'dev',
      state: 'running',
      elapsedSeconds: 9,
      cumulativeSeconds: 5,
      latestModel: { model: 'zai/glm-5.1', source: 'last-reported' },
    })
    expect(data?.groups[0].members[0].toolActive).toBeUndefined()
    expect(data?.notices?.some((n) => n.section === 'snapshot')).toBe(true)
    expect(data?.notices?.some((n) => n.section === 'usage')).toBe(true)
    expect(data?.notices?.every((n) => n.request === COLLAB)).toBe(true)
  })
})
