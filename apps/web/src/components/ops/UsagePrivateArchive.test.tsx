import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import UsagePrivateArchive, { type UsagePrivateArchiveProps } from './UsagePrivateArchive'
import type { PrivateArchiveCall, PrivateArchiveRecord } from './privateArchiveModel'
import { jsonResponse } from '../../test/helpers'

// Web private conversation usage → archive drill-down (issue #646):
// on-demand owner reads through the existing /api/conversations/{id}/archive
// endpoint, exact record-key location, pagination, related messages /
// decisions / attachments, attachment authorization, and the failure paths
// (missing, forbidden, network, malformed, cancelled, superseded).

const DIGEST_A = 'a'.repeat(64)
const DIGEST_B = 'b'.repeat(64)
const DIGEST_C = 'c'.repeat(64)

function scope(conversation = 'c1') {
  return { channel: 'web', conversation, user: 'web:basic:alice', project: 'demo' }
}

function rec(patch: Partial<PrivateArchiveRecord> & { key: string; kind: string }): PrivateArchiveRecord {
  return {
    scope: scope(),
    time: '2026-01-01T00:00:00Z',
    seq: 1,
    ...patch,
  }
}

function makeCall(patch: Partial<PrivateArchiveCall> = {}): PrivateArchiveCall {
  return {
    kind: 'discussion',
    session: 'sess-1',
    launch: 2,
    attempt: 1,
    cli: 'pi',
    model: 'glm-test',
    input: '原始调用输入',
    output: '原始调用输出',
    decision: 'proceed',
    outcome: 'ok',
    draft_version: 1,
    issue: '646',
    ...patch,
  }
}

function targetCall(conversation = 'c1', key = 'call-1'): PrivateArchiveRecord {
  return rec({
    scope: scope(conversation),
    key,
    kind: 'call',
    seq: 3,
    call: makeCall({
      tools: [{ name: 'cv_read', input: 'README.md', output: '文件内容' }],
      material: [{ ref: 'spec.md', version: 2, digest: DIGEST_C }],
      native: [{ rel: 'native/session.jsonl', digest: DIGEST_A, size: 42 }],
      usage: { requests: 2, input_tokens: 0, output_tokens: 5 },
      facts: [
        {
          cli: 'pi',
          origin: 'native-session',
          file: 'session.jsonl',
          line: 3,
          occurred_at: '2026-01-01T00:00:00Z',
          model: 'glm-test',
          provider: 'zai',
          input_tokens: 10,
          output_tokens: 5,
        },
        {
          cli: 'pi',
          origin: 'native-session',
          file: 'session.jsonl',
          line: 4,
          model: 'glm-test',
          provider: 'zai',
          input_tokens: 0,
          output_tokens: 0,
        },
        {
          cli: 'pi',
          origin: 'native-session',
          file: 'session.jsonl',
          line: 5,
          model: 'glm-test',
          provider: 'zai',
        },
      ],
    }),
  })
}

function relatedRecords(conversation = 'c1'): PrivateArchiveRecord[] {
  return [
    rec({
      scope: scope(conversation),
      key: 'msg-1',
      kind: 'message',
      seq: 1,
      message: { direction: 'in', sender: 'alice', text: '第一轮需求原文', attachments: [] },
    }),
    rec({
      scope: scope(conversation),
      key: 'decision:confirm:v1',
      kind: 'decision',
      seq: 4,
      decision: {
        action: 'confirm',
        actor: 'alice',
        draft_version: 1,
        issue: '646',
        request_id: 'req-1',
        outcome: 'created',
        text: '确认建单回执正文',
      },
    }),
    rec({
      scope: scope(conversation),
      key: 'decision:create:v1:write_unknown',
      kind: 'decision',
      seq: 5,
      decision: {
        action: 'create',
        actor: 'alice',
        draft_version: 1,
        request_id: 'req-1',
        outcome: 'write_unknown',
        text: '建单写入结果未知，待核对',
      },
    }),
    rec({
      scope: scope(conversation),
      key: 'att-1',
      kind: 'attachment',
      seq: 0,
      attachment: { digest: DIGEST_A, name: 'session.jsonl', content_type: 'application/jsonl', size: 42 },
    }),
    rec({
      scope: scope(conversation),
      key: 'att-gap',
      kind: 'attachment',
      seq: 6,
      missing: '附件原件缺失，归档时未找到原始字节',
    }),
  ]
}

interface ArchiveFetchOptions {
  /** Simulate an older server that ignores the optional exact `key` query. */
  ignoreKey?: boolean
  /** Optional custom interception before the default response. */
  intercept?: (url: URL, init?: RequestInit) => Response | Promise<Response> | undefined
}

function archiveFetch(records: PrivateArchiveRecord[], options: ArchiveFetchOptions = {}) {
  return vi.fn(async (path: string, init?: RequestInit) => {
    const url = new URL(path, 'http://local')
    if (!url.pathname.startsWith('/api/conversations/') || !url.pathname.endsWith('/archive')) {
      throw new Error('unexpected fetch: ' + path)
    }
    const intercepted = options.intercept?.(url, init)
    if (intercepted) return intercepted
    const kind = url.searchParams.get('kind')
    const key = options.ignoreKey ? null : url.searchParams.get('key')
    let rows = records
    if (kind) rows = rows.filter((r) => r.kind === kind)
    if (key) rows = rows.filter((r) => r.key === key)
    return jsonResponse({ records: rows })
  })
}

function renderArchive(patch: Partial<UsagePrivateArchiveProps> = {}) {
  return render(
    <UsagePrivateArchive
      recordChannel="web"
      recordConversation="c1"
      recordKey="call-1"
      recordKind="call"
      callKind="discussion"
      project="demo"
      issue="646"
      recordTime="2026-01-01T00:00:00Z"
      {...patch}
    />,
  )
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

describe('UsagePrivateArchive on-demand Web archive lookup', () => {
  it('loads nothing until asked, locates the exact call key, then shows original text, facts and related records', async () => {
    const user = userEvent.setup()
    const fetchMock = archiveFetch([
      rec({
        scope: scope(),
        key: 'call-2',
        kind: 'call',
        seq: 2,
        call: makeCall({ input: '其他调用不应匹配', output: '其他输出' }),
      }),
      targetCall(),
      ...relatedRecords(),
    ])
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    expect(fetchMock).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: '查看归档原文' })).toBeInTheDocument()
    expect(screen.getByTestId('private-archive-locator')).toHaveTextContent('c1')
    expect(screen.getByTestId('private-archive-locator')).toHaveTextContent('call-1')
    expect(screen.getByTestId('private-archive-locator')).toHaveTextContent('646')

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))

    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    const first = fetchMock.mock.calls[0] as unknown as [string, RequestInit | undefined]
    const firstUrl = new URL(first[0], 'http://local')
    expect(firstUrl.pathname).toBe('/api/conversations/c1/archive')
    expect(firstUrl.searchParams.get('limit')).toBe('200')
    expect(firstUrl.searchParams.get('kind')).toBe('call')
    expect(firstUrl.searchParams.get('key')).toBe('call-1')
    expect(first[1]?.cache).toBe('no-store')
    expect(first[1]?.signal).toBeInstanceOf(AbortSignal)

    const target = screen.getByTestId('private-archive-target')
    expect(target).toHaveTextContent('原始调用输入')
    expect(target).toHaveTextContent('原始调用输出')
    expect(target).toHaveTextContent('glm-test')
    expect(target).toHaveTextContent('cv_read')
    expect(target).toHaveTextContent('文件内容')
    expect(screen.queryByText('其他调用不应匹配')).not.toBeInTheDocument()
    expect(screen.queryByText('其他输出')).not.toBeInTheDocument()

    // Usage evidence keeps reported, true zero and missing distinct; the
    // aggregate's zero is never shown as a measured zero.
    const usageBox = screen.getByTestId('private-archive-call-usage')
    expect(usageBox).toHaveTextContent('请求数：2')
    expect(usageBox).toHaveTextContent('输入 tokens：未报告')
    expect(usageBox).not.toHaveTextContent('输入 tokens：0')
    const facts = within(screen.getByTestId('private-archive-call-facts'))
    expect(facts.getByText(/已报告/)).toBeInTheDocument()
    expect(facts.getByText(/真实零/)).toBeInTheDocument()
    expect(facts.getByText(/未报告（缺失）/)).toBeInTheDocument()

    // Related records are loaded on demand by kind after the target lands.
    await waitFor(() =>
      expect(screen.getByTestId('private-archive-related-complete')).toHaveTextContent(
        /共 5 条（消息 1/,
      ),
    )
    expect(screen.getByTestId('private-archive-messages')).toHaveTextContent('第一轮需求原文')
    expect(screen.getByTestId('private-archive-decisions')).toHaveTextContent(
      '确认建单（confirm）',
    )
    expect(screen.getByTestId('private-archive-decisions')).toHaveTextContent('已建单（created）')
    expect(screen.getByTestId('private-archive-decisions')).toHaveTextContent(
      '写入结果未知（待核对）',
    )
    expect(screen.getByTestId('private-archive-decisions')).toHaveTextContent('与目标调用关联')
  })

  it('matches the exact key across legacy pagination that ignores key/kind', async () => {
    const user = userEvent.setup()
    const calls: string[] = []
    const fetchMock = vi.fn(async (path: string) => {
      const url = new URL(path, 'http://local')
      const key = url.searchParams.get('key')
      if (!key) return jsonResponse({ records: [] })
      calls.push(path)
      const after = url.searchParams.get('after')
      if (!after) {
        return jsonResponse({
          records: [
            rec({
              key: 'call-other',
              kind: 'call',
              seq: 1,
              call: makeCall({ input: '分页第一页的其他调用' }),
            }),
          ],
          next: 'call-other',
        })
      }
      if (after === 'call-other') {
        return jsonResponse({ records: [targetCall()] })
      }
      throw new Error('unexpected cursor: ' + after)
    })
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    expect(calls).toHaveLength(2)
    expect(calls[0]).toContain('key=call-1')
    expect(calls[1]).toContain('after=call-other')
    expect(screen.getByTestId('private-archive-target')).toHaveTextContent('原始调用输出')
    expect(screen.queryByText('分页第一页的其他调用')).not.toBeInTheDocument()
  })

  it('shows not-found and missing-gap states explicitly without inventing content', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = new URL(path, 'http://local')
        if (url.searchParams.get('key')) return jsonResponse({ records: [] })
        return jsonResponse({ records: [] })
      }),
    )
    const { unmount } = renderArchive({ recordKey: 'missing-key' })
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    expect(await screen.findByTestId('private-archive-target-missing')).toHaveTextContent(
      '未找到记录 missing-key',
    )
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
    unmount()

    const gap = rec({
      key: 'gap-key',
      kind: 'message',
      seq: 1,
      missing: '采集前已被裁剪，原文缺失',
    })
    vi.stubGlobal('fetch', archiveFetch([gap]))
    renderArchive({ recordKey: 'gap-key', recordKind: 'message' })
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    expect(within(screen.getByTestId('private-archive-target')).getByTestId('private-archive-missing-gap')).toHaveTextContent(
      '原件缺失：采集前已被裁剪，原文缺失',
    )
    expect(screen.getByTestId('private-archive-target')).not.toHaveTextContent('第一轮需求原文')
  })

  it('keeps Feishu/team/missing-locator records off the Web archive endpoint', () => {
    const fetchMock = vi.fn(async () => {
      throw new Error('unexpected fetch')
    })
    vi.stubGlobal('fetch', fetchMock)

    const feishu = renderArchive({
      recordChannel: 'feishu',
      recordConversation: 'fs-c1',
      recordKey: 'fs-call',
    })
    expect(feishu.getByTestId('private-archive-channel-note')).toHaveTextContent(
      '飞书私聊保留原渠道',
    )
    expect(feishu.getByTestId('private-archive-locator-range')).toHaveTextContent(
      '记录渠道 feishu',
    )
    expect(feishu.getByTestId('private-archive-locator-range')).toHaveTextContent(
      '会话 fs-c1',
    )
    expect(feishu.getByTestId('private-archive-locator-range')).toHaveTextContent(
      '记录键 fs-call',
    )
    expect(feishu.queryByRole('button', { name: '查看归档原文' })).not.toBeInTheDocument()
    feishu.unmount()

    const team = renderArchive({ recordChannel: 'team', recordConversation: 's1', recordKey: 'k1' })
    expect(team.getByTestId('private-archive-channel-note')).toHaveTextContent('仅 Web 私有会话')
    expect(team.getByTestId('private-archive-locator-range')).toHaveTextContent('记录渠道 team')
    team.unmount()

    const noLocator = renderArchive({ recordConversation: '', recordKey: '' })
    expect(noLocator.getByTestId('private-archive-locator-missing')).toHaveTextContent(
      '缺少 Web 私有会话或记录定位信息',
    )
    expect(noLocator.getByTestId('private-archive-locator-range')).toHaveTextContent(
      '可定位范围：项目 demo，工单 #646，记录渠道 web',
    )
    expect(fetchMock).not.toHaveBeenCalled()
  })

  it('uses the original channel notice for Feishu even when a key is supplied', () => {
    const fetchMock = archiveFetch(relatedRecords('fs-c1'))
    vi.stubGlobal('fetch', fetchMock)
    renderArchive({
      recordChannel: 'feishu',
      recordConversation: 'fs-c1',
      recordKey: 'call-1',
    })
    expect(screen.getByTestId('private-archive-channel-note')).toHaveTextContent(
      '飞书私聊保留原渠道',
    )
    expect(fetchMock).not.toHaveBeenCalled()
  })
})

describe('UsagePrivateArchive failure and cancellation paths', () => {
  it('distinguishes forbidden (403) and never shows a response body or partial content', async () => {
    const user = userEvent.setup()
    const fetchMock = vi.fn(async () =>
      jsonResponse({ error: 'secret path /srv/private and CV_SERVER_TOKEN=leak' }, 403),
    )
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    const alert = await screen.findByTestId('private-archive-target-error')
    expect(alert).toHaveTextContent('无权查看该会话的私有归档')
    expect(alert).toHaveTextContent('结果不完整')
    expect(alert.textContent).not.toContain('secret path')
    expect(alert.textContent).not.toContain('CV_SERVER_TOKEN')
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-related-complete')).not.toBeInTheDocument()
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('button', { name: '重新加载目标记录' })).toBeInTheDocument()
  })

  it('reports network errors, timeouts and server failures as incomplete without leaking bodies', async () => {
    const user = userEvent.setup()
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new TypeError('Failed to fetch /srv/secret')
      }),
    )
    const first = renderArchive()
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    const net = await screen.findByTestId('private-archive-target-error')
    expect(net).toHaveTextContent('网络异常')
    expect(net).toHaveTextContent('结果不完整')
    expect(net.textContent).not.toContain('/srv/secret')
    first.unmount()

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        throw new DOMException('The operation timed out.', 'TimeoutError')
      }),
    )
    const second = renderArchive()
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    expect(await screen.findByTestId('private-archive-target-error')).toHaveTextContent(
      '读取私有归档超时',
    )
    second.unmount()

    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({ error: '/usr/local/clickvibe-server: CV_INTAKE_TOKEN=intk_leak' }, 500),
      ),
    )
    renderArchive()
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    const http = await screen.findByTestId('private-archive-target-error')
    expect(http).toHaveTextContent('读取私有归档失败（500）')
    expect(http.textContent).not.toContain('intk_leak')
    expect(http.textContent).not.toContain('clickvibe-server')
  })

  it('rejects a foreign-scope or malformed archive response as a whole', async () => {
    const user = userEvent.setup()
    const foreign = targetCall('c2')
    foreign.scope = scope('c2')
    vi.stubGlobal('fetch', archiveFetch([foreign], { ignoreKey: true }))
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    const alert = await screen.findByTestId('private-archive-target-error')
    expect(alert).toHaveTextContent('归档响应异常')
    expect(alert).toHaveTextContent('结果不完整')
    expect(screen.queryByText('原始调用输入')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
  })

  it('keeps the target visible but clears partial related data when a related page fails', async () => {
    const user = userEvent.setup()
    const records = [...relatedRecords()]
    const fetchMock = vi.fn(async (path: string) => {
      const url = new URL(path, 'http://local')
      const kind = url.searchParams.get('kind')
      const key = url.searchParams.get('key')
      if (key) return jsonResponse({ records: [targetCall()] })
      if (kind === 'message') {
        if (!url.searchParams.get('after')) {
          return jsonResponse({ records: [records[0]], next: 'msg-1' })
        }
        return jsonResponse({ error: 'secret body' }, 503)
      }
      return jsonResponse({ records: [] })
    })
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    const relatedAlert = await screen.findByTestId('private-archive-related-error')
    expect(relatedAlert).toHaveTextContent('私有归档服务暂不可用')
    expect(relatedAlert).toHaveTextContent('结果不完整')
    expect(relatedAlert.textContent).not.toContain('secret body')
    // The target itself remains usable, but the failed related load never
    // renders page one's partial message or claims completeness.
    expect(screen.getByTestId('private-archive-target')).toHaveTextContent('原始调用输出')
    expect(screen.queryByText('第一轮需求原文')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-related-complete')).not.toBeInTheDocument()
  })

  it('cancels an in-flight target load, aborts its request and ignores the late response', async () => {
    const user = userEvent.setup()
    let release!: (r: Response) => void
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    let signal: AbortSignal | undefined
    const fetchMock = vi.fn((_path: string, init?: RequestInit) => {
      signal = init?.signal ?? undefined
      return pending
    })
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    expect(screen.getByTestId('private-archive-target-progress')).toHaveTextContent('尚未完成')
    await user.click(screen.getByRole('button', { name: '取消加载' }))
    expect(screen.getByTestId('private-archive-target-cancelled')).toHaveTextContent('结果不完整')
    expect(signal?.aborted).toBe(true)

    release(jsonResponse({ records: [targetCall()] }))
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
    expect(screen.queryByText('原始调用输出')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-related-complete')).not.toBeInTheDocument()
    expect(screen.getByTestId('private-archive-target-cancelled')).toHaveTextContent('结果不完整')
  })

  it('cancels an in-flight related load without clearing the located target or reporting completeness', async () => {
    const user = userEvent.setup()
    let release!: (r: Response) => void
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    const fetchMock = vi.fn(async (path: string) => {
      const url = new URL(path, 'http://local')
      const kind = url.searchParams.get('kind')
      if (url.searchParams.get('key')) return jsonResponse({ records: [targetCall()] })
      if (kind === 'message') return pending
      return jsonResponse({ records: [] })
    })
    vi.stubGlobal('fetch', fetchMock)
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    expect(await screen.findByTestId('private-archive-related-progress')).toHaveTextContent(
      '尚未完成',
    )
    await user.click(screen.getByRole('button', { name: '取消加载相关记录' }))
    expect(screen.getByTestId('private-archive-related-cancelled')).toHaveTextContent('结果不完整')
    expect(screen.getByTestId('private-archive-target')).toHaveTextContent('原始调用输出')

    release(jsonResponse({ records: [relatedRecords()[0]] }))
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.queryByText('第一轮需求原文')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-related-complete')).not.toBeInTheDocument()
    expect(screen.getByTestId('private-archive-related-cancelled')).toHaveTextContent('结果不完整')
  })

  it('discards late responses and old content when the located record switches', async () => {
    const user = userEvent.setup()
    let releaseFirst!: (r: Response) => void
    const firstPending = new Promise<Response>((resolve) => {
      releaseFirst = resolve
    })
    let firstSignal: AbortSignal | undefined
    const c1 = targetCall('c1', 'call-1')
    const c2 = targetCall('c2', 'call-2')
    c2.call = makeCall({ input: '会话二专属输入', output: '会话二专属输出' })
    const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
      const url = new URL(path, 'http://local')
      if (url.pathname.includes('/c1/')) {
        firstSignal = init?.signal ?? undefined
        return firstPending
      }
      if (url.searchParams.get('key')) return jsonResponse({ records: [c2] })
      return jsonResponse({ records: [] })
    })
    vi.stubGlobal('fetch', fetchMock)
    const { rerender } = renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    expect(screen.getByTestId('private-archive-target-progress')).toBeInTheDocument()

    rerender(
      <UsagePrivateArchive
        recordChannel="web"
        recordConversation="c2"
        recordKey="call-2"
        recordKind="call"
      />,
    )
    expect(firstSignal?.aborted).toBe(true)
    expect(screen.queryByTestId('private-archive-target-progress')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '查看归档原文' })).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toHaveTextContent('会话二专属输入'))

    // The old conversation's late response must never cross over.
    releaseFirst(jsonResponse({ records: [c1] }))
    await new Promise((r) => setTimeout(r, 20))
    expect(screen.getByTestId('private-archive-target')).toHaveTextContent('会话二专属输入')
    expect(screen.queryByText('原始调用输出')).not.toBeInTheDocument()
  })

  it('clears already loaded content immediately when the locator switches', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', archiveFetch([targetCall('c1', 'call-1')]))
    const { rerender } = renderArchive()
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toHaveTextContent('原始调用输出'))

    rerender(
      <UsagePrivateArchive
        recordChannel="web"
        recordConversation="c2"
        recordKey="call-9"
        recordKind="call"
      />,
    )
    expect(screen.queryByText('原始调用输出')).not.toBeInTheDocument()
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: '查看归档原文' })).toBeInTheDocument()
  })

  it('stops on a non-advancing pagination cursor instead of looping or claiming completeness', async () => {
    const user = userEvent.setup()
    let calls = 0
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => {
        calls++
        return jsonResponse({
          records: [rec({ key: `other-${calls}`, kind: 'call', seq: calls })],
          next: 'same-cursor',
        })
      }),
    )
    renderArchive()
    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    const alert = await screen.findByTestId('private-archive-target-error')
    expect(alert).toHaveTextContent('归档响应异常')
    expect(calls).toBe(2)
    expect(screen.queryByTestId('private-archive-target')).not.toBeInTheDocument()
  })
})

describe('UsagePrivateArchive attachment authorization', () => {
  it('links downloads only for Attachment records of this conversation, not digests mentioned elsewhere', async () => {
    const user = userEvent.setup()
    const call = targetCall()
    call.call = makeCall({
      native: [
        { rel: 'native/session.jsonl', digest: DIGEST_A, size: 42 },
        { rel: 'native/other.jsonl', digest: DIGEST_B, size: 7 },
      ],
      material: [{ ref: 'spec.md', version: 1, digest: DIGEST_C }],
    })
    const message = rec({
      key: 'msg-1',
      kind: 'message',
      seq: 1,
      message: {
        direction: 'in',
        sender: 'alice',
        text: '带附件的原始消息',
        attachments: ['att-1', 'att-gap', 'att-none'],
      },
    })
    const attachment = rec({
      key: 'att-1',
      kind: 'attachment',
      seq: 2,
      attachment: { digest: DIGEST_A, name: 'session.jsonl', content_type: 'application/jsonl', size: 42 },
    })
    const gap = rec({
      key: 'att-gap',
      kind: 'attachment',
      seq: 3,
      missing: '附件字节丢失',
    })
    const fetchMock = archiveFetch([call, message, attachment, gap])
    vi.stubGlobal('fetch', fetchMock)
    renderArchive({ recordKey: 'call-1' })

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() =>
      expect(screen.getByTestId('private-archive-related-complete')).toBeInTheDocument(),
    )

    const native = screen.getByTestId('private-archive-call-native')
    const nativeLinks = within(native).getAllByRole('link')
    expect(nativeLinks).toHaveLength(1)
    expect(nativeLinks[0]).toHaveAttribute(
      'href',
      `/api/conversations/c1/archive/attachments/${DIGEST_A}?download=1`,
    )
    expect(native).toHaveTextContent('本会话归档无对应附件记录，不可下载')
    expect(native.textContent).not.toContain(`attachments/${DIGEST_B}`)
    expect(native.textContent).not.toContain(`attachments/${DIGEST_C}`)

    const materials = screen.getByTestId('private-archive-call-materials')
    expect(within(materials).queryAllByRole('link')).toHaveLength(0)
    expect(materials).toHaveTextContent('本会话归档无对应附件记录，不可下载')

    const msg = screen.getByTestId('private-archive-message')
    const msgLinks = within(msg).getAllByRole('link')
    expect(msgLinks).toHaveLength(1)
    expect(msgLinks[0]).toHaveAttribute(
      'href',
      `/api/conversations/c1/archive/attachments/${DIGEST_A}?download=1`,
    )
    expect(msg).toHaveTextContent('原件缺失：附件字节丢失')
    expect(msg).toHaveTextContent('本会话归档中未找到对应附件记录')

    const attachments = screen.getByTestId('private-archive-attachments')
    expect(attachments).toHaveTextContent('session.jsonl')
    expect(attachments).toHaveTextContent('原件缺失：附件字节丢失')
    const attachmentLinks = within(attachments).getAllByRole('link')
    expect(attachmentLinks).toHaveLength(1)
    expect(attachmentLinks[0]).toHaveAttribute(
      'href',
      `/api/conversations/c1/archive/attachments/${DIGEST_A}?download=1`,
    )
  })

  it('does not offer a download before attachment authorization records have loaded', async () => {
    const user = userEvent.setup()
    let releaseAttachment!: (r: Response) => void
    const attachmentPending = new Promise<Response>((resolve) => {
      releaseAttachment = resolve
    })
    const attachment = rec({
      key: 'att-1',
      kind: 'attachment',
      seq: 2,
      attachment: { digest: DIGEST_A, name: 'session.jsonl', content_type: 'application/jsonl', size: 42 },
    })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string) => {
        const url = new URL(path, 'http://local')
        const kind = url.searchParams.get('kind')
        if (url.searchParams.get('key')) return jsonResponse({ records: [targetCall()] })
        if (kind === 'attachment') return attachmentPending
        return jsonResponse({ records: [] })
      }),
    )
    renderArchive()

    await user.click(screen.getByRole('button', { name: '查看归档原文' }))
    await waitFor(() => expect(screen.getByTestId('private-archive-target')).toBeInTheDocument())
    const native = screen.getByTestId('private-archive-call-native')
    expect(within(native).queryAllByRole('link')).toHaveLength(0)
    expect(native).toHaveTextContent('归档附件授权依据尚未完整加载，暂不可下载')
    expect(await screen.findByTestId('private-archive-related-progress')).toHaveTextContent(
      '尚未完成',
    )

    releaseAttachment(jsonResponse({ records: [attachment] }))
    await waitFor(() =>
      expect(screen.getByTestId('private-archive-related-complete')).toBeInTheDocument(),
    )
    const links = within(screen.getByTestId('private-archive-call-native')).getAllByRole('link')
    expect(links).toHaveLength(1)
    expect(links[0]).toHaveAttribute(
      'href',
      `/api/conversations/c1/archive/attachments/${DIGEST_A}?download=1`,
    )
  })
})
