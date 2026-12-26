import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import CollabView from './components/CollabView'
import { jsonResponse } from './test/helpers'

// Collaboration view tests: report rendering with shape validation, SSE
// subscription and its degraded polling fallback, and stale-scope
// suppression. jsdom has no EventSource unless stubbed, so the plain tests
// exercise the fallback path naturally.

const report = {
  project: 'demo',
  issue: '42',
  members: [
    { id: 'w1', session: 's1', role: 'worker', name: 'worker-a', active: true, rounds: [{ round: 1, task: '实现 X', result: '已完成', commits: ['abc123'] }] },
    { id: 'r1', session: 's1', role: 'reviewer', name: 'reviewer-a' },
  ],
  active_session: 's1',
  review: { rounds: [{ round: 1, reviewer: 'reviewer-a', decision: 'approve' }], ready: true },
  latest_event: { time: '2025-01-01T00:00:00Z', agent: 'lead', kind: 'assign' },
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  vi.useRealTimers()
})

describe('CollabView', () => {
  it('renders members, review rounds and the live mode line', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        expect(path).toBe('/api/logs/collaboration?project=demo&issue=42')
        return jsonResponse(report)
      }),
    )
    render(<CollabView project="demo" issue="42" />)
    expect(await screen.findByText('worker-a')).toBeInTheDocument()
    expect(screen.getByTestId('collab-review')).toHaveTextContent(/第 1 轮/)
    expect(screen.getByTestId('collab-review')).toHaveTextContent('批准')
    // No EventSource in jsdom → degraded to polling, clearly stated.
    await waitFor(() => expect(screen.getByTestId('collab-mode')).toHaveTextContent('降级为定时刷新'))
  })

  it('clears old data and shows an error when the report is malformed or off-scope', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ project: 'demo', issue: '99', members: [], review: { rounds: [], ready: true } })),
    )
    render(<CollabView project="demo" issue="42" />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('项目 demo')
    expect(alert).toHaveTextContent('工单 #42')
    expect(alert).toHaveTextContent('协作记录数据异常')
    expect(alert).toHaveTextContent('协作记录暂不可用')
    expect(alert).toHaveTextContent('交付回执暂不可用')
    expect(screen.getByRole('button', { name: '重试' })).toBeInTheDocument()
  })

  it('shows a scoped redacted read failure with receipt unavailable and recovers on retry', async () => {
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        calls += 1
        if (calls === 1) {
          return new Response('{"error":"internal secret-token"}', {
            status: 500,
            headers: { 'Content-Type': 'application/json' },
          })
        }
        return jsonResponse(report)
      }),
    )
    const user = userEvent.setup()
    render(<CollabView project="demo" issue="42" />)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('项目 demo')
    expect(alert).toHaveTextContent('工单 #42')
    expect(alert).toHaveTextContent('协作记录读取失败')
    expect(alert).toHaveTextContent('服务出现内部错误，请稍后重试')
    expect(alert).toHaveTextContent('协作记录暂不可用')
    expect(alert).toHaveTextContent('交付回执暂不可用')
    expect(alert).not.toHaveTextContent('secret-token')
    await user.click(screen.getByRole('button', { name: '重试' }))
    expect(await screen.findByText('worker-a')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(calls).toBe(2)
  })

  it('subscribes via EventSource when available and refetches on update', async () => {
    class FakeEventSource {
      static instances: FakeEventSource[] = []
      url: string
      onopen: () => void = () => {}
      onmessage: (ev: { data: string }) => void = () => {}
      onerror: () => void = () => {}
      closed = false
      constructor(url: string) {
        this.url = url
        FakeEventSource.instances.push(this)
        setTimeout(() => this.onopen(), 0)
      }
      close() {
        this.closed = true
      }
      emit(type: string) {
        this.onmessage({ data: JSON.stringify({ type }) })
      }
    }
    FakeEventSource.instances = []
    vi.stubGlobal(
      'EventSource',
      FakeEventSource as unknown as typeof EventSource,
    )
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/events/stream')) throw new Error('SSE is never fetched')
      return jsonResponse(report)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<CollabView project="demo" issue="42" />)
    await screen.findByText('worker-a')
    await waitFor(() => expect(FakeEventSource.instances.length).toBe(1))
    expect(FakeEventSource.instances[0].url).toBe('/api/events/stream?project=demo&issue=42')
    await waitFor(() => expect(screen.getByTestId('collab-mode')).toHaveTextContent('已连接'))
    const before = fetchMock.mock.calls.filter((c) => String(c[0]).startsWith('/api/logs')).length
    FakeEventSource.instances[0].emit('update')
    await waitFor(
      () => {
        const after = fetchMock.mock.calls.filter((c) => String(c[0]).startsWith('/api/logs')).length
        expect(after).toBeGreaterThan(before)
      },
      { timeout: 3000 },
    )
  })

  it('renders a newly arrived team chat message after a real SSE update refetch', async () => {
    class FakeEventSource {
      static instances: FakeEventSource[] = []
      url: string
      onopen: () => void = () => {}
      onmessage: (ev: { data: string }) => void = () => {}
      onerror: () => void = () => {}
      closed = false
      constructor(url: string) {
        this.url = url
        FakeEventSource.instances.push(this)
        setTimeout(() => this.onopen(), 0)
      }
      close() {
        this.closed = true
      }
      emit(type: string) {
        this.onmessage({ data: JSON.stringify({ type }) })
      }
    }
    FakeEventSource.instances = []
    vi.stubGlobal('EventSource', FakeEventSource as unknown as typeof EventSource)
    const base = {
      ...report,
      team_chat: {
        messages: [
          {
            id: 'm1',
            time: '2026-01-01T00:00:00Z',
            session: 's1',
            from: 'lead',
            role: 'lead',
            to: 'all',
            text: '第一轮群发言',
          },
        ],
        total: 1,
        truncated: false,
      },
    }
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/events/stream')) throw new Error('SSE is never fetched')
        calls += 1
        if (calls === 1) return jsonResponse(base)
        return jsonResponse({
          ...base,
          team_chat: {
            messages: [
              ...base.team_chat.messages,
              {
                id: 'm2',
                time: '2026-01-01T00:01:00Z',
                session: 's1',
                from: 'web-chat',
                role: 'worker',
                to: 'all',
                mentions: ['review'],
                text: '收到，实现已完成',
              },
            ],
            total: 2,
            truncated: false,
          },
        })
      }),
    )
    render(<CollabView project="demo" issue="42" />)
    expect(await screen.findByTestId('team-chat-section')).toBeInTheDocument()
    expect(screen.getByText('第一轮群发言')).toBeInTheDocument()
    expect(screen.queryByText('收到，实现已完成')).not.toBeInTheDocument()
    await waitFor(() => expect(screen.getByTestId('collab-mode')).toHaveTextContent('已连接'))
    FakeEventSource.instances[0]!.emit('update')
    expect(await screen.findByText('收到，实现已完成')).toBeInTheDocument()
    expect(screen.getByText('@review')).toBeInTheDocument()
    expect(screen.getByText(/共 2 条/)).toBeInTheDocument()
  })

  it('discards late responses from a superseded scope (no cross-conversation bleed)', async () => {
    let release!: (v: Response) => void
    const slow = new Promise<Response>((resolve) => {
      release = resolve
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.includes('issue=42')) return slow // never resolved for this scope
        if (path.includes('issue=43')) return jsonResponse({ ...report, issue: '43' })
        throw new Error('unexpected: ' + path)
      }),
    )
    const { rerender } = render(<CollabView project="demo" issue="42" />)
    rerender(<CollabView project="demo" issue="43" />)
    expect(await screen.findByText('worker-a')).toBeInTheDocument()
    // Now the stale 42 response finally arrives — it must not overwrite 43.
    release(jsonResponse({ ...report, issue: '42', members: [{ id: 'x', session: 'y' }], review: { rounds: [], ready: false } }))
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.getByTestId('collab-view')).toHaveTextContent('worker-a')
    expect(screen.queryByText('成员 x')).not.toBeInTheDocument()
  })

  it('falls back to periodic polling when the stream errors', async () => {
    vi.useFakeTimers()
    let onError: () => void = () => {}
    class FailingES {
      constructor(_url: string) {
        Promise.resolve().then(() => onError())
      }
      onopen: () => void = () => {}
      onmessage: (ev: { data: string }) => void = () => {}
      onerror: () => void = () => {}
      close() {}
    }
    onError = () => instance?.onerror()
    let instance: FailingES | null = null
    vi.stubGlobal('EventSource', class extends FailingES { constructor(u: string) { super(u); instance = this } } as unknown as typeof EventSource)
    const fetchMock = vi.fn(async () => jsonResponse(report))
    vi.stubGlobal('fetch', fetchMock)
    render(<CollabView project="demo" issue="42" />)
    await vi.waitFor(() => expect(screen.getByTestId('collab-mode')).toHaveTextContent('降级为定时刷新'))
    const before = fetchMock.mock.calls.length
    await vi.advanceTimersByTimeAsync(31000)
    expect(fetchMock.mock.calls.length).toBeGreaterThan(before)
  })
})
