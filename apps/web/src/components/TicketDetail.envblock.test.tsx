import { describe, expect, it, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import TicketDetail from './TicketDetail'
import type { ConvView } from '../api/types'
import type { EnvBlock } from '../api/types'

// Issue #1027: the original ticket detail renders the environment block only
// when the Server projected one. A record without env_block — every
// historical and unaffected item — keeps its exact existing rendering.

function item(over: Record<string, unknown> = {}) {
  return {
    project: 'demo',
    issue: { id: '42', title: '示例工单', body: '' },
    status: 'dev',
    pr: { id: '#1', branch: 'b', head: 'h', base: 'dev' },
    ...over,
  }
}

function discussion(itemObj: Record<string, unknown> | null): ConvView {
  return {
    project: 'demo',
    issue_id: '42',
    item: itemObj ?? undefined,
    messages: [],
  } as unknown as ConvView
}

function mockFetch(envBlock?: EnvBlock, withItem = true) {
  return vi.fn((path: string) => {
    if (path.startsWith('/api/issues/discussion')) {
      const base = withItem ? item(envBlock ? { env_block: envBlock } : {}) : null
      return Promise.resolve(
        new Response(JSON.stringify(discussion(base)), { status: 200, headers: { 'Content-Type': 'application/json' } }),
      )
    }
    if (path.startsWith('/api/logs')) {
      return Promise.resolve(new Response(JSON.stringify({ events: [] }), { status: 200, headers: { 'Content-Type': 'application/json' } }))
    }
    return Promise.reject(new Error(`unexpected path ${path}`))
  })
}

const block: EnvBlock = {
  stage: 'claim',
  kind: 'missing',
  detail: '缺少构建工具',
  conditions: [{ tool: 'go', required: '>= 1.22' }],
  recoverable: true,
  reverify: { action: 'env_reverify' },
}

describe('TicketDetail env block (#1027)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('renders the environment block card on the original ticket detail', async () => {
    vi.stubGlobal('fetch', mockFetch(block))
    render(<TicketDetail project="demo" issue="42" onClose={() => {}} onAsk={() => {}} />)
    await waitFor(() => expect(screen.getByTestId('env-block-card')).toBeTruthy(), { timeout: 5000 })
    expect(screen.getByTestId('env-block-card')).toHaveTextContent('缺少工具或依赖')
  })

  it('keeps the historical rendering unchanged when no env_block is projected', async () => {
    vi.stubGlobal('fetch', mockFetch(undefined))
    render(<TicketDetail project="demo" issue="42" onClose={() => {}} onAsk={() => {}} />)
    await waitFor(() => expect(screen.getByTestId('ticket-detail-status')).toBeTruthy(), { timeout: 5000 })
    expect(screen.queryByTestId('env-block-card')).toBeNull()
  })
})
