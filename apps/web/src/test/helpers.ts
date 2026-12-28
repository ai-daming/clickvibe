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

// The Workspace initial load is a promise-only fixture chain (projects +
// status, then conversations + items, then the sidebar list render) with no
// timers on the path, so one async act flush settles it deterministically
// inside React's act queue, independent of host load; the synchronous
// getByRole that follows acts as the fixture-ready barrier.
export async function flushInitialLoad(): Promise<void> {
  await act(async () => {})
}

export async function openFixtureButton(name: RegExp | string): Promise<HTMLElement> {
  await flushInitialLoad()
  return screen.getByRole('button', { name })
}
