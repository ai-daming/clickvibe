import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react'
import OpsRuntime from './components/ops/OpsRuntime'
import { RUNTIME_SUBVIEWS, type RuntimeSubview } from './components/ops/contracts'
import type { StatusResponse } from './api/types'
import { jsonResponse } from './test/helpers'

const props = {
  projects: ['demo'],
  project: '',
  onProjectChange: () => {},
  onOpenIssue: () => {},
}

function makeStatus(): StatusResponse {
  return {
    runners: [
      {
        id: 'runner-a',
        capacity: 1,
        active: 0,
        version: 'dev',
        started_at: '2026-12-20T00:00:00Z',
        last_seen: '2026-12-20T00:05:00Z',
        online: true,
      },
    ],
    teams: [],
    projects: [],
    channels: { intake: { state: 'ok' }, feishu: { state: 'webhook' } },
  }
}

function clone<T>(v: T): T {
  return JSON.parse(JSON.stringify(v)) as T
}

async function renderLoaded(
  status: unknown = makeStatus(),
  page: RuntimeSubview = RUNTIME_SUBVIEWS[4],
  onOpenIssue = props.onOpenIssue,
) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/status')
      expect(init?.cache).toBe('no-store')
      return jsonResponse(status)
    }),
  )
  render(<OpsRuntime {...props} page={page} onOpenIssue={onOpenIssue} />)
  await screen.findByTestId('runtime-audit')
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('审计留证 (runtime view, ported from status_test.mjs)', () => {
  it('legacy response explicitly reports that the audit snapshot is missing', async () => {
    await renderLoaded()
    expect(screen.getByTestId('runtime-audit')).toHaveTextContent('未收到审计留证快照')
  })

  it('complete status shows the full-audit line and no gap copy', async () => {
    const d = clone(makeStatus())
    d.audit_preservation = { pending: 0, complete: true }
    await renderLoaded(d)
    const box = screen.getByTestId('runtime-audit')
    expect(box).toHaveTextContent('审计留证完整')
    expect(box).not.toHaveTextContent('审计待补')
    expect(box).not.toHaveTextContent('审计无法保全')
  })

  it('pending gaps: count, bounded window and truncation notice; unrouted scope stays *', async () => {
    const d = clone(makeStatus())
    d.audit_preservation = {
      pending: 3,
      complete: false,
      truncated: true,
      gaps: [
        {
          scope: 'demo#12',
          event_id: 'evt-1',
          preserved_at: '2026-12-20T00:00:00Z',
          reason: '归档目录暂不可写',
        },
        { scope: '*', event_id: 'evt-2', at: '2026-12-20T00:01:00Z', reason: '未路由事实待补' },
      ],
    }
    await renderLoaded(d)
    const box = screen.getByTestId('runtime-audit')
    expect(screen.getByTestId('runtime-audit-pending')).toHaveTextContent(
      '审计保全暂存 3 条',
    )
    expect(box).toHaveTextContent('demo#12')
    expect(box).toHaveTextContent('evt-1')
    expect(box).toHaveTextContent('归档目录暂不可写')
    expect(box).toHaveTextContent('保全时间：')
    expect(box).toHaveTextContent('未归属 · 系统范围')
    expect(box).toHaveTextContent('evt-2')
    expect(box).toHaveTextContent('未路由事实待补')
    expect(screen.getByTestId('runtime-audit-truncated')).toHaveTextContent('本次显示 2 条明细')
    expect(box).not.toHaveTextContent('审计留证完整')
    expect(box).not.toHaveTextContent('审计无法保全')
    // An unrouted gap must never invent a project or issue.
    expect(box).not.toHaveTextContent('demo#evt-2')
    expect(box).not.toHaveTextContent('demo · #evt-2')
  })

  it('unpreserved facts and diagnostics: restart cannot rebuild, copy is explicit', async () => {
    const d = clone(makeStatus())
    d.audit_preservation = {
      pending: 0,
      complete: false,
      unpreserved: 2,
      last_unpreserved: { scope: '*', event_id: 'evt-u', at: '2026-12-20T00:02:00Z', reason: '归档与保全均失败' },
      diagnostic: '保全目录不可读',
    }
    await renderLoaded(d)
    const box = screen.getByTestId('runtime-audit')
    expect(screen.getByTestId('runtime-audit-unpreserved')).toHaveTextContent(
      '审计无法保全 2 条：事实未落盘，进程重启后无法重建，请查看诊断。',
    )
    expect(box).toHaveTextContent('evt-u')
    expect(box).toHaveTextContent('未归属 · 系统范围')
    expect(box).toHaveTextContent('原因：归档与保全均失败')
    expect(screen.getByTestId('runtime-audit-diagnostic')).toHaveTextContent(
      '审计保全状态异常：保全目录不可读',
    )
    expect(box).not.toHaveTextContent('审计留证完整')
    expect(box).not.toHaveTextContent('审计待补')
  })

  it('untrusted gap fields render as text only, never as elements', async () => {
    const d = clone(makeStatus())
    d.audit_preservation = {
      pending: 1,
      complete: false,
      gaps: [
        {
          scope: '<script>window.__pwned=1</script>',
          event_id: '<img src=x onerror=window.__pwned=1>',
          preserved_at: '2026-12-20T00:00:00Z',
          reason: '"><svg onload=window.__pwned=1>',
        },
      ],
    }
    await renderLoaded(d)
    const box = screen.getByTestId('runtime-audit')
    for (const dangerous of ['img', 'script', 'svg']) {
      expect(box.querySelectorAll(dangerous)).toHaveLength(0)
    }
    expect(box).toHaveTextContent('<script>window.__pwned=1</script>')
    expect((window as { __pwned?: unknown }).__pwned).toBeUndefined()
  })

  const goodGap = {
    scope: 'demo#1',
    event_id: 'evt-1',
    preserved_at: '2026-12-20T00:00:00Z',
    reason: '待补',
  }

  it('shows a damaged system record without claiming that the fact can be supplemented', async () => {
    const damaged = { scope: '*', reason: '审计保全记录损坏' }
    await renderLoaded({
      ...makeStatus(),
      audit_preservation: { pending: 1, complete: false, gaps: [damaged] },
    }, RUNTIME_SUBVIEWS[0])
    const box = screen.getByTestId('runtime-audit')
    expect(screen.getByRole('region', { name: '需关注' })).toHaveTextContent('审计保全暂存 1 条')
    expect(box).toHaveTextContent('审计保全记录损坏')
    expect(box).toHaveTextContent('未归属 · 系统范围')
    expect(box).not.toHaveTextContent(/已保全待补|自动补齐|审计无法保全/)
    expect(within(box).queryByRole('button', { name: '打开来源工单' })).not.toBeInTheDocument()
  })

  it('keeps verified, unreadable and unpreserved records distinct in a truncated snapshot', async () => {
    await renderLoaded({
      ...makeStatus(),
      audit_preservation: {
        pending: 3, complete: false, truncated: true, unpreserved: 1,
        gaps: [goodGap, { scope: '*', reason: '审计保全记录不可读: permission denied' }],
      },
    })
    const [preserved, unreadable] = screen.getAllByTestId('runtime-audit-gap')
    expect(preserved).toHaveTextContent('已保全待补')
    expect(unreadable).toHaveTextContent('保全状态未确认')
    expect(unreadable).toHaveTextContent('未归属 · 系统范围')
    expect(unreadable).toHaveTextContent('审计保全记录不可读')
    expect(screen.getByTestId('runtime-audit-unpreserved')).toHaveTextContent('审计无法保全 1 条')
    expect(screen.getByTestId('runtime-audit-truncated')).toHaveTextContent('本次显示 2 条明细')
    expect(screen.getByTestId('runtime-audit')).not.toHaveTextContent('自动补齐')
  })

  it.each([
    [{ complete: false }, '审计保全暂存计数未返回'],
    [{ pending: -1, complete: false }, '审计保全暂存计数格式异常'],
    [{ pending: 2 }, '审计留证完整状态未返回'],
    [{ pending: 2, complete: 'true' }, '审计留证完整状态格式异常'],
  ])('keeps independent audit facts with summary %j', async (summary, problem) => {
    const onOpenIssue = vi.fn()
    await renderLoaded({
      ...makeStatus(),
      audit_preservation: {
        ...summary,
        gaps: [goodGap],
        unpreserved: 2,
        diagnostic: '保全目录不可读',
        last_unpreserved: { scope: 'alpha#12', at: '2026-12-20T00:02:00Z', reason: '归档与保全均失败' },
      },
    }, RUNTIME_SUBVIEWS[0], onOpenIssue)
    expect(screen.getByRole('alert')).toHaveTextContent(problem)
    expect(screen.getByRole('region', { name: '需关注' })).toHaveTextContent('审计无法保全 2 条')
    const box = screen.getByTestId('runtime-audit')
    expect(within(box).getByTestId('runtime-audit-unpreserved')).toHaveTextContent('审计无法保全 2 条')
    expect(within(box).getByTestId('runtime-audit-diagnostic')).toHaveTextContent('保全目录不可读')
    const [gap, last] = within(box).getAllByTestId('runtime-audit-gap')
    expect(gap).toHaveTextContent('evt-1')
    expect(last).toHaveTextContent('alpha#12')
    expect(last).toHaveTextContent('归档与保全均失败')
    fireEvent.click(within(last).getByRole('button', { name: '打开来源工单' }))
    expect(onOpenIssue).toHaveBeenCalledWith('alpha', '12')
    expect(box).not.toHaveTextContent(/未收到审计留证快照|审计留证完整：/)
    if ('pending' in summary && summary.pending === 2) {
      expect(within(box).getByTestId('runtime-audit-pending')).toHaveTextContent('审计保全暂存 2 条')
    } else {
      expect(within(box).getByTestId('runtime-audit-pending')).toHaveTextContent('审计保全暂存明细')
      expect(within(box).getByTestId('runtime-audit-pending')).not.toHaveTextContent(/\d+ 条/)
    }
  })
  const bads: Array<[string, (d: Record<string, unknown>) => void]> = [
    ['null audit_preservation', (d) => { d.audit_preservation = null }],
    ['array audit_preservation', (d) => { d.audit_preservation = [] }],
    ['string audit_preservation', (d) => { d.audit_preservation = 'ok' }],
    ['missing pending', (d) => { d.audit_preservation = { complete: true } }],
    ['negative pending', (d) => { d.audit_preservation = { pending: -1, complete: false } }],
    ['fractional pending', (d) => { d.audit_preservation = { pending: 1.5, complete: false } }],
    ['non-number pending', (d) => { d.audit_preservation = { pending: '0', complete: true } }],
    ['missing complete', (d) => { d.audit_preservation = { pending: 0 } }],
    ['non-boolean complete', (d) => { d.audit_preservation = { pending: 0, complete: 'true' } }],
    ['non-array gaps', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: {} } }],
    ['null gap', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [null] } }],
    ['gap missing scope', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ reason: 'x' }] } }],
    ['gap missing reason', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ scope: '*' }] } }],
    ['gap non-string event_id', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ ...goodGap, event_id: 42 }] } }],
    ['gap invalid preserved_at', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ ...goodGap, preserved_at: 'nope' }] } }],
    ['gap invalid at', (d) => { d.audit_preservation = { pending: 1, complete: false, gaps: [{ scope: '*', at: 42, reason: 'x' }] } }],
    ['non-boolean truncated', (d) => { d.audit_preservation = { pending: 1, complete: false, truncated: 'true' } }],
    ['negative unpreserved', (d) => { d.audit_preservation = { pending: 0, complete: false, unpreserved: -1 } }],
    ['non-number unpreserved', (d) => { d.audit_preservation = { pending: 0, complete: false, unpreserved: '1' } }],
    ['null unpreserved', (d) => { d.audit_preservation = { pending: 0, complete: true, unpreserved: null } }],
    ['null last_unpreserved', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: null } }],
    ['last_unpreserved missing reason', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: { scope: '*', at: '2026-12-20T00:00:00Z' } } }],
    ['non-string diagnostic', (d) => { d.audit_preservation = { pending: 0, complete: false, diagnostic: 42 } }],
  ]

  it.each(bads)('malformed %s reports a local audit problem', async (_name, mutate) => {
    const bad = clone(makeStatus()) as unknown as Record<string, unknown>
    mutate(bad)
    await renderLoaded(bad)
    expect(screen.getByRole('alert')).toHaveTextContent('GET /api/status 审计留证数据异常')
    expect(screen.getByTestId('runtime-audit')).not.toHaveTextContent('未收到审计留证快照')
    expect(screen.getByTestId('runtime-audit')).not.toHaveTextContent('审计留证完整')
    expect(screen.queryByTestId('runtime-error')).not.toBeInTheDocument()
  })

  it('keeps valid gap rows when a sibling row is unreadable', async () => {
    await renderLoaded({
      ...makeStatus(),
      audit_preservation: { pending: 2, complete: false, gaps: [null, goodGap] },
    })
    expect(screen.getByTestId('runtime-audit')).toHaveTextContent('审计保全暂存 2 条')
    expect(screen.getByTestId('runtime-audit-gap')).toHaveTextContent('evt-1')
    expect(screen.getByRole('alert')).toHaveTextContent('审计留证第 1 条待补记录格式异常')
    expect(screen.getAllByText('审计留证第 1 条待补记录格式异常')).toHaveLength(1)
  })

  it('keeps a last unpreserved record without inferring a total from it', async () => {
    await renderLoaded({
      ...makeStatus(),
      audit_preservation: {
        complete: true, pending: 0,
        last_unpreserved: { scope: 'issue:12', event_id: 'last-failure', reason: '写入失败' },
      },
    })
    expect(screen.getByTestId('runtime-audit-unpreserved')).toHaveTextContent('审计无法保全')
    expect(screen.getByTestId('runtime-audit-unpreserved')).not.toHaveTextContent('1 条')
    expect(screen.getByTestId('runtime-audit-gap')).toHaveTextContent('未归属 · 系统范围')
    expect(screen.getByTestId('runtime-audit-gap')).toHaveTextContent('issue:12')
    expect(screen.getByTestId('runtime-audit')).not.toHaveTextContent('审计留证完整')
  })
})
