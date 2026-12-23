import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import LogList from './LogList'
import { describeLocate, type LogLocate } from './locate'
import { jsonResponse } from '../../test/helpers'
import type { LogAttachmentView, LogEventView, LogJournalView, LogOriginalView } from '../../api/types'

type LocateFacts = LogLocate & { delegation?: number; digest?: string; attempt?: number }

// On-demand original expansion and row locate facts for the shared log list
// (issue #646). The list never fetches a body until a row is expanded; an
// expansion reads exactly GET /api/logs/event for that project+issue+id,
// isolates every failure (permission, missing/invisible, expired, corrupt,
// network, cancel, malformed/mismatched payload), preserves pin state and
// downloads verified attachments/journal files through their own URLs.

const DIGEST = 'a'.repeat(64)
const CANDIDATE = '1'.repeat(40)

function makeEvent(patch: Partial<LogEventView> = {}): LogEventView {
  return {
    id: 'e1',
    time: '2025-06-01T08:00:00Z',
    kind: 'command',
    agent: 'dev',
    role: 'worker',
    text: '',
    text_omitted: true,
    summary: '索引摘要',
    project: 'demo',
    issue: '42',
    ...patch,
  }
}

function originalFixture(
  event: LogEventView,
  patch: Partial<LogOriginalView> = {},
): LogOriginalView {
  return {
    event: {
      ...event,
      text: event.text || '展开后的完整原文',
      text_omitted: undefined,
      summary: undefined,
    },
    origin: { storage: 'online', phase: 'online', size: 16 },
    attachments: [],
    ...patch,
  }
}

function blobResponse(payload: string, type = 'application/octet-stream'): Response {
  const blob = new Blob([payload], { type })
  const response = new Response(payload, {
    status: 200,
    headers: { 'Content-Type': type },
  })
  Object.defineProperty(response, 'blob', { value: async () => blob })
  return response
}

function captureDownload() {
  const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock')
  const revokeObjectURL = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
  const realAppend = document.body.appendChild.bind(document.body)
  let downloaded = ''
  const append = vi.spyOn(document.body, 'appendChild').mockImplementation(((node: Node) => {
    if (node instanceof HTMLAnchorElement) {
      downloaded = node.download
      return node
    }
    return realAppend(node)
  }) as typeof document.body.appendChild)
  return {
    createObjectURL,
    revokeObjectURL,
    append,
    name: () => downloaded,
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

function row(id: string, project = 'demo', issue = '42') {
  return screen.getByTestId(`log-row-${project}-${issue}-${id}`)
}

function requestOriginal(id: string, project = 'demo', issue = '42') {
  return `/api/logs/event?project=${project}&issue=${issue}&id=${id}`
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('LogList on-demand original expansion', () => {
  it('shows only the index summary until expand, then fetches the scoped original', async () => {
    const user = userEvent.setup()
    const indexEvent = makeEvent({ summary: '只应显示摘要', origin: { storage: 'segment', phase: 'compressed', segment: 'seg-000001.json.zst' } })
    const fullEvent = { ...indexEvent, text: '完整原文内容', summary: undefined, text_omitted: undefined }
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe(requestOriginal('e1'))
      expect(init?.cache).toBe('no-store')
      return jsonResponse({
        event: fullEvent,
        origin: { storage: 'segment', phase: 'compressed', segment: 'seg-000001.json.zst', size: 100 },
        attachments: [],
      })
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<LogList events={[indexEvent]} />)

    expect(screen.getByText('摘要：只应显示摘要')).toBeInTheDocument()
    expect(screen.queryByText('完整原文内容')).not.toBeInTheDocument()
    expect(fetchMock).not.toHaveBeenCalled()

    await user.click(screen.getByRole('button', { name: '展开原文' }))
    expect(await screen.findByText('完整原文内容')).toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    const panel = screen.getByTestId('log-original')
    expect(within(panel).getByText('工单归档分段')).toBeInTheDocument()
    expect(within(panel).getByText('seg-000001.json.zst')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '收起原文' }))
    expect(screen.queryByTestId('log-original')).not.toBeInTheDocument()
  })

  it('expands command output with full recorded identifiers, audit receipt and CI failure tail', async () => {
    const user = userEvent.setup()
    const commit = '2'.repeat(40)
    const indexEvent = makeEvent({
      summary: 'command summary',
      to: 'Bash',
      call: 'call-1',
      provider: 'prov-x',
      model: 'model-x',
      result: 'ok',
      pr: 'org/repo#9',
      candidate: CANDIDATE,
      commits: [commit],
      review_round: 2,
      audit: {
        source: 'web',
        entry: 'web_actions',
        actor: 'alice',
        request_id: 'req-1',
        message_id: 'msg-1',
        outcome: 'accepted',
        reason: 'ok',
        effect: 'applied',
        ci: {
          head: CANDIDATE,
          note: 'checks failed',
          failed: [
            { job: 'unit-tests', cause: 'exit 1', log: 'FAIL TestFoo', url: 'https://example.test/run/1' },
          ],
        },
      },
    })
    const fullEvent = {
      ...indexEvent,
      text: 'go test ./...\nFAIL TestFoo',
      text_omitted: undefined,
      summary: undefined,
    }
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          event: fullEvent,
          origin: { storage: 'archive', phase: 'compressed', archive: 'archive.json.gz', size: 2048 },
          attachments: [],
        }),
      ),
    )
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')

    expect(within(panel).getByText('命令与输出')).toBeInTheDocument()
    expect(within(panel).getByText(/go test \.\/\.\.\./)).toBeInTheDocument()
    expect(within(panel).getAllByText('Bash').length).toBeGreaterThan(0)
    expect(within(panel).getByText('call-1')).toBeInTheDocument()
    expect(within(panel).getByText('model-x')).toBeInTheDocument()
    expect(within(panel).getAllByText(CANDIDATE).length).toBeGreaterThan(0)
    expect(within(panel).getByText(commit)).toBeInTheDocument()
    expect(within(panel).getAllByText('第 2 轮').length).toBeGreaterThan(0)
    expect(within(panel).getByText('alice')).toBeInTheDocument()
    expect(within(panel).getByText('req-1')).toBeInTheDocument()
    expect(within(panel).getByText('msg-1')).toBeInTheDocument()
    expect(within(panel).getByText('applied')).toBeInTheDocument()
    expect(within(panel).getByText(/unit-tests/)).toHaveTextContent('exit 1')
    expect(within(panel).getByText(/unit-tests/)).toHaveTextContent('FAIL TestFoo')
    expect(within(panel).getByText(/unit-tests/)).toHaveTextContent('https://example.test/run/1')
  })

  it('renders the journal projection, explicit gaps and isolated file states/downloads', async () => {
    const user = userEvent.setup()
    const journal: LogJournalView = {
      version: 1,
      kind: 'check',
      member: 'dev',
      role: 'worker',
      session: 'sess-1',
      delegation: 2,
      launch: 4,
      attempt: 1,
      instance: 'inst-1',
      cli: 'codex',
      model: 'gpt-x',
      argv_key: 'argv-hash',
      started_at: '2025-06-01T08:00:00Z',
      ended_at: '2025-06-01T08:00:02Z',
      outcome: 'interrupted',
      cause: 'command exited 1',
      gaps: ['stdout was streamed live; no full-file checksum captured'],
      files: [
        {
          rel: 'bodies/stdout.raw',
          digest: DIGEST,
          size: 2048,
          status: 'online',
          download_url: `/api/logs/artifact?project=demo&issue=42&digest=${DIGEST}`,
        },
        { rel: 'bodies/stderr.raw', digest: 'b'.repeat(64), status: 'missing' },
        { rel: 'bodies/report.json', digest: 'c'.repeat(64), status: 'corrupt' },
      ],
    }
    const indexEvent = makeEvent({ kind: 'journal', summary: 'journal summary', delegation: 2 })
    const fullEvent = {
      ...indexEvent,
      text: '{"version":1,"kind":"check","outcome":"interrupted"}',
      text_omitted: undefined,
      summary: undefined,
    }
    const download = captureDownload()
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      if (path === requestOriginal('e1')) {
        return jsonResponse({
          event: fullEvent,
          origin: { storage: 'archive', phase: 'compressed', archive: 'archive.json.gz' },
          attachments: [],
          journal,
        })
      }
      if (path === journal.files?.[0].download_url) {
        expect(init?.cache).toBe('no-store')
        return blobResponse('full stdout bytes')
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    const journalPanel = within(panel).getByTestId('log-journal')

    expect(within(journalPanel).getByText('检查输出证据（check）')).toBeInTheDocument()
    expect(within(journalPanel).getByText('第 2 轮')).toBeInTheDocument()
    expect(within(journalPanel).getByText('4')).toBeInTheDocument()
    expect(within(journalPanel).getByText('1')).toBeInTheDocument()
    expect(within(journalPanel).getByText('inst-1')).toBeInTheDocument()
    expect(within(journalPanel).getByText('codex')).toBeInTheDocument()
    expect(within(journalPanel).getByText('gpt-x')).toBeInTheDocument()
    expect(within(journalPanel).getByText('已中断（interrupted）')).toBeInTheDocument()
    expect(within(journalPanel).getByText('command exited 1')).toBeInTheDocument()
    expect(
      within(journalPanel).getByText('stdout was streamed live; no full-file checksum captured'),
    ).toBeInTheDocument()

    expect(within(journalPanel).getByText('bodies/stdout.raw')).toBeInTheDocument()
    expect(within(journalPanel).getByText('在线（可下载）')).toBeInTheDocument()
    expect(within(journalPanel).getByText('bodies/stderr.raw')).toBeInTheDocument()
    expect(within(journalPanel).getByText('bodies/report.json')).toBeInTheDocument()
    expect(within(journalPanel).getByText('缺失')).toBeInTheDocument()
    expect(within(journalPanel).getByText('损坏')).toBeInTheDocument()
    expect(within(journalPanel).getByText('原件缺失，无法下载。')).toBeInTheDocument()
    expect(within(journalPanel).getByText('原件损坏，无法下载。')).toBeInTheDocument()
    expect(within(journalPanel).queryByRole('button', { name: '下载 stderr.raw' })).not.toBeInTheDocument()
    expect(within(journalPanel).queryByRole('button', { name: '下载 report.json' })).not.toBeInTheDocument()

    await user.click(within(journalPanel).getByRole('button', { name: '下载 stdout.raw' }))
    await waitFor(() => expect(download.name()).toBe('stdout.raw'))
    expect(download.createObjectURL).toHaveBeenCalledTimes(1)
    expect((download.createObjectURL.mock.calls[0][0] as Blob).type).toBe('application/octet-stream')
    expect(download.revokeObjectURL).toHaveBeenCalledWith('blob:mock')
    expect(fetchMock).toHaveBeenCalledWith(
      journal.files?.[0].download_url,
      expect.objectContaining({ cache: 'no-store' }),
    )
  })

  it('keeps an attachment download failure local while the original body stays readable', async () => {
    const user = userEvent.setup()
    const digest = 'd'.repeat(64)
    const attachment: LogAttachmentView = {
      digest,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: false,
      size: 10,
      download_url: `/api/logs/artifact?project=demo&issue=42&digest=${digest}`,
    }
    const indexEvent = makeEvent({ kind: 'artifact', to: digest, text: 'delivery/report.txt', attachments: [attachment] })
    const fullEvent = { ...indexEvent, text_omitted: undefined, summary: undefined }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === requestOriginal('e1')) {
          return jsonResponse({
            event: fullEvent,
            origin: { storage: 'artifact', phase: 'online', digest, path: 'delivery/report.txt', size: 10 },
            attachments: [attachment],
          })
        }
        if (path === attachment.download_url) return jsonResponse({ error: 'gone secret' }, 410)
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(within(panel).getAllByText('delivery/report.txt').length).toBeGreaterThan(0)

    await user.click(within(panel).getByRole('button', { name: '下载 report.txt' }))
    expect(await within(panel).findByRole('alert')).toHaveTextContent('原件已过期，无法下载')
    expect(within(panel).queryByText('gone secret')).not.toBeInTheDocument()
    expect(within(panel).getAllByText('delivery/report.txt').length).toBeGreaterThan(0)
    expect(within(panel).getByRole('button', { name: '重试下载 report.txt' })).toBeInTheDocument()
  })

  it('shows explicit expired/missing/corrupt attachment states without offering a download', async () => {
    const user = userEvent.setup()
    for (const status of ['expired', 'missing', 'corrupt']) {
      const digest = 'e'.repeat(64)
      const attachment: LogAttachmentView = {
        digest,
        kind: 'artifact',
        path: `delivery/${status}.txt`,
        status,
        download_url: `/api/logs/artifact?project=demo&issue=42&digest=${digest}`,
      }
      const indexEvent = makeEvent({ kind: 'artifact', to: digest, text: `delivery/${status}.txt`, attachments: [attachment] })
      vi.stubGlobal(
        'fetch',
        vi.fn(async () =>
          jsonResponse({
            event: { ...indexEvent, text: '原文可读', text_omitted: undefined, summary: undefined },
            origin: { storage: 'artifact', digest, path: `delivery/${status}.txt` },
            attachments: [attachment],
          }),
        ),
      )
      const { unmount } = render(<LogList events={[indexEvent]} />)
      await user.click(screen.getByRole('button', { name: '展开原文' }))
      const panel = await screen.findByTestId('log-original')
      const expected = {
        expired: '原件已过期，无法下载。',
        missing: '原件缺失，无法下载。',
        corrupt: '原件已损坏，无法下载。',
      }[status]
      expect(within(panel).getByText(expected as string)).toBeInTheDocument()
      expect(within(panel).queryByRole('button', { name: /下载/ })).not.toBeInTheDocument()
      unmount()
    }
  })
})

describe('LogList original failure isolation and cancellation', () => {
  it.each([
    [401, '登录状态已失效，请重新认证后再试'],
    [403, '没有查看此记录的权限'],
    [404, '未找到该记录（可能已缺失或当前不可见）'],
    [410, '该记录的原件已过期'],
    [500, '读取原文失败，原件可能损坏或暂时不可读'],
    [503, '服务暂时不可用，请稍后重试'],
  ])('isolates HTTP %i as %s without echoing server bodies', async (status, message) => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ error: 'private server detail /secret/path' }, status)),
    )
    render(<LogList events={[makeEvent({ text: '索引摘要' })]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(await within(panel).findByRole('alert')).toHaveTextContent(message)
    expect(panel.textContent).not.toContain('private server detail')
    expect(panel.textContent).not.toContain('/secret/path')
    expect(within(panel).getByRole('button', { name: '重试' })).toBeInTheDocument()
  })

  it('shows a redacted error and recovers on retry', async () => {
    const user = userEvent.setup()
    let attempt = 0
    const indexEvent = makeEvent()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        attempt++
        if (attempt === 1) return jsonResponse({ error: 'private detail' }, 503)
        return jsonResponse({
          event: { ...indexEvent, text: '重试后的完整原文', text_omitted: undefined, summary: undefined },
          origin: { storage: 'online' },
          attachments: [],
        })
      }),
    )
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(await within(panel).findByRole('alert')).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(panel.textContent).not.toContain('private detail')
    expect(panel.textContent).not.toContain('重试后的完整原文')

    await user.click(within(panel).getByRole('button', { name: '重试' }))
    expect(await within(panel).findByText('重试后的完整原文')).toBeInTheDocument()
    expect(within(panel).queryByRole('alert')).not.toBeInTheDocument()
    expect(attempt).toBe(2)
  })

  it('shows a network failure and keeps another row expandable', async () => {
    const user = userEvent.setup()
    const bad = makeEvent({ id: 'bad', summary: '坏行摘要' })
    const good = makeEvent({ id: 'good', summary: '好行摘要' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === requestOriginal('bad')) throw new TypeError('Failed to fetch')
        if (path === requestOriginal('good')) {
          return jsonResponse(originalFixture({ ...good, text: '好行完整原文' }))
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<LogList events={[bad, good]} />)

    await user.click(within(row('bad')).getByRole('button', { name: '展开原文' }))
    const badPanel = within(row('bad')).getByTestId('log-original')
    expect(await within(badPanel).findByRole('alert')).toHaveTextContent('网络异常，请检查网络连接后重试')

    await user.click(within(row('good')).getByRole('button', { name: '展开原文' }))
    expect(await within(row('good')).findByText('好行完整原文')).toBeInTheDocument()
    expect(within(badPanel).getByRole('alert')).toBeInTheDocument()
  })

  it('rejects a mismatched or malformed response instead of displaying it', async () => {
    const user = userEvent.setup()
    const indexEvent = makeEvent()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          event: { ...indexEvent, id: 'other-event', text: '不应串到当前行的内容', text_omitted: undefined },
          origin: { storage: 'online' },
          attachments: [],
        }),
      ),
    )
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(await within(panel).findByRole('alert')).toHaveTextContent(
      '读取到的原文响应与当前记录不一致或格式无效，已忽略',
    )
    expect(panel.textContent).not.toContain('不应串到当前行的内容')
  })

  it('cancels an in-flight original request and ignores its late response', async () => {
    const user = userEvent.setup()
    const pending = deferred<Response>()
    let signal: AbortSignal | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn((_path: string, init?: RequestInit) => {
        signal = init?.signal ?? undefined
        return pending.promise
      }),
    )
    render(<LogList events={[makeEvent()]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    expect(await screen.findByText('正在读取原文…')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '取消加载' }))

    expect(screen.getByText(/已取消加载原文/)).toBeInTheDocument()
    expect(signal?.aborted).toBe(true)
    await act(async () => {
      pending.resolve(jsonResponse(originalFixture(makeEvent(), {
        event: { ...makeEvent(), text: '取消后的迟到原文', text_omitted: undefined, summary: undefined },
      })))
      await pending.promise
      await new Promise((r) => setTimeout(r, 0))
    })
    expect(screen.queryByText('取消后的迟到原文')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重新加载' })).toBeInTheDocument()
  })

  it('drops a late response from the previous row after the list switches', async () => {
    const user = userEvent.setup()
    const oldPending = deferred<Response>()
    const oldRow = makeEvent({ id: 'old', summary: '旧行摘要' })
    const newRow = makeEvent({ id: 'new', summary: '新行摘要' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === requestOriginal('old')) return oldPending.promise
        if (path === requestOriginal('new')) {
          return jsonResponse({
            event: { ...newRow, text: '新行完整原文', text_omitted: undefined, summary: undefined },
            origin: { storage: 'online' },
            attachments: [],
          })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    const { rerender } = render(<LogList events={[oldRow]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    expect(await screen.findByText('正在读取原文…')).toBeInTheDocument()

    rerender(<LogList events={[newRow]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    expect(await screen.findByText('新行完整原文')).toBeInTheDocument()

    await act(async () => {
      oldPending.resolve(jsonResponse({
        event: { ...oldRow, text: '旧行迟到原文', text_omitted: undefined, summary: undefined },
        origin: { storage: 'online' },
        attachments: [],
      }))
      await oldPending.promise
      await new Promise((r) => setTimeout(r, 0))
    })
    expect(screen.queryByText('旧行迟到原文')).not.toBeInTheDocument()
    expect(screen.getByText('新行完整原文')).toBeInTheDocument()
  })

  it('distinguishes an authentic empty body from missing/compacted text', async () => {
    const user = userEvent.setup()
    const empty = makeEvent({ id: 'empty', summary: '空正文' })
    const missing = makeEvent({ id: 'missing', summary: '缺失正文' })
    const compacted = makeEvent({ id: 'compacted', summary: '旧版精简' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        if (path === requestOriginal('empty')) {
          return jsonResponse({
            event: { ...empty, text: '', text_omitted: undefined, summary: undefined, archive_phase: 'compressed' },
            origin: { storage: 'online' },
            attachments: [],
          })
        }
        if (path === requestOriginal('missing')) {
          return jsonResponse({
            event: { ...missing, text: '', text_omitted: undefined, summary: undefined },
            origin: { storage: 'missing' },
            attachments: [],
          })
        }
        if (path === requestOriginal('compacted')) {
          return jsonResponse({
            event: {
              ...compacted,
              text: '',
              text_omitted: undefined,
              summary: undefined,
              archive_phase: 'compacted',
            },
            origin: { storage: 'archive', archive: 'archive.json.gz' },
            attachments: [],
          })
        }
        throw new Error('unexpected fetch: ' + path)
      }),
    )
    render(<LogList events={[empty, missing, compacted]} />)
    for (const id of ['empty', 'missing', 'compacted']) {
      await user.click(within(row(id)).getByRole('button', { name: '展开原文' }))
    }
    const emptyPanel = within(row('empty')).getByTestId('log-original')
    const missingPanel = within(row('missing')).getByTestId('log-original')
    const compactedPanel = within(row('compacted')).getByTestId('log-original')

    expect(within(emptyPanel).getByText('已读取该记录，正文为空。')).toBeInTheDocument()
    expect(within(emptyPanel).queryByText(/原文缺失/)).not.toBeInTheDocument()
    expect(within(missingPanel).getByText(/原文缺失/)).toBeInTheDocument()
    expect(within(missingPanel).queryByText('已读取该记录，正文为空。')).not.toBeInTheDocument()
    expect(within(compactedPanel).getByText(/旧版精简记录未保留原文/)).toBeInTheDocument()
    expect(within(compactedPanel).queryByText('已读取该记录，正文为空。')).not.toBeInTheDocument()
  })
})

describe('LogList attachment pin retention', () => {
  it('pins an expanded attachment and keeps the state local on success', async () => {
    const user = userEvent.setup()
    const attachment: LogAttachmentView = {
      digest: DIGEST,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: false,
      download_url: `/api/logs/artifact?project=demo&issue=42&digest=${DIGEST}`,
    }
    const indexEvent = makeEvent({ kind: 'artifact', to: DIGEST, text: 'delivery/report.txt', attachments: [attachment] })
    const onPin = vi.fn(async () => {})
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          event: { ...indexEvent, text: 'report bytes', text_omitted: undefined, summary: undefined },
          origin: { storage: 'artifact', digest: DIGEST, path: 'delivery/report.txt' },
          attachments: [attachment],
        }),
      ),
    )
    render(<LogList events={[indexEvent]} onPin={onPin} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    await user.click(within(panel).getByRole('button', { name: '置顶长期保留' }))

    expect(onPin).toHaveBeenCalledTimes(1)
    expect(onPin).toHaveBeenCalledWith(
      expect.objectContaining({ id: 'e1', project: 'demo', issue: '42' }),
      expect.objectContaining({ digest: DIGEST }),
      0,
    )
    expect(await within(panel).findByText('已长期保留')).toBeInTheDocument()
    expect(within(panel).queryByRole('button', { name: '置顶长期保留' })).not.toBeInTheDocument()
  })

  it('keeps the pin affordance and shows a local alert when pinning fails', async () => {
    const user = userEvent.setup()
    const attachment: LogAttachmentView = {
      digest: DIGEST,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: false,
      download_url: `/api/logs/artifact?project=demo&issue=42&digest=${DIGEST}`,
    }
    const indexEvent = makeEvent({ kind: 'artifact', to: DIGEST, text: 'delivery/report.txt', attachments: [attachment] })
    const onPin = vi.fn(async () => {
      throw new Error('资源已过期')
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          event: { ...indexEvent, text: 'report bytes', text_omitted: undefined, summary: undefined },
          origin: { storage: 'artifact', digest: DIGEST, path: 'delivery/report.txt' },
          attachments: [attachment],
        }),
      ),
    )
    render(<LogList events={[indexEvent]} onPin={onPin} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    await user.click(within(panel).getByRole('button', { name: '置顶长期保留' }))

    expect(await within(panel).findByRole('alert')).toHaveTextContent('资源已过期')
    expect(within(panel).getByRole('button', { name: '置顶长期保留' })).toBeInTheDocument()
    expect(within(panel).getByText('report bytes')).toBeInTheDocument()
  })

  it('shows an already-pinned attachment as retained without a pin button', async () => {
    const user = userEvent.setup()
    const attachment: LogAttachmentView = {
      digest: DIGEST,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: true,
      download_url: `/api/logs/artifact?project=demo&issue=42&digest=${DIGEST}`,
    }
    const indexEvent = makeEvent({ kind: 'artifact', to: DIGEST, text: 'delivery/report.txt', attachments: [attachment] })
    const onPin = vi.fn(async () => {})
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({
          event: { ...indexEvent, text: 'report bytes', text_omitted: undefined, summary: undefined },
          origin: { storage: 'artifact', digest: DIGEST, path: 'delivery/report.txt' },
          attachments: [attachment],
        }),
      ),
    )
    render(<LogList events={[indexEvent]} onPin={onPin} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(within(panel).getByText('已长期保留')).toBeInTheDocument()
    expect(within(panel).queryByRole('button', { name: '置顶长期保留' })).not.toBeInTheDocument()
  })
})

describe('LogList locate facts (candidate SHA vs original digest, delegation vs attempt)', () => {
  it('separates candidate SHA, original digest, delegation and real attempt', () => {
    const facts: LocateFacts = {
      candidate: CANDIDATE,
      digest: DIGEST,
      delegation: 2,
      attempt: 1,
    }
    const text = describeLocate(facts)
    expect(text).toContain(`候选 ${CANDIDATE.slice(0, 12)}`)
    expect(text).toContain(`原件 ${DIGEST.slice(0, 12)}`)
    expect(text).toContain('派工第 2 轮')
    expect(text).toContain('尝试 1')
    expect(text).not.toContain(`原件 ${CANDIDATE.slice(0, 12)}`)
    expect(text).not.toContain(`候选 ${DIGEST.slice(0, 12)}`)
  })

  it('emits delegation on row locate and digest on artifact locate, never conflating them', async () => {
    const user = userEvent.setup()
    const attachment: LogAttachmentView = {
      digest: DIGEST,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: false,
      download_url: `/api/logs/artifact?project=demo&issue=42&digest=${DIGEST}`,
    }
    const event = makeEvent({
      kind: 'artifact',
      to: DIGEST,
      text: 'delivery/report.txt',
      candidate: CANDIDATE,
      delegation: 2,
      session: 'sess-1',
      agent: 'dev',
      attachments: [attachment],
    })
    const onLocate = vi.fn()
    render(<LogList events={[event]} onLocate={onLocate} />)

    expect(screen.getByText('派工第 2 轮')).toBeInTheDocument()
    expect(screen.queryByText(/尝试 2/)).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '按此行定位' }))
    const rowLocate = onLocate.mock.calls[0][0] as LocateFacts
    expect(rowLocate).toMatchObject({
      project: 'demo',
      issue: '42',
      delegation: 2,
      candidate: CANDIDATE,
      session: 'sess-1',
      kind: 'artifact',
      agent: 'dev',
    })
    expect(rowLocate.digest).toBeUndefined()
    expect(rowLocate.attempt).toBeUndefined()

    await user.click(screen.getByRole('button', { name: '按原件定位' }))
    const artifactLocate = onLocate.mock.calls[1][0] as LocateFacts
    expect(artifactLocate.digest).toBe(DIGEST)
    expect(artifactLocate.candidate).toBe(CANDIDATE)
    expect(artifactLocate.delegation).toBe(2)
    expect(artifactLocate.attempt).toBeUndefined()
    expect(artifactLocate.candidate).not.toBe(artifactLocate.digest)
  })

  it('never turns a row without a candidate SHA into one by reusing an attachment digest', async () => {
    const user = userEvent.setup()
    const attachment: LogAttachmentView = {
      digest: DIGEST,
      kind: 'artifact',
      path: 'delivery/report.txt',
      status: 'online',
      pinned: false,
    }
    const event = makeEvent({ kind: 'artifact', to: DIGEST, text: 'delivery/report.txt', attachments: [attachment] })
    const onLocate = vi.fn()
    render(<LogList events={[event]} onLocate={onLocate} />)
    await user.click(screen.getByRole('button', { name: '按原件定位' }))
    const locate = onLocate.mock.calls[0][0] as LocateFacts
    expect(locate.digest).toBe(DIGEST)
    expect(locate.candidate).toBeUndefined()
    expect(locate.delegation).toBeUndefined()
    expect(locate.attempt).toBeUndefined()
  })
})

describe('LogList project/system source facts (issue #848)', () => {
  it('shows member, call, model, source and archive state on the row and locates by call/message', async () => {
    const user = userEvent.setup()
    const event = makeEvent({
      kind: 'model_call',
      agent: 'dev',
      member: { name: '同名成员', specialist: 'worker', version: 'v2' },
      call: 'call-7',
      model: 'model-x',
      provider: 'prov-y',
      result: 'ok',
      artifact_status: 'archived',
      audit: { message_id: 'msg-9' },
    })
    const onLocate = vi.fn()
    render(<LogList events={[event]} onLocate={onLocate} />)
    const rowEl = row('e1')
    expect(within(rowEl).getByText('成员 同名成员 · worker')).toBeInTheDocument()
    expect(within(rowEl).getByText('调用 call-7')).toBeInTheDocument()
    expect(within(rowEl).getByText('模型 model-x')).toBeInTheDocument()
    expect(within(rowEl).getByText('供应商 prov-y')).toBeInTheDocument()
    expect(within(rowEl).getByText('结果 ok')).toBeInTheDocument()
    expect(within(rowEl).getByText('原件 已归档（可下载）')).toBeInTheDocument()

    await user.click(within(rowEl).getByRole('button', { name: '按此行定位' }))
    expect(onLocate).toHaveBeenCalledWith(
      expect.objectContaining({
        project: 'demo',
        issue: '42',
        agent: 'dev',
        call: 'call-7',
        model: 'model-x',
        provider: 'prov-y',
        result: 'ok',
        messageId: 'msg-9',
      }),
    )
  })

  it('keeps same-number issues in different projects distinguishable and opens the row project', async () => {
    const user = userEvent.setup()
    const alpha = makeEvent({ id: 'a1', project: 'alpha', issue: '42', text: 'alpha row' })
    const beta = makeEvent({ id: 'b1', project: 'beta', issue: '42', text: 'beta row' })
    const onOpenIssue = vi.fn()
    render(<LogList events={[alpha, beta]} onOpenIssue={onOpenIssue} />)
    expect(within(row('a1', 'alpha', '42')).getByText('alpha #42')).toBeInTheDocument()
    expect(within(row('b1', 'beta', '42')).getByText('beta #42')).toBeInTheDocument()
    await user.click(within(row('b1', 'beta', '42')).getByRole('button', { name: '打开工单' }))
    expect(onOpenIssue).toHaveBeenCalledWith('beta', '42')
  })

  it('shows the actual locatable range when a row lacks the scope needed to expand its original', () => {
    render(
      <LogList
        events={[makeEvent({ id: 'e1', project: 'demo', issue: '', summary: '有摘要但缺工单' })]}
      />,
    )
    const rowEl = row('e1', 'demo', '')
    expect(within(rowEl).getByText('摘要：有摘要但缺工单')).toBeInTheDocument()
    expect(within(rowEl).queryByRole('button', { name: '展开原文' })).not.toBeInTheDocument()
    expect(within(rowEl).getByText(/缺少工单号/)).toHaveTextContent(
      '缺少工单号，无法展开原文；当前可定位范围：项目 demo · 事件 e1。',
    )
  })

  it('shows the request scope while loading/failing an original and its metadata after expansion', async () => {
    const user = userEvent.setup()
    const indexEvent = makeEvent({ id: 'e1', time: '2025-06-01T08:00:00Z' })
    const fetchFn = vi.fn(async () =>
      jsonResponse({
        event: { ...indexEvent, text: '完整原文', text_omitted: undefined, summary: undefined },
        origin: { storage: 'online' },
        attachments: [],
      }),
    )
    vi.stubGlobal('fetch', fetchFn)
    render(<LogList events={[indexEvent]} />)
    await user.click(screen.getByRole('button', { name: '展开原文' }))
    const panel = await screen.findByTestId('log-original')
    expect(within(panel).getByTestId('log-original-scope')).toHaveTextContent(
      '定位范围：项目 demo · 工单 #42 · 事件 e1',
    )
    expect(await within(panel).findByText('完整原文')).toBeInTheDocument()
    expect(within(panel).getByText('2025-06-01T08:00:00Z')).toBeInTheDocument()
    expect(within(panel).getByText('demo #42')).toBeInTheDocument()
    expect(within(panel).getByText('e1')).toBeInTheDocument()
  })
})
