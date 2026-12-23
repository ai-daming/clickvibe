import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen } from '@testing-library/react'
import OpsRuntime from './components/ops/OpsRuntime'
import { normalizeStatus } from './components/ops/runtimeModel'
import type { StatusResponse } from './api/types'
import { jsonResponse } from './test/helpers'

// 审计留证 regression coverage ported from the retired status_test.mjs
// (issue #706): complete status, pending gaps with the bounded window and
// truncation notice, unpreserved facts and diagnostics, unrouted scopes that
// never invent a route, XSS gaps rendered as plain text only, and malformed
// audit_preservation responses rejected as a whole with the old snapshot
// cleared and a fixed redacted error.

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

async function renderLoaded(status: unknown = makeStatus()) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (path: string, init?: RequestInit) => {
      expect(path).toBe('/api/status')
      expect(init?.cache).toBe('no-store')
      return jsonResponse(status)
    }),
  )
  render(<OpsRuntime {...props} />)
  await screen.findByTestId('runtime-data')
}

afterEach(() => {
  cleanup()
  vi.unstubAllGlobals()
})

describe('审计留证 (runtime view, ported from status_test.mjs)', () => {
  it('legacy response without audit_preservation renders no audit section', async () => {
    await renderLoaded()
    expect(screen.queryByTestId('runtime-audit')).not.toBeInTheDocument()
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
      '审计待补 3 条：事实已保全，归档恢复后自动补齐，不重做外部动作。',
    )
    expect(box).toHaveTextContent('demo#12')
    expect(box).toHaveTextContent('evt-1')
    expect(box).toHaveTextContent('归档目录暂不可写')
    expect(box).toHaveTextContent('保全时间：')
    expect(box).toHaveTextContent('未路由（*）')
    expect(box).toHaveTextContent('evt-2')
    expect(box).toHaveTextContent('未路由事实待补')
    expect(screen.getByTestId('runtime-audit-truncated')).toHaveTextContent('仅列出前 2 条')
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
    expect(box).toHaveTextContent('未路由（*）')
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
    ['null last_unpreserved', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: null } }],
    ['last_unpreserved missing reason', (d) => { d.audit_preservation = { pending: 0, complete: false, last_unpreserved: { scope: '*', at: '2026-12-20T00:00:00Z' } } }],
    ['non-string diagnostic', (d) => { d.audit_preservation = { pending: 0, complete: false, diagnostic: 42 } }],
  ]

  it.each(bads)('malformed %s is rejected as a whole with a fixed redacted error', async (_name, mutate) => {
    const bad = clone(makeStatus()) as unknown as Record<string, unknown>
    mutate(bad)
    vi.stubGlobal(
      'fetch',
      vi.fn(async (path: string, init?: RequestInit) => {
        expect(path).toBe('/api/status')
        expect(init?.cache).toBe('no-store')
        return jsonResponse(bad)
      }),
    )
    render(<OpsRuntime {...props} />)
    expect(await screen.findByTestId('runtime-error')).toHaveTextContent('运行态数据异常')
    expect(screen.queryByTestId('runtime-data')).not.toBeInTheDocument()
    expect(screen.queryByTestId('runtime-audit')).not.toBeInTheDocument()
    // The fixed error must not echo the malformed audit payload back.
    const err = screen.getByTestId('runtime-error')
    expect(err).not.toHaveTextContent('demo#1')
    expect(err).not.toHaveTextContent('待补')
  })

  it('normalizeStatus mirrors the boundary contract', () => {
    expect(normalizeStatus({ ...makeStatus(), audit_preservation: null })).toBeNull()
    expect(
      normalizeStatus({ ...makeStatus(), audit_preservation: { pending: 1, complete: false } }),
    ).not.toBeNull()
    expect(
      normalizeStatus({ ...makeStatus(), audit_preservation: { pending: -1, complete: false } }),
    ).toBeNull()
  })
})
