import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY } from '@/api/node'
import { AppShell } from './app-shell'

vi.mock('@/stream/use-event-stream', () => ({
  useEventStream: () => ({ status: { state: 'live' }, reconnect: () => {} }),
}))

describe('AppShell node controls', () => {
  it('displays slots, active runners, drain mode, and an alert for unattached runners', () => {
    const cache = new QueryClient()
    cache.setQueryData(NODE_INFO_KEY, {
      node_id: 'node-a',
      version: '1',
      healthy: true,
      slots: { used: 2, capacity: 0 },
      active_runners: 3,
      unattached_runners: 4,
      draining: true,
      drain_mode: 'task',
      repos: [],
      backends: {},
    })
    const html = renderToStaticMarkup(
      <QueryClientProvider client={cache}>
        <MemoryRouter>
          <AppShell />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(html).toContain('data-testid="node-toolbar"')
    expect(html).toContain('data-testid="header-node-status"')
    expect(html).toContain('2/0 slots')
    expect(html).toContain('3 active runners')
    expect(html).toContain('Draining (task)')
    expect(html).toMatch(/role="alert" data-testid="node-unattached-alert"[^>]*>.*4 unattached runners/)
    expect(html).toContain('data-testid="node-undrain"')
    expect(html).toContain('data-testid="node-more-actions"')
    expect(html).not.toContain('node-hard-stop-confirm')
  })
})
