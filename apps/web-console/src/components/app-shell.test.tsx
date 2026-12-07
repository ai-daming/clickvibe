import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY } from '@/api/node'
import { AppShell } from './app-shell'
import { NodeStatusCard } from './node-status-card'

vi.mock('@/stream/use-event-stream', () => ({
  useEventStream: () => ({ status: { state: 'live' }, reconnect: () => {} }),
}))

function seedNodeInfo(version: string) {
  const cache = new QueryClient()
  cache.setQueryData(NODE_INFO_KEY, {
    node_id: 'node-a',
    version,
    healthy: true,
    slots: { used: 2, capacity: 0 },
    active_runners: 3,
    unattached_runners: 4,
    draining: true,
    drain_mode: 'task',
    repos: [],
    backends: {},
  })
  return cache
}

describe('AppShell node controls', () => {
  it('displays slots, active runners, drain mode, and an alert for unattached runners', () => {
    const cache = seedNodeInfo('1')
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

describe('daemon version display', () => {
  it.each([
    { version: 'v1.0.0', expected: 'v1.0.0' },
    { version: 'V1.2.3-rc.1', expected: 'v1.2.3-rc.1' },
    { version: '1.2.3', expected: 'v1.2.3' },
    { version: 'dev', expected: 'dev' },
    { version: '  1.2.3  ', expected: 'v1.2.3' },
    { version: '  dev  ', expected: 'dev' },
    { version: '1', expected: 'v1' },
    { version: '1.2.3+build', expected: 'v1.2.3+build' },
    { version: '1.2.3-qa', expected: 'v1.2.3-qa' },
  ])('shows "$expected" for "$version" on every surface', ({ version, expected }) => {
    const html = renderToStaticMarkup(
      <QueryClientProvider client={seedNodeInfo(version)}>
        <MemoryRouter>
          <AppShell />
          <NodeStatusCard />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    const testIds = ['node-version', 'sidebar-node-version', 'desktop-node-version', 'mobile-node-version']
    for (const testId of testIds) {
      expect(html).toContain(`data-testid="${testId}">${expected}</span>`)
    }
  })
})
