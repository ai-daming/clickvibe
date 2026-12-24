import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsLogs from './OpsLogs'
import { describeLocate, locateToLogFilters, logLocateToQuery } from './locate'
import { jsonResponse } from '../../test/helpers'
import type { LogEventView } from '../../api/types'

// The 原始日志 ops view (issue #628): the filter form builds one query
// snapshot shared by the list and the NDJSON export, reads ride the
// no-store + redacted-error contract, artifacts pin through
// /api/logs/artifact/pin, and the collaboration & review replay opens by
// project+issue — including a closed historical issue — through the
// shared CollabView.
//
// Issue #646: index-path querying (page=1) with cursor pagination, coverage
// gaps that accumulate across pages (a partial result never pretends to be
// complete), a dedicated cancelled-read wording, cross-entry locate/collab
// wiring through the shell (row clicks only re-emit a locate — this list
// never re-fires its own query), and an export that states its scope
// instead of claiming to match the list's gaps.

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

  it('keeps direct export working before any list query', async () => {
    const user = userEvent.setup()
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/export?')) {
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        expect(path).toContain('page=1')
        return ndjsonResponse('{"id":"e1"}\n')
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    await waitFor(() => expect(createObjectURL).toHaveBeenCalledTimes(1))
    expect(fetchFn.mock.calls.filter(([p]) => String(p).startsWith('/api/logs?'))).toHaveLength(0)
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
    createObjectURL.mockRestore()
    revoke.mockRestore()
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

// ---- Issue #646: index-path querying, pagination, progress gaps, cancel
// ---- wording, cross-entry locate/collab wiring and consistent export.

function indexPage(patch: Record<string, unknown> = {}, events: LogEventView[] = []) {
  return {
    events,
    complete: true,
    coverage: { snapshot: 'v1:1:2', through: '2025-06-01T09:00:00Z' },
    ...patch,
  }
}

describe('OpsLogs index path and pagination (issue #646)', () => {
  it('forces the index path, sends the additive locate filters, and renders gaps when incomplete', async () => {
    const user = userEvent.setup()
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) {
        return jsonResponse(
          indexPage({
            complete: false,
            incomplete: [{ scope: 'demo #42', reason: '归档暂缺' }],
          }, [makeEvent()]),
        )
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.type(screen.getByLabelText('日志调用 ID筛选'), 'call-9')
    await user.type(screen.getByLabelText('日志模型筛选'), 'model-x')
    await user.type(screen.getByLabelText('日志供应商筛选'), 'prov-1')
    await user.type(screen.getByLabelText('日志候选 SHA筛选'), 'c'.repeat(64))
    await user.type(screen.getByLabelText('日志派工轮次 (delegation)筛选'), '3')
    await user.type(screen.getByLabelText('日志正文搜索筛选'), '原文片段')
    await user.click(screen.getByRole('button', { name: '查询日志' }))

    await waitFor(() => expect(screen.getByText('日志正文内容')).toBeInTheDocument())
    const last = fetchFn.mock.calls.filter(([p]) => String(p).startsWith('/api/logs?')).pop() as unknown as [
      string,
      RequestInit | undefined,
    ]
    expect(last[0]).toContain('page=1')
    expect(last[0]).toContain('call=call-9')
    expect(last[0]).toContain('model=model-x')
    expect(last[0]).toContain('provider=prov-1')
    expect(last[0]).toContain('candidate=' + 'c'.repeat(64))
    // The label reads 派工轮次; filling it still queries the delegation key.
    expect(last[0]).toContain('delegation=3')
    expect(last[0]).toContain('q=')
    expect(last[1]?.cache).toBe('no-store')
    // The partial result never pretends to be complete.
    expect(screen.getByRole('status')).toHaveTextContent('本结果未覆盖全部范围')
    expect(screen.getByText('demo #42：归档暂缺')).toBeInTheDocument()
    expect(screen.getByText(/索引覆盖至 2025-06-01T09:00:00Z/)).toBeInTheDocument()
  })

  it('sends digest / message_id / delegation as exact query keys from an incoming locate, one search only', async () => {
    const digest = 'd'.repeat(64)
    const candidate = 'c'.repeat(64)
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        initialLocate={{
          project: 'demo',
          issue: '42',
          digest,
          candidate,
          messageId: 'om_1',
          delegation: 2,
          attempt: 7,
        }}
      />,
    )
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    const calls = fetchFn.mock.calls.filter(([p]) => String(p).startsWith('/api/logs?'))
    expect(calls).toHaveLength(1) // exactly one auto query for the locate
    const path = String(calls[0][0])
    const params = new URLSearchParams(path.split('?')[1])
    expect(params.get('page')).toBe('1')
    expect(params.get('digest')).toBe(digest)
    expect(params.get('candidate')).toBe(candidate)
    expect(params.get('message_id')).toBe('om_1')
    expect(params.get('delegation')).toBe('2')
    expect(params.has('attempt')).toBe(false)
    const banner = screen.getByText(/定位：/)
    expect(banner).toHaveTextContent('原件')
    expect(banner).toHaveTextContent('候选')
    expect(banner).toHaveTextContent('消息 om_1')
    expect(banner).toHaveTextContent('派工第 2 轮')
    expect(banner).toHaveTextContent('尝试 7')
    expect(banner).toHaveTextContent('仅作定位展示，不作为筛选参数')
  })

  it('maps locate fields to exact log query keys without conflating attempt and delegation', () => {
    const digest = 'd'.repeat(64)
    const candidate = 'c'.repeat(64)
    const query = new URLSearchParams(
      logLocateToQuery({
        project: 'demo',
        issue: '42',
        delegation: 2,
        attempt: 9,
        candidate,
        digest,
        messageId: 'om_1',
        call: 'call-1',
        model: 'model-x',
        provider: 'prov-1',
        to: 'tool_call',
        result: 'ok',
        pr: '7',
        commit: 'deadbeef',
        q: '"sess-2"',
      }),
    )
    expect(query.get('delegation')).toBe('2')
    expect(query.get('candidate')).toBe(candidate)
    expect(query.get('digest')).toBe(digest)
    expect(query.get('message_id')).toBe('om_1')
    expect(query.get('call')).toBe('call-1')
    expect(query.get('model')).toBe('model-x')
    expect(query.get('provider')).toBe('prov-1')
    expect(query.get('to')).toBe('tool_call')
    expect(query.get('result')).toBe('ok')
    expect(query.get('pr')).toBe('7')
    expect(query.get('commit')).toBe('deadbeef')
    expect(query.get('q')).toBe('"sess-2"')
    expect(query.has('attempt')).toBe(false)

    const filters = locateToLogFilters({ project: 'demo', issue: '42', delegation: 2, attempt: 9, digest, messageId: 'om_1' })
    expect(filters).toMatchObject({ project: 'demo', issue: '42', delegation: '2', digest, messageId: 'om_1' })
    expect(filters).not.toHaveProperty('attempt')
    expect(describeLocate({ candidate, digest, delegation: 2, attempt: 9, messageId: 'om_1' })).toBe(
      `候选 ${candidate.slice(0, 12)} · 原件 ${digest.slice(0, 12)} · 派工第 2 轮 · 尝试 9 · 消息 om_1`,
    )
  })

  it('appends the next page through the opaque cursor without dropping earlier rows', async () => {
    const user = userEvent.setup()
    const pages = [
      indexPage({ next_cursor: 'tok-1' }, [makeEvent({ id: 'e1', text: '第一页' })]),
      indexPage({ next_cursor: '' }, [makeEvent({ id: 'e2', text: '第二页' })]),
    ]
    let n = 0
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) {
        const p = pages[Math.min(n++, pages.length - 1)]
        if (path.includes('cursor=')) {
          expect(path).toContain('cursor=tok-1')
          expect(path).not.toContain('page=1')
        }
        return jsonResponse(p)
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('第一页')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '加载更早的记录' }))
    expect(await screen.findByText('第二页')).toBeInTheDocument()
    expect(screen.getByText('第一页')).toBeInTheDocument()
    // No third cursor → the button disappears instead of hanging.
    expect(screen.queryByRole('button', { name: '加载更早的记录' })).not.toBeInTheDocument()
  })

  it('keeps paging with next_cursor even when a page came back empty', async () => {
    const user = userEvent.setup()
    const pages = [
      indexPage({ next_cursor: 'tok-1' }, []),
      indexPage({ next_cursor: '' }, [makeEvent({ id: 'e2', text: '更早的记录' })]),
    ]
    let n = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs?')) return jsonResponse(pages[Math.min(n++, pages.length - 1)])
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    // Empty first page, but the cursor says there is more: keep going.
    expect(await screen.findByText('没有符合条件的日志。')).toBeInTheDocument()
    const more = screen.getByRole('button', { name: '加载更早的记录' })
    await user.click(more)
    expect(await screen.findByText('更早的记录')).toBeInTheDocument()
  })

  it('accumulates gaps across pages — an earlier gap survives a complete later page', async () => {
    const user = userEvent.setup()
    const pages = [
      indexPage(
        {
          complete: false,
          incomplete: [{ scope: 'demo #42', reason: '归档暂缺' }],
          next_cursor: 'tok-1',
        },
        [makeEvent({ id: 'e1', text: '第一页' })],
      ),
      indexPage({ complete: true, incomplete: [], next_cursor: '' }, [
        makeEvent({ id: 'e2', text: '第二页' }),
      ]),
    ]
    let n = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(pages[Math.min(n++, pages.length - 1)])),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('第一页')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '加载更早的记录' }))
    expect(await screen.findByText('第二页')).toBeInTheDocument()
    // The first page's gap is still shown; the result never claims completeness.
    expect(screen.getByText('demo #42：归档暂缺')).toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent('本结果未覆盖全部范围')
  })

  it('wording a mid-scan cancellation as an incomplete read, never a complete result', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs?')) return jsonResponse({}, 499)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('查询已取消')
    expect(screen.getByRole('alert')).toHaveTextContent('不完整')
    expect(screen.queryByRole('list', { name: '日志列表' })).toBeEmptyDOMElement()
  })

  it('warns when the export did not cover the whole range without claiming list-gap equality', async () => {
    const user = userEvent.setup()
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const payload = '{"id":"e1"}\n'
    const res = new Response(payload, {
      status: 200,
      headers: {
        'Content-Type': 'application/x-ndjson',
        'X-ClickVibe-Logs-Complete': 'false',
      },
    })
    const blob = new Blob([payload], { type: 'application/x-ndjson' })
    Object.defineProperty(res, 'blob', { value: async () => blob })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs/export?')) {
          expect(path).toContain('page=1')
          return res
        }
        if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, []))
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    expect(await screen.findByRole('status')).toHaveTextContent('导出未覆盖全部范围')
    // Never claims the export's gaps match the list's gaps.
    expect(screen.getByRole('status')).not.toHaveTextContent('与列表的缺口一致')
    expect(revoke).toHaveBeenCalledWith('blob:mock')
    createObjectURL.mockRestore()
    revoke.mockRestore()
  })

  it('states the export scope when the form has drifted from the queried list', async () => {
    const user = userEvent.setup()
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs/export?')) {
          expect(String(path)).toContain('issue=43') // exported the FORM scope
          return ndjsonResponse('{}\n')
        }
        if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, []))
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    // Change the form without re-querying: the list above is still the old query.
    await user.type(screen.getByLabelText('日志工单号筛选'), '43')
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    expect(await screen.findByRole('status')).toHaveTextContent('导出按当前表单条件执行')
    expect(screen.getByRole('status')).toHaveTextContent('可能与上方列表的查询范围不同')
    createObjectURL.mockRestore()
    revoke.mockRestore()
  })
})

describe('OpsLogs cross-entry locate and collab (issue #646)', () => {
  it('shows the incoming locate banner and jumps to the usage view with the current filters', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const onLocate = vi.fn()
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        onLocate={onLocate}
        initialLocate={{ project: 'demo', issue: '42', model: 'model-x', attempt: 2, messageId: 'm-7' }}
      />,
    )
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    const banner = screen.getByText(/定位：/)
    expect(banner).toHaveTextContent('模型 model-x')
    expect(banner).toHaveTextContent('尝试 2')
    expect(banner).toHaveTextContent('消息 m-7')
    await user.click(screen.getByRole('button', { name: '跳到模型用量' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'usage',
      locate: { project: 'demo', issue: '42', agent: undefined, model: 'model-x' },
    })
  })

  it('passes row locates straight to the shell without re-firing a local query', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const onLocate = vi.fn()
    const user = userEvent.setup()
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        onLocate={onLocate}
      />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '按此行定位' }))
    expect(onLocate).toHaveBeenCalledWith({
      view: 'logs',
      locate: expect.objectContaining({ project: 'demo', issue: '42', kind: 'worker.done' }),
    })
    // Still exactly one /api/logs read: no local setFilters + search() fan-out.
    expect(fetchFn.mock.calls.filter(([p]) => String(p).startsWith('/api/logs?'))).toHaveLength(1)
  })

  it('opens the replay panel from initialCollab without touching the log list', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs/collaboration?')) {
          expect(path).toContain('project=demo')
          expect(path).toContain('issue=42')
          return jsonResponse(collabReport)
        }
        if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        initialCollab={{ project: 'demo', issue: '42' }}
      />,
    )
    const view = await screen.findByTestId('collab-view')
    await waitFor(() => expect(view).toHaveTextContent('工单已关闭'))
    expect(screen.getByText('协作与审查复盘 · demo #42')).toBeInTheDocument()
  })
})

describe('OpsLogs scope hygiene (issue #646)', () => {
  it('clears stale rows, pagination and gaps when the shared project changes', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse(
          indexPage(
            {
              complete: false,
              incomplete: [{ scope: 'demo #42', reason: '归档暂缺' }],
              next_cursor: 'tok-1',
            },
            [makeEvent()],
          ),
        ),
      ),
    )
    const view = render(
      <OpsLogs projects={['demo', 'other']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    expect(screen.getByText('demo #42：归档暂缺')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '加载更早的记录' })).toBeInTheDocument()

    // The shell switches the shared project: nothing of the old scope may stay.
    view.rerender(
      <OpsLogs projects={['demo', 'other']} project="other" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    expect(screen.queryByText('日志正文内容')).not.toBeInTheDocument()
    expect(screen.queryByText('本结果未覆盖全部范围')).not.toBeInTheDocument()
    expect(screen.queryByText(/索引覆盖至/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '加载更早的记录' })).not.toBeInTheDocument()
    expect(screen.queryByRole('list', { name: '日志列表' })).toBeEmptyDOMElement()
  })

  it('a new query replaces the previous pagination cursor and gaps', async () => {
    const user = userEvent.setup()
    const narrow = indexPage(
      {
        complete: false,
        incomplete: [{ scope: 'demo #42', reason: '归档暂缺' }],
        next_cursor: 'tok-1',
      },
      [makeEvent({ text: '旧结果' })],
    )
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (String(path).includes('issue=42')) return jsonResponse(narrow)
        return jsonResponse(indexPage({}, [makeEvent({ text: '新结果' })]))
      }),
    )
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        initialLocate={{ project: 'demo', issue: '42' }}
      />,
    )
    expect(await screen.findByText('旧结果')).toBeInTheDocument()
    expect(screen.getByText('demo #42：归档暂缺')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '加载更早的记录' })).toBeInTheDocument()

    await user.clear(screen.getByLabelText('日志工单号筛选'))
    await user.type(screen.getByLabelText('日志工单号筛选'), '1') // issue=1, a new query
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('新结果')).toBeInTheDocument()
    expect(screen.queryByText('旧结果')).not.toBeInTheDocument()
    expect(screen.queryByText(/本结果未覆盖全部范围/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '加载更早的记录' })).not.toBeInTheDocument()
  })

  it('a stale earlier response never overwrites a newer query result', async () => {
    const user = userEvent.setup()
    const gates: { release?: (r: Response) => void } = {}
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (String(path).includes('issue=42')) {
          return jsonResponse(indexPage({}, [makeEvent({ id: 'e2', text: '新结果' })]))
        }
        return new Promise<Response>((resolve) => {
          gates.release = resolve
        })
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    // First query hangs in flight; a second, narrower query is issued.
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('新结果')).toBeInTheDocument()

    // The stale response lands afterwards and must be discarded wholesale.
    gates.release?.(jsonResponse(indexPage({}, [makeEvent({ id: 'e1', text: '过期结果' })])))
    await waitFor(() => {
      expect(screen.queryByText('过期结果')).not.toBeInTheDocument()
    })
    expect(screen.getByText('新结果')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('a stale continuation page never appends to a newer query', async () => {
    const user = userEvent.setup()
    const gates: { release?: (r: Response) => void } = {}
    let first = true
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = String(path)
        if (url.includes('cursor=tok-old')) {
          return new Promise<Response>((resolve) => {
            gates.release = resolve
          })
        }
        if (first) {
          first = false
          return jsonResponse(
            indexPage({ next_cursor: 'tok-old', incomplete: [{ scope: 'demo #42', reason: '旧缺口' }], complete: false }, [
              makeEvent({ id: 'old-1', text: '旧结果' }),
            ]),
          )
        }
        return jsonResponse(indexPage({}, [makeEvent({ id: 'new-1', text: '新结果' })]))
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('旧结果')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '加载更早的记录' }))
    expect(screen.getByRole('button', { name: '加载中…' })).toBeDisabled()

    // Start a fresh query while the old continuation is still in flight.
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('新结果')).toBeInTheDocument()
    expect(screen.queryByText('旧结果')).not.toBeInTheDocument()
    expect(screen.queryByText(/旧缺口/)).not.toBeInTheDocument()

    gates.release?.(
      jsonResponse(indexPage({}, [makeEvent({ id: 'old-2', text: '旧续页' })])),
    )
    await waitFor(() => expect(screen.queryByText('旧续页')).not.toBeInTheDocument())
    expect(screen.getByText('新结果')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '加载更早的记录' })).not.toBeInTheDocument()
  })

  it('a stale response from the old project never lands after switching projects', async () => {
    const user = userEvent.setup()
    const gates: { release?: (r: Response) => void } = {}
    const fetchFn = vi.fn(async (path: string) => {
      const url = String(path)
      if (url.includes('project=demo')) {
        return new Promise<Response>((resolve) => {
          gates.release = resolve
        })
      }
      return jsonResponse(indexPage({}, [makeEvent({ id: 'other-1', text: '新项目结果' })]))
    })
    vi.stubGlobal('fetch', fetchFn)
    const view = render(
      <OpsLogs projects={['demo', 'other']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    view.rerender(
      <OpsLogs projects={['demo', 'other']} project="other" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    expect(screen.getByRole('button', { name: '查询日志' })).toBeEnabled()
    gates.release?.(
      jsonResponse(indexPage({ complete: false, incomplete: [{ scope: 'demo #42', reason: '旧缺口' }] }, [
        makeEvent({ text: '旧项目结果' }),
      ])),
    )
    await waitFor(() => expect(screen.queryByText('旧项目结果')).not.toBeInTheDocument())
    expect(screen.queryByText(/旧缺口/)).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('新项目结果')).toBeInTheDocument()
    const last = String(fetchFn.mock.calls[fetchFn.mock.calls.length - 1][0])
    expect(last).toContain('project=other')
    expect(last).toContain('page=1')
  })
})

describe('OpsLogs project and system scope (issue #848)', () => {
  it('locks a project view query/export to the current project without offering all projects', async () => {
    const user = userEvent.setup()
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs/export?')) return ndjsonResponse('{"id":"e1"}\n')
      if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs
        projects={['demo', 'other']}
        project="demo"
        lockedProject
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
      />,
    )
    expect(screen.getByTestId('logs-scope')).toHaveTextContent('项目观察 · 当前项目：demo')
    const select = screen.getByLabelText('日志项目筛选') as HTMLSelectElement
    expect(select).toBeDisabled()
    expect(select).toHaveValue('demo')
    expect(within(select).queryByRole('option', { name: '全部项目' })).not.toBeInTheDocument()
    expect(within(select).queryByRole('option', { name: 'other' })).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    const logCall = fetchFn.mock.calls.find(([p]) => String(p).startsWith('/api/logs?'))?.[0]
    expect(String(logCall)).toContain('project=demo')
    expect(String(logCall)).not.toContain('project=other')

    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    await waitFor(() => expect(createObjectURL).toHaveBeenCalled())
    const exportCall = fetchFn.mock.calls.find(([p]) => String(p).startsWith('/api/logs/export?'))?.[0]
    expect(String(exportCall)).toContain('project=demo')
    expect(String(exportCall)).toContain('page=1')
    createObjectURL.mockRestore()
    revoke.mockRestore()
  })

  it('blocks project-scoped queries when no project is available instead of falling back to all projects', async () => {
    const fetchFn = vi.fn(async () => {
      throw new Error('fetch should not be called')
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs
        projects={[]}
        project=""
        lockedProject
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
      />,
    )
    expect(await screen.findByRole('alert')).toHaveTextContent('当前项目不可用')
    expect(screen.getByRole('button', { name: '查询日志' })).toBeDisabled()
    expect(screen.getByRole('button', { name: '导出 NDJSON' })).toBeDisabled()
    expect(fetchFn).not.toHaveBeenCalled()
  })

  it('filters the system view by source project and clears an inapplicable locate when the source changes', async () => {
    const user = userEvent.setup()
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const initialLocate = { project: 'demo', issue: '42', agent: 'alice', attempt: 2 }
    let selectedSource = ''
    const onProjectChange = (p: string) => {
      selectedSource = p
    }
    const view = render(
      <OpsLogs
        projects={['demo', 'other']}
        project="demo"
        onProjectChange={onProjectChange}
        onOpenIssue={() => {}}
        initialLocate={initialLocate}
      />,
    )
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    expect(screen.getByText(/定位：/)).toHaveTextContent('尝试 2')
    expect(screen.getByLabelText('日志工单号筛选')).toHaveValue('42')
    expect(screen.getByLabelText('日志Agent筛选')).toHaveValue('alice')
    expect(screen.getByTestId('logs-query-scope')).toHaveTextContent(
      '项目 demo · 工单 #42 · 成员 alice',
    )

    // The parent source changed without clearing the old initialLocate prop:
    // this view must still drop the old targeting and its conditions.
    view.rerender(
      <OpsLogs
        projects={['demo', 'other']}
        project="other"
        onProjectChange={onProjectChange}
        onOpenIssue={() => {}}
        initialLocate={initialLocate}
      />,
    )
    expect(screen.queryByText(/定位：/)).not.toBeInTheDocument()
    expect(screen.getByLabelText('日志工单号筛选')).toHaveValue('')
    expect(screen.getByLabelText('日志Agent筛选')).toHaveValue('')
    expect(screen.queryByText('日志正文内容')).not.toBeInTheDocument()
    expect(screen.queryByTestId('logs-query-scope')).not.toBeInTheDocument()

    // Selecting a source in system scope is handed to the shared scope owner.
    await user.selectOptions(screen.getByLabelText('日志项目筛选'), 'demo')
    expect(selectedSource).toBe('demo')
  })

  it('shows explicit validation diagnostics for unscoped body search and invalid ranges without fetching', async () => {
    const user = userEvent.setup()
    const fetchFn = vi.fn(async () => jsonResponse(indexPage({}, [])))
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs projects={['demo']} project="" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.type(screen.getByLabelText('日志正文搜索筛选'), 'needle')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      '搜索日志正文前，请先选择来源项目或填写工单号。',
    )
    expect(fetchFn).not.toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: '重置筛选' }))
    await user.type(screen.getByLabelText('日志起始时间筛选'), '2025-06-02T00:00:00Z')
    await user.type(screen.getByLabelText('日志截止时间筛选'), '2025-06-01T00:00:00Z')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('截止时间不能早于起始时间')
    expect(fetchFn).not.toHaveBeenCalled()
  })

  it('reports the actual query scope when an exact locate returns no records, never as no execution', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, []))
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        initialLocate={{ project: 'demo', issue: '42', call: 'call-9', attempt: 3 }}
      />,
    )
    expect(await screen.findByText('没有符合条件的日志。')).toBeInTheDocument()
    expect(screen.getByTestId('logs-query-scope')).toHaveTextContent(
      '项目 demo · 工单 #42 · 调用 call-9',
    )
    expect(screen.getByText(/不代表该范围内没有执行记录/)).toBeInTheDocument()
    expect(screen.getByText(/精确定位未命中/)).toBeInTheDocument()
    expect(screen.getByText(/定位：/)).toHaveTextContent('尝试 3')
  })

  it('keeps a read failure scoped to the request and preserves loaded rows on a failed continuation', async () => {
    const user = userEvent.setup()
    let call = 0
    const fetchFn = vi.fn(async (path: string) => {
      if (!path.startsWith('/api/logs?')) throw new Error('unexpected fetch: ' + path)
      call++
      if (call === 1) {
        return jsonResponse(
          indexPage({ next_cursor: 'tok-1' }, [makeEvent({ id: 'e1', text: '已加载的记录' })]),
        )
      }
      return jsonResponse({}, 499)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('已加载的记录')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '加载更早的记录' }))
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('查询已取消')
    expect(alert).toHaveTextContent('上方已加载的记录仍保留')
    expect(alert).toHaveTextContent('请求 GET /api/logs · 查询范围：项目 demo · 工单 #42')
    expect(screen.getByText('已加载的记录')).toBeInTheDocument()
  })

  it('scopes export failures and shows gap ranges without treating them as no execution', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path.startsWith('/api/logs/export?')) return jsonResponse({}, 503)
        if (path.startsWith('/api/logs?')) {
          return jsonResponse(
            indexPage(
              {
                complete: false,
                incomplete: [
                  { scope: 'demo #42', reason: '归档缺失', from: '2025-06-01T08:00:00Z', to: '2025-06-01T09:00:00Z' },
                ],
              },
              [makeEvent()],
            ),
          )
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(
      <OpsLogs projects={['demo']} project="demo" onProjectChange={() => {}} onOpenIssue={() => {}} />,
    )
    await user.type(screen.getByLabelText('日志工单号筛选'), '42')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    expect(screen.getByRole('status')).toHaveTextContent(
      'demo #42（2025-06-01T08:00:00Z – 2025-06-01T09:00:00Z）：归档缺失',
    )
    expect(screen.getByRole('status')).toHaveTextContent('未覆盖范围不代表没有执行')
    await user.click(screen.getByRole('button', { name: '导出 NDJSON' }))
    expect(await screen.findByRole('alert')).toHaveTextContent(
      '导出失败（503），请稍后重试（导出范围：项目 demo · 工单 #42）',
    )
  })

  it('clears the locate banner, filters and results on reset, then queries the current project', async () => {
    const user = userEvent.setup()
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/logs?')) return jsonResponse(indexPage({}, [makeEvent()]))
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsLogs
        projects={['demo']}
        project="demo"
        onProjectChange={() => {}}
        onOpenIssue={() => {}}
        initialLocate={{ project: 'demo', issue: '42', call: 'call-7' }}
      />,
    )
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '重置筛选' }))
    expect(screen.queryByText(/定位：/)).not.toBeInTheDocument()
    expect(screen.queryByText('日志正文内容')).not.toBeInTheDocument()
    expect(screen.getByLabelText('日志工单号筛选')).toHaveValue('')
    await user.click(screen.getByRole('button', { name: '查询日志' }))
    expect(await screen.findByText('日志正文内容')).toBeInTheDocument()
    const last = String(fetchFn.mock.calls[fetchFn.mock.calls.length - 1][0])
    expect(last).toContain('project=demo')
    expect(last).not.toContain('issue=42')
  })
})
