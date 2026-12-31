import { transferableAbortController } from 'node:util'
import { createServer, type IncomingMessage, type ServerResponse } from 'node:http'
import type { AddressInfo } from 'node:net'
import { afterAll, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import Workspace from '../src/components/Workspace'
import { makeConv } from '../src/test/helpers'
import type { Item } from '../src/api/types'

// Acceptance evidence for #1136 (workbench scoped to the sidebar's current
// project) driven over real local HTTP: a Node loopback http server hosts
// the /api read routes, and the normal Workspace entry issues its requests
// through the product's real apiGet/fetch path. The stubbed fetch only
// prefixes the loopback origin and bridges jsdom abort signals — it never
// fakes a response. The fixture replaces only the Server's data plane
// (projects/status/items/conversations payloads and their failure and
// latency behaviour); request classification, JSON parsing, error wording
// and all UI state remain the production code paths.
//
// Scenarios:
//   1. initial load: only the current project is fetched (server-side
//      request log as the fact), demo rows render;
//   2. conversations: success snapshot → real 500 refresh → last valid
//      sessions kept behind the bounded error → real 200 retry recovers;
//   3. items: success snapshot → real 500 refresh → rows kept → retry;
//   4. project switch: demo's conversations/status responses fail and
//      demo's items response is held at the HTTP boundary by an explicit
//      gate (received → released → delivered); while beta's held read is
//      still pending, all three demo error families and demo rows are
//      gone, and the demo payload released only after the switch is
//      proven to arrive over HTTP without leaking into beta's workbench.

interface ItemPayload { items: Item[] }

const item = (project: string, id: string, patch: Partial<Item> = {}): Item => ({
  project,
  issue: { id, title: `${project} 工单 ${id}`, body: '' },
  status: 'running',
  ...patch,
} as Item)

const demoItems: ItemPayload = { items: [item('demo', '42'), item('demo', '43', { status: 'approval' })] }
const convsPayload = () => ({
  conversations: [
    makeConv({ id: 'c-demo', project: 'demo', messages: [{ id: 'm1', role: 'user', text: '帮我做一个登录页。', at: '' }] }),
    makeConv({ id: 'c-beta', project: 'beta' }),
  ],
})
const statusPayload = () => ({
  projects: [{ name: 'demo', base: 'dev', queue: [{ issue: '42', stage: 'verify', drifts: 0 }] }],
  runners: [],
  teams: [],
  channels: { intake: { state: 'connected' }, feishu: { state: 'connected' } },
  audit_preservation: { pending: 0, complete: true },
})

// Mutable fixture state each scenario arranges before acting.
const state = {
  failConvs: false,
  failItems: false,
  failStatus: false,
  holdItems: false,
}

const requests: { path: string; status: number }[] = []
// Responses the browser-side fetch stub has fully received (HTTP fact of
// arrival on the client), in completion order.
const received: { path: string; status: number }[] = []
// Explicit request gates: armed /api/items reads wait here until a
// scenario releases them — no timer-based guessing. Each gate is
// one-shot: release() is idempotent and marks the release fact.
const itemGates: { project: string; sent: boolean; release: () => void }[] = []

const server = createServer((req: IncomingMessage, res: ServerResponse) => {
  const path = req.url ?? ''
  const reply = (status: number, body: unknown) => {
    requests.push({ path, status })
    res.writeHead(status, { 'content-type': 'application/json' })
    res.end(JSON.stringify(body))
  }
  const base = path.split('?')[0]
  const project = new URLSearchParams(path.split('?')[1] ?? '').get('project') ?? ''
  const respond = () => {
    if (base === '/api/projects') return reply(200, { projects: ['demo', 'beta'], model_enabled: true })
    if (base === '/api/conversations') {
      if (state.failConvs) return reply(500, { error: 'conversations unavailable' })
      return reply(200, convsPayload())
    }
    if (base === '/api/status') {
      if (state.failStatus) return reply(500, { error: 'status unavailable' })
      return reply(200, statusPayload())
    }
    if (base === '/api/items') {
      if (state.failItems) return reply(500, { error: 'items unavailable' })
      if (state.holdItems) {
        const gate: { project: string; sent: boolean; release: () => void } = {
          project,
          sent: false,
          release: () => {
            if (gate.sent) return
            gate.sent = true
            reply(200, project === 'beta' ? { items: [] } : demoItems)
          },
        }
        itemGates.push(gate)
        return
      }
      return reply(200, project === 'beta' ? { items: [] } : demoItems)
    }
    return reply(404, { error: 'fixture: unexpected route ' + base })
  }
  respond()
})
const origin = await new Promise<string>((resolve, reject) => {
  server.once('error', reject)
  server.listen(0, '127.0.0.1', () => resolve(`http://127.0.0.1:${(server.address() as AddressInfo).port}`))
})

afterAll(() => {
  server.close()
  vi.unstubAllGlobals()
})

// Pure origin prefix + jsdom→undici abort bridge; everything else —
// status codes, headers, JSON bodies — is the real HTTP exchange, and
// non-ok responses reach the product's real error classification.
const realFetch = globalThis.fetch
vi.stubGlobal('fetch', async (path: string, init: RequestInit = {}) => {
  // jsdom's AbortController/Signal are cross-realm for undici: bridge the
  // product's timeout signal onto a native controller (same bridge the
  // #953 live harness uses).
  const controller = transferableAbortController()
  init.signal?.addEventListener('abort', () => controller.abort(init.signal?.reason), { once: true })
  const res = await realFetch(origin + path, { ...init, signal: controller.signal })
  received.push({ path, status: res.status })
  return res
})

const releaseItemGate = (project: string) => {
  const gates = itemGates.filter((g) => g.project === project && !g.sent)
  expect(gates.length).toBeGreaterThan(0)
  for (const gate of gates) gate.release()
  return gates.length
}

async function openWorkbench() {
  render(<Workspace />)
  await waitFor(() => expect(screen.getByRole('button', { name: '工作台' })).toBeTruthy())
  fireEvent.click(screen.getByRole('button', { name: '工作台' }))
  await waitFor(() => expect(screen.getByTestId('workbench-home')).toBeTruthy())
}

it('loads the current project only, and keeps snapshot/retry contracts over real HTTP', async () => {
  requests.length = 0
  await openWorkbench()
  await waitFor(() => expect(screen.getByText('demo 工单 42')).toBeTruthy())
  // Server-side fact: every /api/items request targeted demo only.
  const itemRequests = requests.filter((r) => r.path.startsWith('/api/items?'))
  expect(itemRequests.length).toBeGreaterThan(0)
  for (const r of itemRequests) {
    expect(r.status).toBe(200)
    expect(r.path).toContain('project=demo')
    expect(r.path).not.toContain('project=beta')
  }

  // Conversations: snapshot → real 500 → sessions kept → real 200 retry.
  fireEvent.click(screen.getByTestId('workbench-area-intake'))
  await waitFor(() => expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy())
  state.failConvs = true
  fireEvent.click(screen.getByTestId('workbench-area-issues'))
  fireEvent.click(screen.getByRole('button', { name: '刷新' }))
  fireEvent.click(screen.getByTestId('workbench-area-intake'))
  const convsError = await screen.findByTestId('workbench-convs-error')
  expect(convsError.textContent).toContain('上次结果')
  expect(requests.some((r) => r.path === '/api/conversations' && r.status === 500)).toBe(true)
  expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy()
  state.failConvs = false
  fireEvent.click(screen.getByText('重试'))
  await waitFor(() => expect(screen.queryByTestId('workbench-convs-error')).toBeNull())
  expect(requests.filter((r) => r.path === '/api/conversations').at(-1)?.status).toBe(200)
  expect(screen.getByTestId('workbench-session-c-demo')).toBeTruthy()

  // Items: rows kept behind the bounded error, then recovered by retry.
  state.failItems = true
  fireEvent.click(screen.getByTestId('workbench-area-issues'))
  fireEvent.click(screen.getByRole('button', { name: '刷新' }))
  const itemsError = await screen.findByTestId('workbench-items-error')
  expect(itemsError.textContent).toContain('上次结果')
  expect(screen.getByText('demo 工单 42')).toBeTruthy()
  expect(requests.some((r) => r.path.startsWith('/api/items?') && r.status === 500)).toBe(true)
  state.failItems = false
  fireEvent.click(screen.getByText('重试'))
  await waitFor(() => expect(screen.queryByTestId('workbench-items-error')).toBeNull())
  expect(screen.getByText('demo 工单 42')).toBeTruthy()
})

it('a project switch: the held demo response released only after the switch arrives over HTTP and lands nowhere', async () => {
  // Demo's conversations/status responses fail fast; demo's items read is
  // held at the HTTP boundary by an explicit gate. Beta's reads are held
  // by the same gate after the switch — released only when chosen below.
  requests.length = 0
  received.length = 0
  state.failConvs = true
  state.failStatus = true
  state.holdItems = true
  render(<Workspace />)
  await waitFor(() => expect(screen.getByRole('button', { name: '工作台' })).toBeTruthy())
  fireEvent.click(screen.getByRole('button', { name: '工作台' }))
  await waitFor(() => expect(screen.getByTestId('workbench-home')).toBeTruthy())
  // Server-side fact: demo's items request was received and is still held
  // (never replied), so demo rows cannot be on screen yet.
  const demoItemRequest = requests.filter((r) => r.path.startsWith('/api/items?') && r.path.includes('project=demo'))
  expect(demoItemRequest.length).toBe(0)
  await waitFor(() => expect(itemGates.filter((g) => g.project === 'demo').length).toBeGreaterThan(0))
  expect(screen.queryByText('demo 工单 42')).toBeNull()
  // The old failing families are visible before the switch: conversations
  // in the intake area, status on the issues area's queue view.
  fireEvent.click(screen.getByTestId('workbench-area-intake'))
  await waitFor(() => expect(screen.getByTestId('workbench-convs-error')).toBeTruthy())
  fireEvent.click(screen.getByTestId('workbench-area-issues'))
  fireEvent.click(screen.getByTestId('workbench-view-queue'))
  await waitFor(() => expect(screen.getByTestId('workbench-status-error')).toBeTruthy())

  // Switch to beta while demo's items read is still held; beta's own items
  // read is received and held pending too.
  const receivedBeforeSwitch = received.length
  state.failConvs = false
  state.failStatus = false
  const picker = screen.getByRole('combobox', { name: '选择项目' }) as HTMLSelectElement
  fireEvent.change(picker, { target: { value: 'beta' } })
  await waitFor(() => expect(screen.getByText('当前项目：beta')).toBeTruthy())
  await waitFor(() => expect(itemGates.filter((g) => g.project === 'beta' && !g.sent).length).toBeGreaterThan(0))
  expect(screen.queryByTestId('workbench-status-error')).toBeNull()
  expect(screen.queryByText('demo 工单 42')).toBeNull()
  // Intake of the fresh mount: no old error, no old session.
  fireEvent.click(screen.getByTestId('workbench-area-intake'))
  expect(screen.queryByTestId('workbench-convs-error')).toBeNull()
  expect(screen.queryByTestId('workbench-session-c-demo')).toBeNull()

  // Only NOW release the old demo items gate: the real HTTP response with
  // demo rows leaves the server after the switch, and the client-side
  // received log proves it truly arrived over HTTP afterwards.
  releaseItemGate('demo')
  await waitFor(() =>
    expect(
      received
        .slice(receivedBeforeSwitch)
        .some((r) => r.path.startsWith('/api/items?') && r.path.includes('project=demo') && r.status === 200),
    ).toBe(true),
  )
  // The post-switch demo delivery landed nowhere in beta's workbench.
  expect(screen.queryByText('demo 工单 42')).toBeNull()
  expect(screen.queryByTestId('workbench-items-error')).toBeNull()
  expect(screen.queryByTestId('workbench-convs-error')).toBeNull()
  fireEvent.click(screen.getByTestId('workbench-area-issues'))
  fireEvent.click(screen.getByTestId('workbench-view-queue'))
  expect(screen.queryByTestId('workbench-status-error')).toBeNull()

  // Positive control: release beta's own held read; its empty state is
  // what renders on the list view, and its delivery is on the same log.
  fireEvent.click(screen.getByTestId('workbench-view-list'))
  releaseItemGate('beta')
  await waitFor(() => expect(screen.getByText('当前项目暂无开放工单')).toBeTruthy())
  expect(
    received.slice(receivedBeforeSwitch).some((r) => r.path.startsWith('/api/items?') && r.path.includes('project=beta')),
  ).toBe(true)
  expect(screen.queryByText('demo 工单 42')).toBeNull()
  state.holdItems = false
}, 20_000)
