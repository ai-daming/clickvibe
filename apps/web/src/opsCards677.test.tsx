import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import OpsOverview from './components/ops/OpsOverview'
import {
  ACTIVE_MEMBER_LIMIT,
  activeMembers,
  allActiveMembers,
  blockedKind,
  dependencyReason,
  downstreamCount,
  downstreamCounts,
  formatRunSeconds,
  hasRunClock,
  itemStatusLabel,
  memberOverflow,
  runSecondsAt,
  stallLine,
} from './components/ops/overviewModel'
import type { Item, MemberProgress } from './api/types'
import { itemsResponse, jsonResponse, makeItem } from './test/helpers'

// #677 Web Console card presentation: two-micro-row header, live running
// clock extrapolation, four blocked display subclasses with simplified
// dependency reasons, whitelisted Team caps and empty fallbacks.

function card(patch: Partial<Item> = {}): Item {
  return makeItem(patch)
}

// Only for malformed wire fixtures exercising the defensive fallbacks.
function rawProgress(value: Record<string, unknown>): NonNullable<Item['progress']> {
  return value as unknown as NonNullable<Item['progress']>
}

function renderWith(items: Item[]) {
  const fetchMock = vi.fn(async (path: string) => {
    if (path.startsWith('/api/items')) return jsonResponse(itemsResponse(items))
    throw new Error('unexpected fetch: ' + path)
  })
  vi.stubGlobal('fetch', fetchMock)
  render(
    <OpsOverview
      projects={['demo', 'other']}
      project=""
      onProjectChange={() => {}}
      onOpenIssue={() => {}}
    />,
  )
  return fetchMock
}

async function settle() {
  for (let i = 0; i < 8; i++) {
    await act(async () => {
      await Promise.resolve()
    })
  }
}

afterEach(() => {
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('#677 card top two micro rows', () => {
  it('leads with #N · project and ↑/↓ counts, then status, run time and activity', async () => {
    const demo7 = card({
      project: 'demo',
      issue: { id: '7', title: '上游工单', body: '' },
      status: 'available',
    })
    const main = card({
      project: 'demo',
      issue: { id: '42', title: '卡片主工单', body: '' },
      status: 'running',
      run_seconds: 1470,
      waiting_for: ['demo#7'],
      progress: { stage: '方案与开发验证', pulse: '正在执行', needs_action: false, active_at: '15:04' },
    })
    renderWith([main, demo7])

    const card42 = await screen.findByTestId('ops-item-demo-42')
    const idEl = within(card42).getByTestId('issue-id')
    const projectEl = within(card42).getByTestId('issue-project')
    const counts = within(card42).getByTestId('dependency-counts')
    const badge = within(card42).getByTestId('status-badge')
    const runTime = within(card42).getByTestId('run-time')

    expect(idEl).toHaveTextContent('#42')
    expect(projectEl).toHaveTextContent('demo')
    expect(counts).toHaveTextContent('↑1 ↓0')
    expect(counts).toHaveAttribute('title', '上游依赖 1 个 · 下游依赖 0 个')
    expect(badge).toHaveTextContent('进行中')
    expect(runTime).toHaveTextContent('累计运行 24m')
    expect(within(card42).getByTestId('active-at')).toHaveTextContent('最近活跃 15:04')

    // DOM order: row 1 (#N · project + counts) before row 2 (badge/time).
    expect(idEl.compareDocumentPosition(projectEl) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(counts.compareDocumentPosition(badge) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(runTime.compareDocumentPosition(within(card42).getByText('卡片主工单')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()

    // No PR branch: no redundant bottom metadata line and #N appears once.
    expect(within(card42).queryByTestId('pr-branch')).toBeNull()
    expect(within(card42).getAllByText('#42')).toHaveLength(1)
  })

  it('shows the PR branch bottom metadata row only when a branch exists', async () => {
    const withBranch = card({
      project: 'other',
      issue: { id: '9', title: '带分支', body: '' },
      status: 'available',
      pr: { id: 'p9', branch: 'feat/card-layout', head: '', base: '' },
    })
    const withoutBranch = card({
      project: 'other',
      issue: { id: '10', title: '无分支', body: '' },
      status: 'available',
    })
    renderWith([withBranch, withoutBranch])

    const branchCard = await screen.findByTestId('ops-item-other-9')
    expect(within(branchCard).getByTestId('pr-branch')).toHaveTextContent('feat/card-layout')
    expect(within(branchCard).getAllByText('#9')).toHaveLength(1)

    const plainCard = screen.getByTestId('ops-item-other-10')
    expect(within(plainCard).queryByTestId('pr-branch')).toBeNull()
    expect(within(plainCard).getAllByText('#10')).toHaveLength(1)
  })

  it('counts upstream from blocked_by (legacy waiting_for fallback) and downstream across listed items', async () => {
    const first = card({
      project: 'demo',
      issue: { id: '1', title: '依赖二号', body: '' },
      status: 'blocked',
      blocked_by: ['demo#2'],
      detail: '带排除标签',
    })
    const second = card({
      project: 'demo',
      issue: { id: '2', title: '被依赖', body: '' },
      status: 'available',
    })
    const third = card({
      project: 'demo',
      issue: { id: '3', title: 'legacy 等待', body: '' },
      status: 'blocked',
      waiting_for: ['demo#2'],
    })
    renderWith([first, second, third])

    const c1 = await screen.findByTestId('ops-item-demo-1')
    const c2 = screen.getByTestId('ops-item-demo-2')
    const c3 = screen.getByTestId('ops-item-demo-3')
    expect(within(c1).getByTestId('dependency-counts')).toHaveTextContent('↑1 ↓0')
    expect(within(c2).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓2')
    expect(within(c3).getByTestId('dependency-counts')).toHaveTextContent('↑1 ↓0')

    // One-pass summary matches the per-item lookup, including self refs.
    const selfRef = card({
      project: 'demo',
      issue: { id: '4', title: '自引用', body: '' },
      status: 'blocked',
      blocked_by: ['demo#4'],
    })
    const all = [first, second, third, selfRef]
    const counts = downstreamCounts(all)
    expect(counts.get('demo#2')).toBe(2)
    expect(counts.get('demo#4')).toBeUndefined()
    expect(downstreamCount(all, second)).toBe(2)
    expect(downstreamCount(all, selfRef)).toBe(0)
  })
})

describe('#677 blocked display subclasses and simplified reasons', () => {
  it('differentiates dependency, CI, retry and real block by structured fields only', async () => {
    const local = new Date('2026-12-22T06:05:09Z').toLocaleString('zh-CN', { hour12: false })
    const items = [
      card({
        issue: { id: '1', title: '依赖同项目', body: '' },
        status: 'blocked',
        waiting_for: ['demo#601'],
        blocked_by: ['demo#601'],
        detail: 'waiting for dependency: demo#601',
      }),
      card({
        issue: { id: '2', title: '依赖跨项目', body: '' },
        status: 'blocked',
        waiting_for: ['other#7'],
        detail: 'waiting for dependency: other#7',
      }),
      card({
        issue: { id: '3', title: '多个依赖', body: '' },
        status: 'blocked',
        waiting_for: ['demo#601', 'other#7'],
        detail: 'waiting for dependency: demo#601, other#7',
      }),
      card({
        issue: { id: '4', title: '等 CI', body: '' },
        status: 'blocked',
        wait_kind: 'checks',
        wait_next: '2026-12-22T06:05:09Z',
        detail: '正在等待 CI 检查完成',
      }),
      card({
        issue: { id: '5', title: '等重试', body: '' },
        status: 'blocked',
        wait_kind: 'remote',
        wait_next: '2026-12-22T06:05:09Z',
        detail: '外部服务暂时不可用',
      }),
      card({
        issue: { id: '6', title: '真受阻', body: '' },
        status: 'blocked',
        blocked_by: ['demo#1'],
        detail: '带排除标签 draft，暂不领取',
      }),
    ]
    renderWith(items)

    const c1 = await screen.findByTestId('ops-item-demo-1')
    expect(within(c1).getByTestId('status-badge')).toHaveTextContent('等待依赖')
    expect(within(c1).getByTestId('status-badge')).toHaveClass('bg-amber-100')
    expect(within(c1).getByTestId('item-reason')).toHaveTextContent('等待 #601')
    expect(within(c1).getByTestId('item-reason').textContent).not.toContain('waiting for')

    const c2 = screen.getByTestId('ops-item-demo-2')
    expect(within(c2).getByTestId('status-badge')).toHaveTextContent('等待依赖')
    expect(within(c2).getByTestId('item-reason')).toHaveTextContent('等待 other#7')

    const c3 = screen.getByTestId('ops-item-demo-3')
    expect(within(c3).getByTestId('item-reason')).toHaveTextContent('等待 #601、other#7')

    const c4 = screen.getByTestId('ops-item-demo-4')
    expect(within(c4).getByTestId('status-badge')).toHaveTextContent('等待 CI')
    expect(within(c4).getByTestId('status-badge')).not.toHaveClass('bg-amber-100')
    expect(within(c4).getByTestId('item-reason')).toHaveTextContent('下次查询：' + local)

    const c5 = screen.getByTestId('ops-item-demo-5')
    expect(within(c5).getByTestId('status-badge')).toHaveTextContent('等待重试')
    expect(within(c5).getByTestId('status-badge')).not.toHaveClass('bg-amber-100')
    expect(within(c5).getByTestId('item-reason')).toHaveTextContent('下次重试：' + local)

    // blocked_by alone is NOT a dependency wait: the card stays warning 受阻.
    const c6 = screen.getByTestId('ops-item-demo-6')
    expect(within(c6).getByTestId('status-badge')).toHaveTextContent('受阻')
    expect(within(c6).getByTestId('status-badge').className).toContain('bg-danger/10')
    expect(within(c6).getByTestId('status-badge')).not.toHaveClass('bg-amber-100')
    expect(within(c6).getByTestId('item-reason')).toHaveTextContent('带排除标签 draft，暂不领取')
  })

  it('classifies blocked subclasses and reasons in the pure model', () => {
    const dep = card({
      issue: { id: '11', title: 'dep', body: '' },
      status: 'blocked',
      waiting_for: ['demo#12'],
      detail: 'waiting for dependency: demo#12',
    })
    const blockedByOnly = card({
      issue: { id: '13', title: 'block', body: '' },
      status: 'blocked',
      blocked_by: ['demo#12'],
      detail: '带排除标签',
    })
    expect(blockedKind(dep)).toBe('dependency')
    expect(blockedKind(blockedByOnly)).toBe('block')
    expect(itemStatusLabel(dep)).toBe('等待依赖')
    expect(itemStatusLabel(blockedByOnly)).toBe('受阻')
    expect(dependencyReason(dep)).toBe('等待 #12')
    expect(stallLine(dep)).toBe('等待 #12')
    expect(stallLine(blockedByOnly)).toBe('带排除标签')
    expect(blockedKind(card({ status: 'blocked', wait_kind: 'checks' }))).toBe('checks')
    expect(blockedKind(card({ status: 'blocked', wait_kind: 'remote' }))).toBe('retry')
    expect(blockedKind(card({ status: 'running', wait_kind: 'remote' }))).toBe('')
  })
})

describe('#677 running clock formatting and live extrapolation', () => {
  it('formats readable durations and safely extrapolates from server facts', () => {
    expect(formatRunSeconds(0)).toBe('<1m')
    expect(formatRunSeconds(59)).toBe('<1m')
    expect(formatRunSeconds(60)).toBe('1m')
    expect(formatRunSeconds(24 * 60)).toBe('24m')
    expect(formatRunSeconds(65 * 60)).toBe('1h 05m')
    expect(formatRunSeconds(-10)).toBe('<1m')
    expect(formatRunSeconds(Number.NaN)).toBe('<1m')
    expect(formatRunSeconds(Number.POSITIVE_INFINITY)).toBe('<1m')

    const running = card({
      status: 'running',
      run_seconds: 120,
      run_started_at: '2026-12-23T12:00:00Z',
    })
    expect(runSecondsAt(running, Date.parse('2026-12-23T12:00:30Z'))).toBe(150)
    // A future/invalid start never subtracts from persisted history.
    expect(runSecondsAt(running, Date.parse('2026-12-23T11:59:00Z'))).toBe(120)
    expect(hasRunClock(running)).toBe(true)

    const legacy = card({ status: 'running' })
    expect(runSecondsAt(legacy, Date.parse('2026-12-23T12:00:30Z'))).toBe(0)
    expect(hasRunClock(legacy)).toBe(false)

    const malformed = card({
      status: 'running',
      run_seconds: -5,
      run_started_at: 'not-a-time',
    })
    expect(runSecondsAt(malformed, Date.parse('2026-12-23T12:00:30Z'))).toBe(0)
    expect(hasRunClock(malformed)).toBe(false)

    const badBase = card({
      status: 'running',
      run_seconds: Number.NaN,
      run_started_at: '2026-12-23T12:00:00Z',
    })
    expect(runSecondsAt(badBase, Date.parse('2026-12-23T12:00:45Z'))).toBe(45)
  })

  it('advances a running card clock live without refetching', async () => {
    vi.useFakeTimers()
    const base = new Date('2026-12-23T12:00:01Z')
    vi.setSystemTime(base)
    const item = card({
      status: 'running',
      run_seconds: 1440,
      run_started_at: new Date(base.getTime() - 30_000).toISOString(),
      progress: { stage: '方案与开发验证', pulse: '', needs_action: false },
    })
    const fetchMock = renderWith([item])
    await settle()

    const cardEl = screen.getByTestId('ops-item-demo-42')
    expect(within(cardEl).getByTestId('run-time')).toHaveTextContent('累计运行 24m')

    await act(async () => {
      vi.advanceTimersByTime(30_000)
    })
    expect(within(cardEl).getByTestId('run-time')).toHaveTextContent('累计运行 25m')
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})

describe('#677 Team progress caps and fallbacks', () => {
  it('shows only running/queued whitelisted members, caps at 3 and hovers detail', async () => {
    const item = card({
      status: 'running',
      progress: {
        stage: '独立审查中',
        pulse: '团队正在独立审查本次改动',
        needs_action: false,
        active_at: '15:04',
        members: [
          { role: 'lead', id: 'L1', state: 'running', activity: '梳理方案', elapsed_seconds: 720 },
          { role: 'worker', id: 'W1', state: 'running', activity: '运行测试', elapsed_seconds: 90, secret: 'SECRET-A' } as unknown as MemberProgress,
          { role: 'worker', id: 'W2', state: 'queued', activity: '', elapsed_seconds: 0 },
          { role: 'reviewer', id: 'R1', state: 'running', activity: '独立审查', elapsed_seconds: 30 },
          { role: 'worker', id: 'W3', state: 'running', activity: '写代码', elapsed_seconds: 10 },
          { role: 'worker', id: 'W4', state: 'idle', activity: '不应展示', elapsed_seconds: 50 },
          { role: 'worker', id: 'W5', state: 'stopped', activity: '不应展示', elapsed_seconds: 60 },
        ],
      },
    })
    renderWith([item])

    const cardEl = await screen.findByTestId('ops-item-demo-42')
    const progress = within(cardEl).getByTestId('team-progress')
    expect(within(progress).getByTestId('team-stage')).toHaveTextContent('阶段：独立审查中')
    const caps = within(progress).getAllByTestId('member-capsule')
    expect(caps).toHaveLength(3)
    expect(caps[0]).toHaveTextContent('Lead · 梳理方案')
    expect(caps[0]).toHaveAttribute('title', expect.stringContaining('L1'))
    expect(caps[0]).toHaveAttribute('title', expect.stringContaining('本轮已运行 12m'))
    expect(caps[1]).toHaveTextContent('Worker · 运行测试')
    expect(caps[2]).toHaveTextContent('Worker · 排队')
    expect(within(progress).getByTestId('member-overflow')).toHaveTextContent('+2')
    expect(within(progress).getByTestId('member-overflow').getAttribute('title')).toContain('R1')
    expect(within(progress).getByTestId('member-overflow').getAttribute('title')).toContain('W3')
    expect(cardEl.textContent).not.toContain('SECRET-A')
    expect(cardEl.textContent).not.toContain('不应展示')
    expect(within(cardEl).getByTestId('active-at')).toHaveTextContent('最近活跃 15:04')
  })

  it('falls back to the stage label and empty member state without NaN or crashes', async () => {
    const items = [
      card({
        issue: { id: '21', title: '无快照', body: '' },
        status: 'running',
      }),
      card({
        issue: { id: '22', title: '空成员', body: '' },
        status: 'running',
        progress: rawProgress({ stage: '', pulse: '', needs_action: false, members: null }),
      }),
      card({
        issue: { id: '23', title: '坏成员字段', body: '' },
        status: 'running',
        progress: rawProgress({
          stage: '等待答复',
          pulse: '',
          needs_action: false,
          members: [
            null,
            { role: 'worker', id: 'W9', state: 'running', activity: 123, elapsed_seconds: -5 },
          ],
        }),
      }),
      card({
        issue: { id: '24', title: '非运行态', body: '' },
        status: 'paused',
        progress: {
          stage: '已暂停',
          pulse: '',
          needs_action: true,
          members: [{ role: 'lead', id: 'L9', state: 'running', activity: '不应展示', elapsed_seconds: 10 }],
        },
      }),
    ]
    renderWith(items)

    const c21 = await screen.findByTestId('ops-item-demo-21')
    expect(within(c21).getByTestId('team-stage')).toHaveTextContent('阶段：进行中')
    expect(within(c21).getByTestId('team-empty')).toHaveTextContent('暂无活跃成员')
    expect(c21.textContent).not.toContain('NaN')
    expect(within(c21).queryByTestId('run-time')).toBeNull()
    expect(within(c21).queryByTestId('member-capsule')).toBeNull()

    const c22 = screen.getByTestId('ops-item-demo-22')
    expect(within(c22).getByTestId('team-stage')).toHaveTextContent('阶段：进行中')
    expect(within(c22).getByTestId('team-empty')).toHaveTextContent('暂无活跃成员')
    expect(c22.textContent).not.toContain('NaN')

    const c23 = screen.getByTestId('ops-item-demo-23')
    expect(within(c23).getByTestId('team-stage')).toHaveTextContent('阶段：等待答复')
    const caps = within(c23).getAllByTestId('member-capsule')
    expect(caps).toHaveLength(1)
    expect(caps[0]).toHaveTextContent('Worker')
    expect(caps[0].getAttribute('title')).toContain('本轮已运行 <1m')
    expect(c23.textContent).not.toContain('NaN')

    // Non-running cards never show the running team strip.
    const c24 = screen.getByTestId('ops-item-demo-24')
    expect(within(c24).queryByTestId('team-progress')).toBeNull()
    expect(c24.textContent).not.toContain('不应展示')
  })

  it('computes active member caps and overflow defensively in the pure model', () => {
    const item = card({
      status: 'running',
      progress: {
        stage: '方案与开发验证',
        pulse: '',
        needs_action: false,
        members: [
          { role: 'lead', id: 'L', state: 'running', activity: 'a' },
          { role: 'worker', id: 'W1', state: 'queued' },
          { role: 'worker', id: 'W2', state: 'running', activity: 'b' },
          { role: 'reviewer', id: 'R', state: 'running', activity: 'c' },
          { role: 'worker', id: 'I', state: 'idle', activity: 'd' },
        ],
      },
    })
    expect(ACTIVE_MEMBER_LIMIT).toBe(3)
    expect(allActiveMembers(item).map((m) => m.id)).toEqual(['L', 'W1', 'W2', 'R'])
    expect(activeMembers(item).map((m) => m.id)).toEqual(['L', 'W1', 'W2'])
    expect(memberOverflow(item)).toBe(1)
    expect(activeMembers(card({ status: 'running' }))).toEqual([])
    expect(memberOverflow(card({ status: 'running', progress: rawProgress({ stage: '', pulse: '', needs_action: false, members: null }) }))).toBe(0)
  })
})

describe('#677 overview memoized counts and clock gating', () => {
  it('updates downstream counts and the live clock after project switch and refresh', async () => {
    vi.useFakeTimers()
    const base = new Date('2026-12-23T12:00:00Z')
    vi.setSystemTime(base)

    const initial = [
      card({
        project: 'demo',
        issue: { id: '1', title: 'demo 依赖', body: '' },
        status: 'running',
        run_seconds: 1470,
        run_started_at: new Date(base.getTime() - 30_000).toISOString(),
        blocked_by: ['demo#2', 'other#4'],
      }),
      card({
        project: 'demo',
        issue: { id: '2', title: 'demo 基础', body: '' },
        status: 'available',
      }),
      card({
        project: 'other',
        issue: { id: '4', title: 'other 运行', body: '' },
        status: 'running',
        run_seconds: 60,
        run_started_at: new Date(base.getTime() - 5_000).toISOString(),
      }),
      card({
        project: 'other',
        issue: { id: '5', title: 'other 下游', body: '' },
        status: 'available',
        blocked_by: ['other#4'],
      }),
    ]
    const refreshed = [
      initial[0],
      initial[1],
      card({
        project: 'other',
        issue: { id: '4', title: 'other 运行', body: '' },
        status: 'running',
        run_seconds: 180,
        run_started_at: new Date(base.getTime() - 5_000).toISOString(),
      }),
      card({
        project: 'other',
        issue: { id: '5', title: 'other 下游', body: '' },
        status: 'available',
      }),
    ]
    let isRefreshed = false
    const fetchMock = vi.fn(async (path: string) => {
      if (path.startsWith('/api/items')) {
        // Even a filtered request may return the unfiltered body; the
        // overview must count only the visible items it renders.
        return jsonResponse(itemsResponse(isRefreshed ? refreshed : initial))
      }
      throw new Error('unexpected fetch: ' + path)
    })
    vi.stubGlobal('fetch', fetchMock)
    const props = {
      projects: ['demo', 'other'],
      project: '',
      onProjectChange: () => {},
      onOpenIssue: () => {},
    }
    const { rerender } = render(<OpsOverview {...props} />)
    await settle()

    expect(within(screen.getByTestId('ops-item-demo-1')).getByTestId('dependency-counts')).toHaveTextContent('↑2 ↓0')
    expect(within(screen.getByTestId('ops-item-demo-2')).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓1')
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓2')
    expect(within(screen.getByTestId('ops-item-other-5')).getByTestId('dependency-counts')).toHaveTextContent('↑1 ↓0')
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('run-time')).toHaveTextContent('累计运行 1m')

    await act(async () => {
      vi.advanceTimersByTime(60_000)
    })
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('run-time')).toHaveTextContent('累计运行 2m')

    rerender(<OpsOverview {...props} project="other" />)
    await settle()
    expect(screen.queryByTestId('ops-item-demo-1')).toBeNull()
    // demo#1 is outside the visible list, so other#4 now has one dependent.
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓1')
    expect(within(screen.getByTestId('ops-item-other-5')).getByTestId('dependency-counts')).toHaveTextContent('↑1 ↓0')
    expect(fetchMock).toHaveBeenLastCalledWith(expect.stringContaining('/api/items?project=other'), expect.anything())

    isRefreshed = true
    fireEvent.click(screen.getByRole('button', { name: '刷新' }))
    await settle()
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓0')
    expect(within(screen.getByTestId('ops-item-other-5')).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓0')
    // 180s persisted + 65s elapsed since run_started_at at base+60s.
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('run-time')).toHaveTextContent('累计运行 4m')

    await act(async () => {
      vi.advanceTimersByTime(60_000)
    })
    expect(within(screen.getByTestId('ops-item-other-4')).getByTestId('run-time')).toHaveTextContent('累计运行 5m')
  })

  it('does not start the per-second tick when no visible card shows a run clock', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-23T12:00:00Z'))
    const intervalSpy = vi.spyOn(window, 'setInterval')
    const items = [
      card({
        project: 'demo',
        issue: { id: '1', title: '等待', body: '' },
        status: 'blocked',
        waiting_for: ['demo#2'],
        blocked_by: ['demo#2'],
      }),
      // Legacy running row with neither run_seconds nor run_started_at:
      // its clock is hidden, so it must not keep the shared tick alive.
      card({
        project: 'demo',
        issue: { id: '2', title: '旧运行记录', body: '' },
        status: 'running',
      }),
    ]
    const fetchMock = renderWith(items)
    await settle()

    expect(screen.getByTestId('ops-item-demo-1')).toBeInTheDocument()
    const legacy = screen.getByTestId('ops-item-demo-2')
    expect(within(legacy).getByTestId('dependency-counts')).toHaveTextContent('↑0 ↓1')
    expect(within(legacy).queryByTestId('run-time')).toBeNull()
    expect(intervalSpy).not.toHaveBeenCalled()

    await act(async () => {
      vi.advanceTimersByTime(10_000)
    })
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(intervalSpy).not.toHaveBeenCalled()
  })
})
