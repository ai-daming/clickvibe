import { vi } from 'vitest'
import { act, screen } from '@testing-library/react'
import type { ConvView, Item, ItemsResponse, ProjectsResponse } from '../api/types'

// Shared fetch mocking helpers for the workbench tests. jsdom has no
// EventSource by default, which exercises the polling fallback naturally;
// tests that need SSE stub it explicitly.

export function jsonResponse(body: unknown, status = 200, headers?: Record<string, string>): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  })
}

export function routeByPath(routes: Record<string, unknown>) {
  return vi.fn(async (path: string) => {
    const key = path.split('?')[0]
    if (!(key in routes)) throw new Error('unexpected fetch: ' + path)
    const v = routes[key]
    return jsonResponse(typeof v === 'function' ? (v as () => unknown)() : v)
  })
}

export function projectsResponse(modelEnabled = true): ProjectsResponse {
  return { projects: ['demo'], model_enabled: modelEnabled }
}

export function makeConv(patch: Partial<ConvView> = {}): ConvView {
  return {
    id: 'c1',
    kind: 'web',
    project: 'demo',
    messages: [],
    drafts: [],
    confirms: {},
    // #953: the server opt-in for continued discussion enables the main
    // composer; absent would mean the legacy no-talk-after-binding route.
    continued_discussion: true,
    updated_at: '2025-01-01T00:00:00Z',
    ...patch,
  }
}

export function makeItem(patch: Partial<Item> = {}): Item {
  return {
    project: 'demo',
    issue: { id: '42', title: '登录页记住我', body: '正文' },
    status: 'running',
    pr: { id: '', branch: '', head: '', base: '' },
    ...patch,
  }
}

export function itemsResponse(items: Item[]): ItemsResponse {
  return { items }
}

// Real Workspace initial-load synchronization. The load is a promise-only
// fixture chain — /api/projects + /api/status, then /api/conversations +
// /api/items, then the sidebar list render — with no timers on the path,
// so one async act flush settles every link of it inside React's act queue
// deterministically, no matter how loaded the host is. A wall-clock findBy,
// by contrast, can burn its 1s default budget under a full-suite run before
// the chain finishes (reproduced 8 failures under controlled CPU load;
// DOM snapshots showed the sidebar mounted with an empty list). After the
// flush, the synchronous getByRole below is the explicit fixture-ready
// barrier: a genuinely missing fixture fails fast here instead of after a
// timeout, and every business assertion stays unchanged.
export async function flushInitialLoad(): Promise<void> {
  await act(async () => {})
  return
}

export async function openFixtureButton(name: RegExp | string): Promise<HTMLElement> {
  await flushInitialLoad()
  return screen.getByRole('button', { name })
}
