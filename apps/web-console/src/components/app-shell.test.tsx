import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { MemoryRouter } from 'react-router'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { NODE_INFO_KEY } from '@/api/node'
import { useSessionStore } from '@/session/store'
import { AppShell } from './app-shell'
import { NodeStatusCard } from './node-status-card'

vi.mock('@/stream/use-event-stream', () => ({
  useEventStream: () => ({ status: { state: 'live' }, reconnect: () => {} }),
}))

const initial = useSessionStore.getInitialState()
const originalSession = { ...initial }
afterEach(() => {
  Object.assign(initial, originalSession)
})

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

it('keeps desktop and mobile account access alongside the cockpit navigation', () => {
  Object.assign(initial, {
    phase: 'ready',
    user: { id: 1, username: 'admin', role: 'admin' },
    accountNotice: { kind: 'error', message: 'Sign out failed. Check the session status before trying again.' },
  })
  const html = renderToStaticMarkup(
    <QueryClientProvider client={seedNodeInfo('1')}>
      <MemoryRouter>
        <AppShell />
      </MemoryRouter>
    </QueryClientProvider>,
  )
  for (const id of ['account-menu', 'account-menu-mobile', 'sidebar-nav', 'bottom-tabs', 'theme-select-sidebar']) {
    expect(html).toContain(`data-testid="${id}"`)
  }
  expect(html.match(/href="\/maintenance"/g)).toHaveLength(2)
  expect(html).toContain('aria-label="Maintenance Playbooks"')
  expect(html).toContain('data-testid="account-notice"')
  expect(html).toContain('Sign out failed.')
})

it('adds the board entry to the sidebar and the six-tab mobile bar', () => {
  const html = renderToStaticMarkup(
    <QueryClientProvider client={seedNodeInfo('1')}>
      <MemoryRouter>
        <AppShell />
      </MemoryRouter>
    </QueryClientProvider>,
  )
  // The read-only board (issue #484) is reachable from both navigation
  // surfaces without dropping an existing destination.
  expect(html.match(/href="\/board"/g)).toHaveLength(2)
  expect(html.match(/留言板/g)).toHaveLength(2)
  const tabs = html.match(/data-testid="bottom-tabs"[\s\S]*?<\/nav>/)?.[0] ?? ''
  expect(tabs).toContain('grid-cols-6')
  for (const to of ['/tasks', '/intakes', '/board', '/attention', '/settings', '/stats']) {
    expect(tabs).toContain(`href="${to}"`)
  }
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
