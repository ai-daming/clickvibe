import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import OpsUsage from './OpsUsage'
import { jsonResponse } from '../../test/helpers'
import type { UsageDetailView, UsageReportView, UsageRowView } from './usageModel'

const privateCalls = vi.hoisted(() => [] as Record<string, unknown>[])
vi.mock('./UsagePrivateArchive', () => ({
  default: (props: Record<string, unknown>) => {
    privateCalls.push(props)
    return <div data-testid="private-archive" />
  },
}))

function makeFact(patch: Partial<UsageDetailView['fact']> = {}): UsageDetailView['fact'] {
  return {
    cli: 'codex',
    native_session_id: 'sess-1',
    request_id: 'req-1',
    origin: 'native-session',
    file: 'session.jsonl',
    line: 7,
    occurred_at: '2026-03-01T10:00:00+08:00',
    model: 'gpt-x',
    provider: 'openai',
    input_tokens: 100,
    output_tokens: 20,
    cache_read_tokens: 5,
    cache_write_tokens: 3,
    raw_usage: { input_tokens: 100, output_tokens: 20 },
    cost: {
      amount: 0.5,
      currency: 'USD',
      basis: 'actual',
      pricing_version: '2026-03',
      source: 'provider-usage',
    },
    ...patch,
  }
}

function makeRow(patch: Partial<UsageRowView> = {}): UsageRowView {
  return {
    date: '2026-03-01',
    project: 'demo',
    issue: '42',
    channel: 'team',
    role: 'worker',
    agent: 'w1',
    device: 'gpu1',
    cli: 'codex',
    provider: 'openai',
    model: 'gpt-x',
    requests: 3,
    reported: 1,
    true_zero: 1,
    missing: 1,
    input_tokens: 100,
    output_tokens: 20,
    cache_read_tokens: 0,
    cache_write_tokens: null,
    costs: [
      {
        currency: 'USD',
        basis: 'actual',
        pricing_version: '2026-03',
        source: 'provider-usage',
        amount: 0.5,
        requests: 1,
      },
      {
        currency: 'USD',
        basis: 'estimated',
        source: 'cli-usage',
        amount: null,
        requests: 1,
      },
    ],
    cost_unknown: 1,
    ...patch,
  }
}

function makeDetail(patch: Partial<UsageDetailView> = {}): UsageDetailView {
  return {
    date: '2026-03-01',
    project: 'demo',
    issue: '42',
    channel: 'team',
    role: 'worker',
    agent: 'w1',
    device: 'gpu1',
    cli: 'codex',
    record_channel: 'team',
    record_conversation: '',
    record_key: 'team-sess-1',
    record_kind: 'journal',
    call_kind: 'ok',
    record_time: '2026-03-01T02:01:00Z',
    record_event_id: 'journal-evt-1',
    record_digest: 'a'.repeat(64),
    record_rel: 'usage.json',
    record_attempt: 2,
    fact: makeFact(),
    ...patch,
  }
}

function reportWith(patch: Partial<UsageReportView> = {}): UsageReportView {
  return {
    generated: '2026-03-01T03:00:00Z',
    time_zone: 'Asia/Shanghai',
    rows: [makeRow()],
    details: [makeDetail()],
    gaps: [],
    ...patch,
  }
}

function baseProps() {
  return {
    projects: ['demo', 'other'],
    project: 'demo',
    onProjectChange: vi.fn(),
    onOpenIssue: vi.fn(),
  }
}

function usageFetch(report: UsageReportView, onPath?: (path: string, init?: RequestInit) => void) {
  return vi.fn(async (path: string, init?: RequestInit) => {
    onPath?.(path, init)
    if (path.startsWith('/api/usage?')) return jsonResponse(report)
    throw new Error('unexpected fetch: ' + path)
  })
}

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
  privateCalls.length = 0
})

describe('OpsUsage query, aggregate dimensions and gaps', () => {
  it('builds the exact /api/usage query and compares rows, tokens, costs and gaps', async () => {
    const user = userEvent.setup()
    const report = reportWith({
      gaps: [
        {
          scope: 'intake:conv-broken',
          reason: 'malformed archived intake record',
          from: '2026-03-01T00:00:00Z',
          to: '2026-03-01T01:00:00Z',
        },
      ],
    })
    let lastPath = ''
    const fetchFn = usageFetch(report, (path, init) => {
      if (path.startsWith('/api/usage?')) {
        lastPath = path
        expect(init?.cache).toBe('no-store')
        expect((init?.signal as AbortSignal | undefined)?.aborted).toBe(false)
      }
    })
    vi.stubGlobal('fetch', fetchFn)
    render(<OpsUsage {...baseProps()} />)

    expect(await screen.findByTestId('usage-report')).toBeInTheDocument()

    await user.type(screen.getByLabelText('用量工单号筛选'), '42')
    await user.type(screen.getByLabelText('用量渠道筛选'), 'team')
    await user.type(screen.getByLabelText('用量会话筛选'), 'conv-1')
    await user.type(screen.getByLabelText('用量角色筛选'), 'worker')
    await user.type(screen.getByLabelText('用量成员筛选'), 'w1')
    await user.type(screen.getByLabelText('用量设备筛选'), 'gpu1')
    await user.type(screen.getByLabelText('用量CLI筛选'), 'codex')
    await user.type(screen.getByLabelText('用量供应商筛选'), 'openai')
    await user.type(screen.getByLabelText('用量模型筛选'), 'gpt-x')
    await user.type(screen.getByLabelText('用量日期筛选'), '2026-03-01')
    await user.type(screen.getByLabelText('用量时区筛选'), 'Asia/Shanghai')
    await user.type(screen.getByLabelText('用量条数筛选'), '25')
    await user.selectOptions(screen.getByLabelText('用量状态筛选'), 'true-zero')
    await user.click(screen.getByRole('button', { name: '查询用量' }))

    await waitFor(() => expect(lastPath).toContain('state=true-zero'))
    const q = new URL(lastPath, 'http://x').searchParams
    expect(q.get('project')).toBe('demo')
    expect(q.get('issue')).toBe('42')
    expect(q.get('channel')).toBe('team')
    expect(q.get('conversation')).toBe('conv-1')
    expect(q.get('role')).toBe('worker')
    expect(q.get('agent')).toBe('w1')
    expect(q.get('device')).toBe('gpu1')
    expect(q.get('cli')).toBe('codex')
    expect(q.get('provider')).toBe('openai')
    expect(q.get('model')).toBe('gpt-x')
    expect(q.get('state')).toBe('true-zero')
    expect(q.get('date')).toBe('2026-03-01')
    expect(q.get('time_zone')).toBe('Asia/Shanghai')
    expect(q.get('limit')).toBe('25')
    expect(q.has('since')).toBe(false)

    const table = screen.getByRole('table', { name: '用量聚合' })
    const row = screen.getAllByTestId('usage-row')[0]
    const cells = within(row).getAllByRole('cell')
    expect(cells[0]).toHaveTextContent('2026-03-01')
    expect(cells[1]).toHaveTextContent('demo')
    expect(cells[2]).toHaveTextContent('42')
    expect(cells[3]).toHaveTextContent('team')
    expect(cells[4]).toHaveTextContent('worker')
    expect(cells[5]).toHaveTextContent('w1')
    expect(cells[6]).toHaveTextContent('gpu1')
    expect(cells[7]).toHaveTextContent('codex')
    expect(cells[8]).toHaveTextContent('openai')
    expect(cells[9]).toHaveTextContent('gpt-x')
    expect(cells[10]).toHaveTextContent('3')
    expect(cells[11]).toHaveTextContent('1')
    expect(cells[12]).toHaveTextContent('1')
    expect(cells[13]).toHaveTextContent('1')
    // Explicit zero stays 0; a missing token sum stays unknown.
    expect(cells[14]).toHaveTextContent('100')
    expect(cells[16]).toHaveTextContent('0')
    expect(cells[17]).toHaveTextContent('未知')
    expect(cells[18]).toHaveTextContent('0.5 USD')
    expect(cells[18]).toHaveTextContent('实际')
    expect(cells[18]).toHaveTextContent('provider-usage')
    expect(cells[18]).toHaveTextContent('定价版本 2026-03')
    expect(cells[18]).toHaveTextContent('金额未知（USD）')
    expect(cells[18]).toHaveTextContent('估算')
    expect(cells[18]).toHaveTextContent('费用未知 1 次')
    expect(within(table).getByText('2026-03-01')).toBeInTheDocument()

    const gaps = screen.getByTestId('usage-gaps')
    expect(gaps).toHaveAttribute('role', 'alert')
    expect(gaps).toHaveTextContent('结果不完整：1 个范围无法读取')
    expect(gaps).toHaveTextContent('intake:conv-broken')
    expect(gaps).toHaveTextContent('malformed archived intake record')
    expect(gaps).toHaveTextContent('2026-03-01T00:00:00Z ~ 2026-03-01T01:00:00Z')
    expect(screen.queryByTestId('usage-no-gaps')).not.toBeInTheDocument()
    expect(screen.getByTestId('usage-meta')).toHaveTextContent('时区 Asia/Shanghai')
  })

  it('states an unreadable day/window as a gap and never hides unknown token sums as zero', async () => {
    const report = reportWith({
      rows: [
        makeRow({
          date: 'unknown',
          input_tokens: null,
          output_tokens: null,
          cache_read_tokens: null,
          cache_write_tokens: null,
          costs: [],
          cost_unknown: 3,
        }),
      ],
      details: [],
      gaps: [{ scope: 'journal:launch-x', reason: 'unparseable launch usage record' }],
    })
    vi.stubGlobal('fetch', usageFetch(report))
    render(<OpsUsage {...baseProps()} />)
    const row = await screen.findByTestId('usage-row')
    const cells = within(row).getAllByRole('cell')
    expect(cells[0]).toHaveTextContent('未知时间')
    for (const idx of [14, 15, 16, 17]) expect(cells[idx]).toHaveTextContent('未知')
    expect(cells[18]).toHaveTextContent('无可用费用记录')
    expect(cells[18]).toHaveTextContent('费用未知 3 次')
    expect(screen.getByTestId('usage-gaps')).toHaveTextContent('原因：unparseable launch usage record')
    expect(screen.getByTestId('usage-gaps')).toHaveTextContent('时间范围未知')
  })
})

describe('OpsUsage aggregate drill-down', () => {
  function drillReport(): UsageReportView {
    return reportWith({
      rows: [
        makeRow(),
        makeRow({
          date: '2026-03-02',
          model: 'gpt-y',
          requests: 1,
          reported: 0,
          true_zero: 1,
          missing: 0,
        }),
      ],
      details: [
        makeDetail({
          record_key: 'team-a',
          fact: makeFact({ request_id: 'req-1', input_tokens: 100, output_tokens: 20 }),
        }),
        makeDetail({
          record_key: 'team-a',
          fact: makeFact({
            request_id: 'req-fb',
            model: 'gpt-x',
            is_error: false,
            attempt: 2,
            previous_model: 'gpt-old',
            previous_provider: 'openai',
            switch_reason: 'quota_exhausted',
            raw_usage: { input_tokens: 12, output_tokens: 3 },
          }),
        }),
        makeDetail({
          date: '2026-03-02',
          record_key: 'team-b',
          fact: makeFact({
            request_id: 'req-zero',
            model: 'gpt-y',
            input_tokens: 0,
            output_tokens: 0,
            cache_read_tokens: null,
            cache_write_tokens: null,
            raw_usage: { input_tokens: 0, output_tokens: 0 },
            cost: null,
          }),
        }),
        makeDetail({
          record_key: 'team-a',
          fact: makeFact({
            request_id: 'req-miss',
            model: 'gpt-x',
            input_tokens: null,
            output_tokens: null,
            cache_read_tokens: null,
            cache_write_tokens: null,
            raw_usage: undefined,
            cost: null,
            is_error: true,
            error_kind: 'api_error',
            origin: 'terminal',
            file: undefined,
            line: undefined,
          }),
        }),
      ],
    })
  }

  it('drills one aggregate row down to single requests, missing reports and fallback switches', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('fetch', usageFetch(drillReport()))
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    expect(screen.getAllByTestId('usage-detail')).toHaveLength(4)

    const drillButtons = screen.getAllByRole('button', { name: '下钻明细' })
    expect(drillButtons).toHaveLength(2)
    await user.click(drillButtons[0])
    const summary = screen.getByTestId('usage-details-summary')
    expect(summary).toHaveTextContent('显示 3 条 / 本次返回 4 条')
    expect(summary).toHaveTextContent('已按聚合下钻')
    const details = screen.getAllByTestId('usage-detail')
    expect(details).toHaveLength(3)

    const switchCard = details.find((d) => d.textContent?.includes('quota_exhausted'))
    expect(switchCard).toBeDefined()
    expect(switchCard).toHaveTextContent('失败切换')
    expect(switchCard).toHaveTextContent('尝试序号 2')
    expect(switchCard).toHaveTextContent('切换前 openai / gpt-old')
    expect(switchCard).toHaveTextContent('切换原因 quota_exhausted')
    expect(switchCard).toHaveTextContent('原始用量记录 (raw_usage)')
    expect(within(switchCard as HTMLElement).getByText(/"input_tokens": 12/)).toBeInTheDocument()

    const missingCard = details.find((d) => d.textContent?.includes('api_error'))
    expect(missingCard).toBeDefined()
    expect(missingCard).toHaveTextContent('缺报')
    expect(missingCard).toHaveTextContent('失败')
    expect(missingCard).toHaveTextContent('错误标记：是（失败） · 错误类型 api_error')
    expect(missingCard).toHaveTextContent('原件引用：终端结果 · 原件文件未记录')
    expect(within(missingCard as HTMLElement).getAllByText('未知').length).toBeGreaterThanOrEqual(4)

    const reportedCard = details.find((d) => d.textContent?.includes('req-1'))
    expect(reportedCard).toHaveTextContent('已报告')
    expect(reportedCard).toHaveTextContent('费用：0.5 USD · 依据 实际 · 来源 provider-usage')
    expect(reportedCard).toHaveTextContent('切换记录：未记录')
    expect(reportedCard).toHaveTextContent(
      '记录渠道 team · 记录类型 journal · 调用类型 ok · 记录键 team-a · 启动尝试 2',
    )
    expect(reportedCard).toHaveTextContent('原件引用：原生会话 · session.jsonl:7')

    // Selecting the other row switches to its true-zero request only.
    await user.click(screen.getByRole('button', { name: '下钻明细' }))
    const zeroCards = screen.getAllByTestId('usage-detail')
    expect(zeroCards).toHaveLength(1)
    expect(zeroCards[0]).toHaveTextContent('真实零')
    expect(zeroCards[0]).toHaveTextContent('费用：未报告（未知）')
    expect(within(zeroCards[0]).getByText(/"input_tokens": 0/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '查看全部明细' }))
    expect(screen.getAllByTestId('usage-detail')).toHaveLength(4)
  })

  it('warns when returned details may be truncated by limit without hiding aggregate rows', async () => {
    const report = drillReport()
    report.details = report.details.slice(0, 2)
    const user = userEvent.setup()
    vi.stubGlobal('fetch', usageFetch(report))
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    expect(screen.queryByTestId('usage-details-truncated')).not.toBeInTheDocument()
    await user.type(screen.getByLabelText('用量条数筛选'), '2')
    await user.click(screen.getByRole('button', { name: '查询用量' }))
    expect(await screen.findByTestId('usage-details-truncated')).toHaveTextContent(
      '明细最多返回 limit=2 条',
    )
    expect(screen.getAllByTestId('usage-row')).toHaveLength(2)
    // The second aggregate row has no returned detail in this response;
    // the empty drill-down states the returned range and never calls it zero.
    await user.click(screen.getAllByRole('button', { name: '下钻明细' })[1])
    const emptyRow = screen.getByTestId('usage-details-empty-row')
    expect(emptyRow).toHaveTextContent('当前返回的明细中没有该聚合的请求')
    expect(emptyRow).toHaveTextContent('本次可定位范围：返回 2 条明细')
    expect(emptyRow).toHaveTextContent('不能据此判断该聚合未执行或为零用量')
  })
})

describe('OpsUsage original access and private archive', () => {
  it('loads Team original status on demand and downloads only verified online files', async () => {
    const digest = 'a'.repeat(64)
    const downloadUrl = `/api/logs/artifact?project=demo&issue=42&digest=${digest}`
    const paths: string[] = []
    let downloaded = ''
    const createObjectURL = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:original')
    const revoke = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => {})
    const anchorClick = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => {})
    const realAppend = document.body.appendChild.bind(document.body)
    const append = vi
      .spyOn(document.body, 'appendChild')
      .mockImplementation(((node: Node) => {
        if (node instanceof HTMLAnchorElement && node.download) {
          downloaded = node.download
          return node
        }
        return realAppend(node)
      }) as unknown as typeof document.body.appendChild)

    const fetchFn = vi.fn(async (path: string, init?: RequestInit) => {
      paths.push(path)
      if (path.startsWith('/api/usage?')) return jsonResponse(reportWith())
      if (path.startsWith('/api/logs/event?')) {
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        expect(path).toContain('id=journal-evt-1')
        expect(init?.cache).toBe('no-store')
        return jsonResponse({
          event: { id: 'journal-evt-1', kind: 'journal' },
          journal: {
            files: [
              { rel: 'usage.json', digest, status: 'online', download_url: downloadUrl },
              {
                rel: 'native/session.jsonl',
                digest: 'b'.repeat(64),
                status: 'missing',
              },
              { rel: 'evidence.json', digest: 'c'.repeat(64), status: 'corrupt' },
            ],
            gaps: ['native session missing'],
          },
        })
      }
      if (path === downloadUrl) {
        expect(init?.cache).toBe('no-store')
        const response = new Response('ok', { status: 200 })
        Object.defineProperty(response, 'blob', {
          value: async () => new Blob(['original-bytes']),
        })
        return response
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    // No original lookup before the user asks for it.
    expect(paths.some((p) => p.startsWith('/api/logs/event'))).toBe(false)

    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const entries = await screen.findAllByTestId('usage-original-file')
    expect(entries).toHaveLength(2)
    expect(entries[0]).toHaveTextContent('用量归档原件 usage.json')
    expect(entries[0]).toHaveTextContent('在线')
    expect(entries[0]).toHaveTextContent('下载原件')
    expect(entries[1]).toHaveTextContent('事实引用的原生文件 session.jsonl:7')
    expect(entries[1]).toHaveTextContent('缺失')
    expect(within(entries[1]).queryByRole('button', { name: '下载原件' })).not.toBeInTheDocument()
    expect(screen.getByTestId('usage-original')).toHaveTextContent('日志摘要记录的缺口：native session missing')

    await user.click(within(entries[0]).getByRole('button', { name: '下载原件' }))
    await waitFor(() => expect(downloaded).toBe('usage.json'))
    expect(createObjectURL).toHaveBeenCalledTimes(1)
    expect(revoke).toHaveBeenCalledWith('blob:original')
    expect(screen.getByTestId('usage-original')).toHaveTextContent('已下载原件 usage.json')
    expect(anchorClick).toHaveBeenCalled()
    append.mockRestore()
  })

  it('uses the existing artifact route with the proven digest when no event ID exists, and reports missing originals redacted', async () => {
    const digest = 'd'.repeat(64)
    const report = reportWith({
      details: [
        makeDetail({
          record_event_id: undefined,
          record_digest: digest,
          record_rel: 'usage.json',
        }),
      ],
    })
    let artifactCalls = 0
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(report)
      if (path.startsWith('/api/logs/artifact?')) {
        artifactCalls++
        expect(path).toContain(`digest=${digest}`)
        expect(path).toContain('project=demo')
        expect(path).toContain('issue=42')
        if (artifactCalls === 1) {
          return new Response('secret /srv/private/path', { status: 404 })
        }
        return new Response('server exploded /srv/private/path', { status: 500 })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')

    const btn = screen.getByRole('button', { name: '按记录摘要核对并下载原件' })
    await user.click(btn)
    expect(await within(screen.getByTestId('usage-original')).findByRole('alert')).toHaveTextContent(
      '原件缺失：归档中不存在该内容',
    )
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('/srv/private/path')
    await user.click(btn)
    await waitFor(() =>
      expect(within(screen.getByTestId('usage-original')).getByRole('alert')).toHaveTextContent(
        '服务出现内部错误，请稍后重试',
      ),
    )
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('server exploded')
  })

  it('cancels an on-demand original lookup and keeps permission failures redacted inside the card', async () => {
    const report = reportWith()
    let eventMode: 'hang' | 'forbidden' = 'hang'
    const eventSignals: AbortSignal[] = []
    const fetchFn = vi.fn((path: string, init?: RequestInit) => {
      if (path.startsWith('/api/usage?')) return Promise.resolve(jsonResponse(report))
      if (path.startsWith('/api/logs/event?')) {
        const signal = init?.signal as AbortSignal
        eventSignals.push(signal)
        if (eventMode === 'hang') {
          return new Promise<Response>((_resolve, reject) => {
            const abort = () => reject(new DOMException('Aborted', 'AbortError'))
            if (signal.aborted) abort()
            else signal.addEventListener('abort', abort, { once: true })
          })
        }
        return Promise.resolve(jsonResponse({ error: 'private /srv/path' }, 403))
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')

    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    await user.click(await screen.findByRole('button', { name: '取消' }))
    await waitFor(() =>
      expect(screen.getByTestId('usage-original')).toHaveTextContent('已取消读取原件信息'),
    )
    expect(eventSignals[0].aborted).toBe(true)
    expect(screen.queryByTestId('usage-original-file')).not.toBeInTheDocument()

    eventMode = 'forbidden'
    await user.click(screen.getByRole('button', { name: '按需加载原件信息' }))
    const alert = await within(screen.getByTestId('usage-original')).findByRole('alert')
    expect(alert).toHaveTextContent('没有执行此操作的权限')
    expect(screen.getByTestId('usage-original')).not.toHaveTextContent('/srv/path')
    // The surrounding detail remains visible while the original lookup failed.
    expect(screen.getByTestId('usage-detail')).toBeInTheDocument()
  })

  it('shows missing-basis explicitly instead of guessing an original URL', async () => {
    const report = reportWith({
      details: [
        makeDetail({
          record_event_id: undefined,
          record_digest: undefined,
          record_rel: undefined,
        }),
      ],
    })
    vi.stubGlobal('fetch', usageFetch(report))
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    expect(screen.getByTestId('usage-original-missing-basis')).toHaveTextContent(
      '原件定位依据缺失：未记录事件 ID 或原件摘要。',
    )
    expect(screen.getByTestId('usage-original-missing-basis')).toHaveTextContent(
      '可定位范围：项目 demo',
    )
    expect(screen.getByTestId('usage-original-missing-basis')).toHaveTextContent(
      '记录渠道 team',
    )
    expect(screen.queryByRole('button', { name: /原件/ })).not.toBeInTheDocument()
  })

  it('mounts the private archive component with Intake locator fields only', async () => {
    const report = reportWith({
      details: [
        makeDetail({
          channel: 'web',
          record_channel: 'web',
          record_conversation: 'conv-private',
          record_key: 'msg:9:call:01',
          record_kind: 'call',
          call_kind: 'discussion',
          record_event_id: undefined,
          record_digest: undefined,
          record_rel: undefined,
          record_attempt: undefined,
          issue: '',
          record_time: '2026-03-01T09:00:00+08:00',
        }),
      ],
    })
    vi.stubGlobal('fetch', usageFetch(report))
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    expect(screen.getAllByTestId('private-archive')).toHaveLength(1)
    expect(privateCalls).toHaveLength(1)
    expect(privateCalls[0]).toMatchObject({
      recordChannel: 'web',
      recordConversation: 'conv-private',
      recordKey: 'msg:9:call:01',
      recordKind: 'call',
      callKind: 'discussion',
      project: 'demo',
      issue: '',
      recordTime: '2026-03-01T09:00:00+08:00',
    })
    expect(privateCalls[0]).not.toHaveProperty('recordDownloadUrl')
  })
})

describe('OpsUsage cross-entry locate and failure/cancel paths', () => {
  it('prefills supported locate fields, ignores unsupported ones explicitly and updates the shared project', async () => {
    const locate = {
      project: 'other',
      issue: '42',
      channel: 'team',
      conversation: 'conv-1',
      role: 'worker',
      agent: 'w1',
      device: 'gpu1',
      cli: 'codex',
      provider: 'openai',
      model: 'gpt-x',
      state: 'missing',
      date: '2026-03-01',
      timeZone: 'Asia/Shanghai',
      limit: 10,
      call: 'call-1',
      candidate: 'candidate-sha',
      since: '2026-03-01T00:00:00Z',
    } as unknown as Parameters<typeof OpsUsage>[0]['initialLocate']
    const calls: string[] = []
    const fetchFn = vi.fn(async (path: string) => {
      calls.push(path)
      return jsonResponse(reportWith())
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    render(<OpsUsage {...props} initialLocate={locate} />)
    await screen.findByTestId('usage-report')
    expect(props.onProjectChange).toHaveBeenCalledWith('other')
    expect(calls).toHaveLength(1)
    const q = new URL(calls[0], 'http://x').searchParams
    expect(q.get('project')).toBe('other')
    expect(q.get('issue')).toBe('42')
    expect(q.get('conversation')).toBe('conv-1')
    expect(q.get('state')).toBe('missing')
    expect(q.get('date')).toBe('2026-03-01')
    expect(q.get('time_zone')).toBe('Asia/Shanghai')
    expect(q.get('limit')).toBe('10')
    expect(q.has('candidate')).toBe(false)
    expect(q.has('call')).toBe(false)
    expect(q.has('since')).toBe(false)
    const banner = screen.getByTestId('usage-locate-banner')
    expect(banner).toHaveTextContent('定位参数：')
    expect(banner).toHaveTextContent('candidate')
    expect(banner).toHaveTextContent('call')
    expect(banner).toHaveTextContent('since')
    expect(banner).toHaveTextContent('已忽略')
  })

  it('shows a redacted error with its source/scope, clears stale results and retries', async () => {
    let fail = true
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) {
        if (fail) return jsonResponse({ error: 'secret /srv/path' }, 503)
        return jsonResponse(reportWith())
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    const alert = await screen.findByTestId('usage-error')
    expect(alert).toHaveAttribute('role', 'alert')
    expect(alert).toHaveTextContent('服务暂时不可用，请稍后重试')
    expect(alert).toHaveTextContent('来源：GET /api/usage')
    expect(alert).toHaveTextContent('项目 demo')
    expect(alert).not.toHaveTextContent('secret')
    expect(screen.queryByRole('table', { name: '用量聚合' })).not.toBeInTheDocument()

    fail = false
    await user.click(within(alert).getByRole('button', { name: '重试' }))
    expect(await screen.findByTestId('usage-report')).toBeInTheDocument()
  })

  it('treats a malformed report as an error instead of an empty complete result', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse({ rows: [{ requests: 'x' }] })
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    render(<OpsUsage {...baseProps()} />)
    expect(await screen.findByTestId('usage-error')).toHaveTextContent(
      '用量响应格式异常，未显示结果',
    )
    expect(screen.queryByTestId('usage-report')).not.toBeInTheDocument()
  })

  it('validates query parameters locally without issuing an invalid request', async () => {
    const fetchFn = vi.fn(async () => jsonResponse(reportWith()))
    vi.stubGlobal('fetch', fetchFn)
    render(
      <OpsUsage
        {...baseProps()}
        initialLocate={
          { date: '2026-13-99', timeZone: 'Mars/Olympus' } as unknown as Parameters<
            typeof OpsUsage
          >[0]['initialLocate']
        }
      />,
    )
    expect(await screen.findByTestId('usage-error')).toHaveTextContent(
      'date 需要 YYYY-MM-DD 格式',
    )
    expect(fetchFn).not.toHaveBeenCalled()
  })

  it('cancels an in-flight query without showing partial data and can query again', async () => {
    const signals: AbortSignal[] = []
    let mode: 'hang' | 'ok' = 'hang'
    const fetchFn = vi.fn((path: string, init?: RequestInit) => {
      if (path.startsWith('/api/usage?')) {
        const signal = init?.signal as AbortSignal
        signals.push(signal)
        if (mode === 'hang') {
          return new Promise<Response>((_resolve, reject) => {
            const abort = () => reject(new DOMException('Aborted', 'AbortError'))
            if (signal.aborted) abort()
            else signal.addEventListener('abort', abort, { once: true })
          })
        }
        return Promise.resolve(jsonResponse(reportWith()))
      }
      return Promise.reject(new Error('unexpected fetch: ' + path))
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    expect(await screen.findByTestId('usage-loading')).toHaveTextContent('正在查询用量')
    const cancel = await screen.findByRole('button', { name: '取消查询' })
    await user.click(cancel)
    expect(await screen.findByTestId('usage-status')).toHaveTextContent(
      '已取消本次用量查询，未显示不完整结果。',
    )
    expect(signals[0].aborted).toBe(true)
    expect(screen.queryByTestId('usage-report')).not.toBeInTheDocument()
    expect(screen.queryByTestId('usage-error')).not.toBeInTheDocument()

    mode = 'ok'
    await user.click(screen.getByRole('button', { name: '查询用量' }))
    expect(await screen.findByTestId('usage-report')).toBeInTheDocument()
    expect(signals).toHaveLength(2)
  })

  it('aborts the in-flight read when the view unmounts', async () => {
    const signals: AbortSignal[] = []
    const fetchFn = vi.fn((_path: string, init?: RequestInit) => {
      signals.push(init?.signal as AbortSignal)
      return new Promise<Response>(() => {})
    })
    vi.stubGlobal('fetch', fetchFn)
    const view = render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-loading')
    expect(signals).toHaveLength(1)
    expect(signals[0].aborted).toBe(false)
    view.unmount()
    expect(signals[0].aborted).toBe(true)
  })

  it('sends exact digest / clue locates to the logs entry and never adds unreliable filters', async () => {
    const digest = 'a'.repeat(64)
    const report = reportWith({
      details: [
        makeDetail({
          record_key: 'team-sess-1',
          fact: makeFact({ request_id: 'req-1' }),
        }),
        makeDetail({
          record_key: 'team-sess-2',
          record_digest: undefined,
          record_event_id: undefined,
          record_rel: undefined,
          fact: makeFact({ request_id: 'req-2' }),
        }),
      ],
    })
    vi.stubGlobal('fetch', usageFetch(report))
    const props = baseProps()
    const onLocate = vi.fn()
    const user = userEvent.setup()
    render(<OpsUsage {...props} onLocate={onLocate} initialLocate={null} />)
    await screen.findByTestId('usage-report')

    const buttons = screen.getAllByTestId('usage-to-logs')
    expect(buttons).toHaveLength(2)
    expect(buttons[0]).toHaveTextContent('在原始日志中定位该归档原件')
    await user.click(buttons[0])
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: { project: 'demo', issue: '42', digest },
    })

    expect(buttons[1]).toHaveTextContent('在原始日志中搜索该启动记录（线索，非唯一）')
    await user.click(buttons[1])
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: {
        project: 'demo',
        issue: '42',
        kind: 'journal',
        q: JSON.stringify('team-sess-2'),
      },
    })
    for (const call of onLocate.mock.calls) {
      const locate = call[0].locate
      expect(locate).not.toHaveProperty('agent')
      expect(locate).not.toHaveProperty('model')
      expect(locate).not.toHaveProperty('session')
      expect(locate).not.toHaveProperty('attempt')
    }
  })
})

describe('OpsUsage shared-project switch', () => {
  it('clears old results, drill-down, locate banner and inherited filters without re-querying', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(reportWith())
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    const view = render(
      <OpsUsage
        {...props}
        initialLocate={{ project: 'demo', issue: '42', agent: 'w1' } as unknown as Parameters<
          typeof OpsUsage
        >[0]['initialLocate']}
      />,
    )
    await screen.findByTestId('usage-report')
    expect(screen.getByTestId('usage-locate-banner')).toBeInTheDocument()
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('42')
    // open an aggregate drill-down (an expanded selection)
    const row = screen.getAllByTestId('usage-row')[0]
    await userEvent.click(within(row).getByRole('button', { name: '下钻明细' }))
    expect(screen.getByTestId('usage-details-summary')).toHaveTextContent('已按聚合下钻')
    expect(fetchFn).toHaveBeenCalledTimes(1)

    view.rerender(<OpsUsage {...props} project="other" />)
    await waitFor(() => {
      expect(screen.queryByTestId('usage-report')).not.toBeInTheDocument()
    })
    expect(screen.queryByTestId('usage-locate-banner')).not.toBeInTheDocument()
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('')
    expect(screen.getByLabelText('用量成员筛选')).toHaveValue('')
    expect(screen.queryByTestId('usage-details-summary')).not.toBeInTheDocument()
    expect(screen.queryByTestId('usage-error')).not.toBeInTheDocument()
    expect(screen.queryByTestId('usage-status')).not.toBeInTheDocument()
    // no automatic re-query after the switch — the next search is user-initiated
    expect(fetchFn).toHaveBeenCalledTimes(1)

    await userEvent.click(screen.getByRole('button', { name: '查询用量' }))
    expect(await screen.findByTestId('usage-report')).toBeInTheDocument()
    const q = new URL(fetchFn.mock.calls[1][0] as string, 'http://x').searchParams
    expect(q.get('project')).toBe('other')
    expect(q.get('issue')).toBeNull()
  })

  it('aborts an in-flight query when the shared project switches', async () => {
    const signals: AbortSignal[] = []
    const fetchFn = vi.fn((_path: string, init?: RequestInit) => {
      signals.push(init?.signal as AbortSignal)
      return new Promise<Response>(() => {})
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    const view = render(<OpsUsage {...props} />)
    await screen.findByTestId('usage-loading')
    view.rerender(<OpsUsage {...props} project="other" />)
    expect(signals[0].aborted).toBe(true)
    expect(screen.queryByTestId('usage-loading')).not.toBeInTheDocument()
    expect(fetchFn).toHaveBeenCalledTimes(1)
  })

  it('keeps the report and locate banner when a locate moves the shared project to its own target', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(reportWith())
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    const view = render(
      <OpsUsage
        {...props}
        initialLocate={{ project: 'other', issue: '42' } as unknown as Parameters<
          typeof OpsUsage
        >[0]['initialLocate']}
      />,
    )
    await screen.findByTestId('usage-report')
    expect(props.onProjectChange).toHaveBeenCalledWith('other')
    view.rerender(<OpsUsage {...props} project="other" />)
    expect(screen.getByTestId('usage-report')).toBeInTheDocument()
    expect(screen.getByTestId('usage-locate-banner')).toBeInTheDocument()
    expect(fetchFn).toHaveBeenCalledTimes(1)
  })

  it('labels the report with the actual queried scope even after filters are edited', async () => {
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(reportWith())
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const user = userEvent.setup()
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    const scope = () => screen.getByTestId('usage-report-scope')
    expect(scope()).toHaveTextContent('项目 demo')
    expect(scope()).not.toHaveTextContent('工单')

    // editing a filter must not silently rewrite the scope of the shown report
    await user.type(screen.getByLabelText('用量工单号筛选'), '42')
    expect(scope()).not.toHaveTextContent('工单')

    await user.click(screen.getByRole('button', { name: '查询用量' }))
    expect(await screen.findByTestId('usage-report-scope')).toHaveTextContent('工单 42')
  })
})

describe('OpsUsage project and system scope (#848)', () => {
  it('locks the project entry to the current project and clears scope on a project switch', async () => {
    const calls: string[] = []
    const fetchFn = vi.fn(async (path: string) => {
      calls.push(path)
      if (path.startsWith('/api/usage?')) return jsonResponse(reportWith())
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    const user = userEvent.setup()
    const view = render(<OpsUsage {...props} lockedProject />)
    await screen.findByTestId('usage-report')
    const select = screen.getByLabelText('用量项目筛选') as HTMLSelectElement
    expect(select).toBeDisabled()
    expect(select).toHaveValue('demo')
    expect(within(select).queryByRole('option', { name: '全部项目' })).toBeNull()
    expect(select.closest('label')).toHaveTextContent('当前项目')
    const firstQ = new URL(calls[0], 'http://x').searchParams
    expect(firstQ.get('project')).toBe('demo')

    await user.type(screen.getByLabelText('用量工单号筛选'), '42')
    view.rerender(
      <OpsUsage {...props} lockedProject project="other" projects={['demo', 'other']} />,
    )
    await waitFor(() => expect(screen.queryByTestId('usage-report')).not.toBeInTheDocument())
    expect(screen.getByLabelText('用量工单号筛选')).toHaveValue('')
    expect(calls).toHaveLength(1)

    await user.click(screen.getByRole('button', { name: '查询用量' }))
    await screen.findByTestId('usage-report')
    const q = new URL(calls[1], 'http://x').searchParams
    expect(q.get('project')).toBe('other')
    expect(q.has('issue')).toBe(false)
  })

  it('keeps same-name members apart by real project when drilling to originals and logs', async () => {
    const digestDemo = 'a'.repeat(64)
    const digestOther = 'b'.repeat(64)
    const report = reportWith({
      rows: [
        makeRow({ project: 'demo', issue: '42', agent: 'alice', model: 'gpt-x' }),
        makeRow({ project: 'other', issue: '42', agent: 'alice', model: 'gpt-x' }),
      ],
      details: [
        makeDetail({
          project: 'demo',
          issue: '42',
          agent: 'alice',
          record_key: 'team-demo',
          record_event_id: 'evt-demo',
          record_digest: digestDemo,
          record_rel: 'usage.json',
          fact: makeFact({ request_id: 'req-shared', model: 'gpt-x' }),
        }),
        makeDetail({
          project: 'other',
          issue: '42',
          agent: 'alice',
          record_key: 'team-other',
          record_event_id: 'evt-other',
          record_digest: digestOther,
          record_rel: 'usage.json',
          fact: makeFact({ request_id: 'req-shared', model: 'gpt-x' }),
        }),
      ],
    })
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(report)
      if (path.startsWith('/api/logs/event?')) {
        const url = new URL(path, 'http://x')
        const project = url.searchParams.get('project')
        const digest = project === 'demo' ? digestDemo : digestOther
        return jsonResponse({
          journal: {
            files: [
              {
                rel: 'usage.json',
                digest,
                status: 'online',
                download_url: `/api/logs/artifact?project=${project}&issue=42&digest=${digest}`,
              },
            ],
            gaps: [],
          },
        })
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    const onLocate = vi.fn()
    const user = userEvent.setup()
    render(<OpsUsage {...props} project="" onLocate={onLocate} />)
    await screen.findByTestId('usage-report')
    const q0 = new URL(fetchFn.mock.calls[0][0] as string, 'http://x').searchParams
    expect(q0.has('project')).toBe(false)

    const rows = screen.getAllByTestId('usage-row')
    expect(rows).toHaveLength(2)
    expect(within(rows[0]).getAllByRole('cell')[1]).toHaveTextContent('demo')
    expect(within(rows[1]).getAllByRole('cell')[1]).toHaveTextContent('other')

    const cards = screen.getAllByTestId('usage-detail')
    expect(cards).toHaveLength(2)
    const otherCard = cards.find((c) => c.textContent?.includes('记录键 team-other'))
    expect(otherCard).toBeDefined()
    expect(otherCard).toHaveTextContent('other')
    expect(otherCard).toHaveTextContent('成员 alice')
    await user.click(within(otherCard as HTMLElement).getByRole('button', { name: '按需加载原件信息' }))
    await waitFor(() =>
      expect(within(otherCard as HTMLElement).getAllByTestId('usage-original-file')).toHaveLength(1),
    )
    const eventCalls = fetchFn.mock.calls
      .map((c) => String(c[0]))
      .filter((p) => p.startsWith('/api/logs/event?'))
    expect(eventCalls).toEqual([
      '/api/logs/event?project=other&issue=42&id=evt-other',
    ])
    await user.click(within(otherCard as HTMLElement).getByTestId('usage-to-logs'))
    expect(onLocate).toHaveBeenLastCalledWith({
      view: 'logs',
      locate: { project: 'other', issue: '42', digest: digestOther },
    })
    await user.click(within(otherCard as HTMLElement).getByRole('button', { name: '打开工单' }))
    expect(props.onOpenIssue).toHaveBeenLastCalledWith('other', '42')
  })

  it('does not borrow the selected project for shared or historical details missing project scope', async () => {
    const digest = 'c'.repeat(64)
    const report = reportWith({
      rows: [
        makeRow({
          project: undefined,
          issue: undefined,
          channel: 'web',
          role: 'intake',
          agent: 'intake-1',
          model: 'gpt-x',
        }),
      ],
      details: [
        makeDetail({
          project: undefined,
          issue: undefined,
          channel: 'web',
          role: 'intake',
          agent: 'intake-1',
          record_channel: 'team',
          record_key: 'team-shared',
          record_event_id: 'evt-shared',
          record_digest: digest,
          record_rel: 'usage.json',
        }),
      ],
    })
    const fetchFn = vi.fn(async (path: string) => {
      if (path.startsWith('/api/usage?')) return jsonResponse(report)
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchFn)
    const props = baseProps()
    render(<OpsUsage {...props} project="demo" onLocate={vi.fn()} />)
    await screen.findByTestId('usage-report')
    const q = new URL(fetchFn.mock.calls[0][0] as string, 'http://x').searchParams
    expect(q.get('project')).toBe('demo')

    const row = screen.getByTestId('usage-row')
    expect(within(row).getAllByRole('cell')[1]).toHaveTextContent('未记录')
    const card = screen.getByTestId('usage-detail')
    expect(card).toHaveTextContent('项目/工单未记录')
    expect(within(card).queryByRole('button', { name: '打开工单' })).not.toBeInTheDocument()
    expect(within(card).queryByTestId('usage-to-logs')).not.toBeInTheDocument()
    const basis = within(card).getByTestId('usage-original-missing-basis')
    expect(basis).toHaveTextContent('缺少项目或工单范围')
    expect(basis).toHaveTextContent('可定位范围')
    expect(basis).toHaveTextContent('记录键 team-shared')
    expect(basis).toHaveTextContent('原件事件 evt-shared')
    expect(basis).not.toHaveTextContent('项目 demo')
    expect(fetchFn).toHaveBeenCalledTimes(1)
  })

  it('never presents a gapped empty report as zero usage or no execution', async () => {
    const report = reportWith({
      rows: [],
      details: [],
      gaps: [
        {
          scope: 'journal:launch-x',
          reason: 'unreadable archive',
          from: '2026-03-01T00:00:00Z',
          to: '2026-03-01T01:00:00Z',
        },
      ],
    })
    vi.stubGlobal('fetch', usageFetch(report))
    render(<OpsUsage {...baseProps()} />)
    await screen.findByTestId('usage-report')
    expect(screen.getByTestId('usage-gaps')).toHaveTextContent('结果不完整')
    expect(screen.getByTestId('usage-rows-empty')).toHaveTextContent('读取缺口未计入')
    expect(screen.getByTestId('usage-rows-empty')).toHaveTextContent(
      '不能据此判断为零用量或没有执行',
    )
    expect(screen.getByTestId('usage-details-empty')).toHaveTextContent('读取缺口范围未计入')
    expect(screen.getByTestId('usage-details-empty')).toHaveTextContent(
      '不能据此判断为未执行或零用量',
    )
  })
})
