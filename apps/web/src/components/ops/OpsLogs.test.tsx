import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsLogs from './OpsLogs'
import { jsonResponse } from '../../test/helpers'
import type { LogEventView } from '../../api/types'

// The 原始日志 ops view (issue #628): the filter form builds one query
// snapshot shared by the list and the NDJSON export, reads ride the
// no-store + redacted-error contract, artifacts pin through
// /api/logs/artifact/pin, and the collaboration & review replay opens by
// project+issue — including a closed historical issue — through the
// shared CollabView.

function makeEvent(patch: Partial<LogEventView> = {}): LogEventView {
  return {
    id: 'e1',
    time: '2025-06-01T08:00:00Z',
    kind: 'worker.done',
    agent: 'ops-logs',
    role: 'worker',
    text: '日志正文内容',
    project: 'demo',
    issue: '42',
    ...patch,
  }
}

const collabReport = {
  project: 'demo',
  issue: '42',
  members: [
    { id: 'ops-logs', role: 'worker', name: 'ops-logs', rounds: [{ round: 1, task: '实现日志视图' }] },
  ],
  review: { rounds: [{ round: 1, reviewer: 'review', decision: 'approve' }], ready: false, reasons: ['等待合并'] },
  progress: { stage: '已完成', pulse: '工单已关闭', needs_action: false, terminal: true },
}

function logFetch(events: LogEventView[] = []) {
  return vi.fn(async (path: string) => {
    if (path.startsWith('/api/logs?')) return jsonResponse({ events })
    throw new Error('unexpected fetch: ' + path)
  })
}

// Build the export fixture's Blob in the test realm explicitly: some Node 22
// releases construct Response.blob() in Node's realm, which is not an instance
// of jsdom's global Blob even though the bytes and Content-Type are intact.
function ndjsonResponse(payload: string, contentType = 'application/x-ndjson'): Response {
  const blob = new Blob([payload], { type: contentType })
  const response = new Response(payload, {
    status: 200,
    headers: { 'Content-Type': contentType },
  })
  Object.defineProperty(response, 'blob', { value: async () => blob })
  return response
}

// jsdom's Blob has no text(); FileReader reads the exported payload.
function readBlobText(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result ?? ''))
    reader.onerror = () => reject(reader.error)
    reader.readAsText(blob)
  })
}

async function renderAndSearch(events: LogEventView[] = [], fetchFn = logFetch(events)) {
  const user = userEvent.setup()
  vi.stubGlobal('fetch', fetchFn)
  render(
    <OpsLogs
      projects={['demo', 'other']}
      project="demo"
      onProjectChange={() => {}}
      onOpenIssue={() => {}}
    />,
  )
  await user.click(screen.getByRole('button', { name: '查询日志' }))
  await waitFor(() => {
    expect(screen.getByRole('list', { name: '日志列表' })).toBeInTheDocument()
  })
  return { user, fetchFn }
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('OpsLogs filters and list', () => {
  it('builds one query snapshot from all filters and renders events', async () => {
    const user = userEvent.setup()
    const fetchFn = logFetch([makeEvent(), makeEvent({ id: 'e2', kind: 'lead.send', text: '第二条' })])
    const { fetchFn: f } = await renderAndSearch(undefined, fetchFn)

    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.type(screen.getByLabelText('日志Worker 档案 ID筛选'), 'ops-logs')
    await user.type(screen.getByLabelText('日志类型筛选'), 'worker.done')
    await user.type(screen.getByLabelText('日志Agent筛选'), 'ops-logs')
    await user.type(screen.getByLabelText('日志session筛选'), 'sess-1')
    await user.type(screen.getByLabelText('日志起始时间筛选'), '2025-06-01T00:00:00Z')
    await user.type(screen.getByLabelText('日志条数筛选'), '200')
    await user.click(screen.getByRole('button', { name: '查询日志' }))

    await waitFor(() => {
      const calls = f.mock.calls.filter(([p]) => String(p).startsWith('/api/logs?'))
      expect(calls.length).toBeGreaterThan(0)
      const last = calls[calls.length - 1] as unknown as [string, RequestInit | undefined]
      expect(String(last[0])).toContain('project=demo')
      expect(last[0]).toContain('issue=42')
      expect(last[0]).toContain('profile=ops-logs')
      expect(last[0]).toContain('kind=worker.done')
      expect(last[0]).toContain('agent=ops-logs')
      expect(last[0]).toContain('session=sess-1')
      expect(last[0]).toContain('since=2025-06-01T00')
      expect(last[0]).toContain('limit=200')
      expect(last[1]?.cache).toBe('no-store')
    })
    expect(screen.getByText('日志正文内容')).toBeInTheDocument()
    expect(screen.getByText('第二条')).toBeInTheDocument()
  })

  it('shows a redacted error and clears the list when the logs read fails', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs?')) return jsonResponse({}, 503)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(screen.queryByRole('list', { name: '日志列表' })).toBeEmptyDOMElement()
  })
})

describe('OpsLogs NDJSON export', () => {
  it('downloads the export with the same query and a no-store fetch', async () => {
    const createObjectURL = vi
      .spyOn(URL, 'createObjectURL')
      .mockReturnValue('blob:mock')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const realAppend = document.body.appendChild.bind(document.body)
    let downloaded = ''
    const append = vi.spyOn(document.body, 'appendChild').mockImplementation(((node: Node) => {
      if (node instanceof HTMLAnchorElement && node.download === 'clickvibe-logs.ndjson') {
        downloaded = node.download // jsdom never navigates; recording is enough
        return node
      }
      return realAppend(node)
    }) as unknown as typeof document.body.appendChild)

    const payload = '{"id":"e1"}\n'
    const fetchFn = vi.fn(async (path: string, init?: RequestInit) => {
      if (path.startsWith('/api/logs/export?')) {
        expect(init?.cache).toBe('no-store')
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        return ndjsonResponse(payload)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    const { user } = await renderAndSearch([], fetchFn)
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))

    await waitFor(() => expect(downloaded).toBe('clickvibe-logs.ndjson'))
    expect(createObjectURL).toHaveBeenCalledTimes(1)
    const exported = createObjectURL.mock.calls[0][0] as Blob
    expect(exported).toBeInstanceOf(Blob)
    expect(exported.type).toBe('application/x-ndjson')
    expect(await readBlobText(exported)).toBe(payload)
    expect(revoke).toHaveBeenCalledWith('blob:mock')
    append.mockRestore()
  })

  it('shows a redacted error when the export endpoint fails', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/export?')) return jsonResponse({}, 503)
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
      throw new Error('unexpected fetch: ' + path)
    })
    const { user } = await renderAndSearch([], fetchFn)
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('导出失败（503）')
  })
})

describe('OpsLogs artifact pin', () => {
  function pinFetch(ok: boolean) {
    return vi.fn(async (path: string, init?: RequestInit) => {
      if (path.startsWith('/api/logs?')) {
        return jsonResponse({
          events: [
            makeEvent({
              attachments: [{ digest: 'a'.repeat(64), kind: 'log', status: 'archived', pinned: false }],
            }),
          ],
        })
      }
      if (path.startsWith('/api/logs/artifact/pin?')) {
        expect(init?.method).toBe('POST')
        expect(path).toContain(`digest=${'a'.repeat(64)}`)
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        return ok ? jsonResponse({ ok: true }) : jsonResponse({}, 410)
      }
      throw new Error('unexpected fetch: ' + path)
    })
  }

  it('pins an artifact and flips its attachment state in place', async () => {
    const fetchFn = pinFetch(true)
    const { user } = await renderAndSearch(undefined, fetchFn)
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    const btn = await screen.findByRole('button', { name: '置顶长期保留' })
    await user.click(btn)
    expect(await screen.findByRole('status')).toHaveTextContent('已标记长期保留')
    expect(screen.getByText('已长期保留')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '置顶长期保留' })).not.toBeInTheDocument()
  })

  it('shows a redacted error and keeps the pin affordance when the pin fails', async () => {
    const { user } = await renderAndSearch(undefined, pinFetch(false))
    const btn = await screen.findByRole('button', { name: '置顶长期保留' })
    await user.click(btn)
    expect(await screen.findByText('资源已过期')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '置顶长期保留' })).toBeInTheDocument()
  })
})

describe('OpsLogs collaboration replay', () => {
  it('opens the shared CollabView for a project+issue, closed issues included', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/collaboration?')) {
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        return jsonResponse(collabReport)
      }
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [] })
      throw new Error('unexpected fetch: ' + path)
    })
    const { user } = await renderAndSearch([], fetchFn)

    const collabBtn = screen.getByRole('button', { name: '协作复盘' })
    expect(collabBtn).toBeDisabled() // no issue number yet
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    expect(screen.getByRole('button', { name: '协作复盘' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: '协作复盘' }))

    const view = await screen.findByTestId('collab-view')
    await waitFor(() => expect(view).toHaveTextContent('当前没有进行中的执行'))
    expect(view).toHaveTextContent('工单已关闭')
    expect(view).toHaveTextContent('等待合并')
  })

  it('surfaces the collab read failure redacted without touching the log list', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/collaboration?')) return jsonResponse({}, 503)
      if (path.startsWith('/api/logs?')) return jsonResponse({ events: [makeEvent()] })
      throw new Error('unexpected fetch: ' + path)
    })
    const { user } = await renderAndSearch([makeEvent()], fetchFn)
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '协作复盘' }))
    const view = await screen.findByTestId('collab-view')
    await waitFor(() => expect(view).toHaveTextContent('服务暂时不可用，请稍后重试'))
    expect(screen.getByText('日志正文内容')).toBeInTheDocument()
  })
})
