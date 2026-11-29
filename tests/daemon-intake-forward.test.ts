import assert from 'node:assert/strict'
import http from 'node:http'
import { mkdtempSync, writeFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { after, before, beforeEach, describe, it } from 'node:test'
import { DaemonProxy } from '../src/host/daemon-proxy.ts'
import { handleDaemonHttp } from '../src/host/daemon-http.ts'

interface MockNodeState {
  url: string
  server: http.Server
  lastTasksQuery: URLSearchParams | undefined
  lastIdempotencyKey: string | undefined
  lastIntakePath: string | undefined
  lastIntakeBody: string | undefined
  intakeSummary: Record<string, unknown>
}

const BASE_SUMMARY: Record<string, unknown> = {
  id: '7',
  channel: 'dsh',
  repo: 'example/alpha',
  status: 'promoted',
  dsh_session_id: 'sess-real',
  created_at: '2026-02-14T08:00:00Z',
}

/** Mock owner node: serves the exact intake_id lookup and intake routes. */
function startMockNode(): Promise<MockNodeState> {
  const state: MockNodeState = {
    url: '',
    server: http.createServer(() => {}),
    lastTasksQuery: undefined,
    lastIdempotencyKey: undefined,
    lastIntakePath: undefined,
    lastIntakeBody: undefined,
    intakeSummary: { ...BASE_SUMMARY },
  }
  state.server = http.createServer(async (req, res) => {
    if (req.headers.authorization !== 'Bearer tok-a') {
      res.writeHead(401, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }))
      return
    }
    const url = new URL(req.url ?? '/', 'http://mock')
    if (url.pathname === '/api/v1/node/info') {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(
        JSON.stringify({
          node_id: 'node-a',
          version: 'test',
          healthy: true,
          repos: ['example/alpha', 'example/beta'],
          slots: { used: 0, capacity: 2 },
        }),
      )
      return
    }
    if (url.pathname === '/api/v1/tasks') {
      state.lastTasksQuery = url.searchParams
      const intakeId = url.searchParams.get('intake_id')
      const repo = url.searchParams.get('repo')
      // Mirror the real server contract: only the exact (repo, intake) record.
      const intakes = intakeId === '7' && repo === 'example/alpha' ? [state.intakeSummary] : []
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(
        JSON.stringify({
          tasks: [],
          intakes,
          attention: [],
          next_cursor: null,
          snapshot_revision: 1,
          stream_cursor: '1',
        }),
      )
      return
    }
    if (url.pathname.startsWith('/api/v1/intakes/') && req.method === 'POST') {
      state.lastIntakePath = url.pathname
      state.lastIdempotencyKey =
        typeof req.headers['idempotency-key'] === 'string' ? req.headers['idempotency-key'] : undefined
      const chunks: Buffer[] = []
      for await (const chunk of req) chunks.push(chunk as Buffer)
      state.lastIntakeBody = Buffer.concat(chunks).toString('utf8')
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ ok: true }))
      return
    }
    res.writeHead(404, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { code: 'not_found', message: 'no route' } }))
  })
  return new Promise((resolve) => {
    state.server.listen(0, '127.0.0.1', () => {
      state.url = `http://127.0.0.1:${(state.server.address() as { port: number }).port}`
      resolve(state)
    })
  })
}

describe('host intake forwarding (exact ownership lookup)', () => {
  let home = ''
  let node: MockNodeState
  let host: { url: string; close: () => Promise<void> }
  let proxy: DaemonProxy

  before(async () => {
    home = mkdtempSync(path.join(tmpdir(), 'cv-intake-test-'))
    node = await startMockNode()
    writeFileSync(
      path.join(home, 'daemon-nodes.yaml'),
      [
        'nodes:',
        '  - id: node-a',
        `    base_url: ${node.url}`,
        '    token: tok-a',
        '    declared_repos: ["example/alpha", "example/beta"]',
      ].join('\n'),
      'utf8',
    )
    proxy = new DaemonProxy(home)
    const server = http.createServer((req, res) => {
      void handleDaemonHttp(req, res, proxy, { homeDir: home })
    })
    await new Promise<void>((resolve) => {
      server.listen(0, '127.0.0.1', () => resolve())
    })
    const port = (server.address() as { port: number }).port
    host = {
      url: `http://127.0.0.1:${port}`,
      close: () => new Promise((done) => server.close(() => done())),
    }
  })

  beforeEach(() => {
    node.lastTasksQuery = undefined
    node.lastIdempotencyKey = undefined
    node.lastIntakePath = undefined
    node.lastIntakeBody = undefined
    node.intakeSummary = { ...BASE_SUMMARY }
  })

  after(async () => {
    await host.close()
    await new Promise((done) => node.server.close(done))
    rmSync(home, { recursive: true, force: true })
  })

  async function postOp(body: Record<string, unknown>, key?: string) {
    const res = await fetch(`${host.url}/clickvibe/api/daemon/request`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', ...(key ? { 'idempotency-key': key } : {}) },
      body: JSON.stringify(body),
    })
    return { status: res.status, json: (await res.json()) as Record<string, unknown> }
  }

  it('authorizes a frozen (promoted) intake via the exact intake_id+repo lookup and forwards Promote with the key', async () => {
    const r = await postOp(
      {
        op: 'intake_promote',
        owner: 'example',
        repo: 'alpha',
        intake_id: '7',
        idempotency_key: 'promote-key-1',
        payload: { title: 'feat: retry after 202' },
      },
      'promote-key-1',
    )
    assert.equal(r.status, 200)
    assert.equal(node.lastTasksQuery?.get('intake_id'), '7', 'exact intake lookup, not list scan')
    assert.equal(node.lastTasksQuery?.get('repo'), 'example/alpha')
    assert.equal(node.lastIntakePath, '/api/v1/intakes/7/promote')
    assert.equal(node.lastIdempotencyKey, 'promote-key-1', 'forwarded Idempotency-Key header')
  })

  it('accepts a legacy caller without dsh_session_id against a real row that has one', async () => {
    node.intakeSummary = { ...BASE_SUMMARY, status: 'collecting' }
    const r = await postOp({
      op: 'intake_messages',
      repo_ref: 'example/alpha',
      intake_id: '7',
      payload: { author: 'alice', text: '补充' },
    })
    assert.equal(r.status, 200)
    assert.equal(node.lastIntakePath, '/api/v1/intakes/7/messages')
  })

  it('forwards messages with the idempotency key when the supplied session matches, and never forwards the session', async () => {
    node.intakeSummary = { ...BASE_SUMMARY, status: 'collecting' }
    const r = await postOp(
      {
        op: 'intake_messages',
        repo_ref: 'example/alpha',
        intake_id: '7',
        dsh_session_id: 'sess-real',
        idempotency_key: 'msg-key-1',
        payload: { author: 'alice', text: '补充' },
      },
      'msg-key-1',
    )
    assert.equal(r.status, 200)
    assert.equal(node.lastIntakePath, '/api/v1/intakes/7/messages')
    assert.equal(node.lastIdempotencyKey, 'msg-key-1')
    assert.equal(node.lastIntakeBody?.includes('sess-real'), false, 'session check is host-side only')
  })

  it('fails closed with 404 on upstream garbage despite filters (wrong repo/channel/session), zero writes', async () => {
    // Upstream ignores the repo query and returns a summary of another repo.
    node.intakeSummary = { ...BASE_SUMMARY, status: 'collecting', repo: 'example/other' }
    const wrongRepo = await postOp({
      op: 'intake_messages',
      repo_ref: 'example/alpha',
      intake_id: '7',
      payload: { author: 'a', text: 'x' },
    })
    assert.equal(wrongRepo.status, 404)
    // Non-DSH channel: these daemon actions only accept DSH intakes.
    node.intakeSummary = { ...BASE_SUMMARY, status: 'collecting', channel: 'feishu' }
    const feishu = await postOp({
      op: 'intake_promote',
      repo_ref: 'example/alpha',
      intake_id: '7',
      payload: { title: 'x' },
    })
    assert.equal(feishu.status, 404)
    // Session mismatch against the matched summary.
    const mismatch = await postOp({
      op: 'intake_promote',
      repo_ref: 'example/alpha',
      intake_id: '7',
      dsh_session_id: 'sess-9',
      payload: { title: 'x' },
    })
    assert.equal(mismatch.status, 404)
    assert.equal(node.lastIntakePath, undefined)
    assert.equal(node.lastIdempotencyKey, undefined)
  })

  it('refuses a malformed or out-of-range intake_id before any upstream call', async () => {
    for (const bad of ['../escape', '0', '12x', '9223372036854775808', '9'.repeat(20)]) {
      const r = await postOp({
        op: 'intake_promote',
        repo_ref: 'example/alpha',
        intake_id: bad,
        payload: { title: 'x' },
      })
      assert.equal(r.status, 400, bad)
      assert.equal((r.json as { error?: { code?: string } }).error?.code, 'invalid_request')
    }
    assert.equal(node.lastTasksQuery, undefined)
    // The 19-digit SQLite INTEGER maximum is a valid id and reaches the lookup.
    const max = await postOp({
      op: 'intake_promote',
      repo_ref: 'example/alpha',
      intake_id: '9223372036854775807',
      payload: { title: 'x' },
    })
    assert.equal(max.status, 404) // mock only knows intake 7; lookup did run
    assert.equal(node.lastTasksQuery?.get('intake_id'), '9223372036854775807')
    assert.equal(node.lastIntakePath, undefined)
  })

  it('refuses message append on a frozen/final intake with 409, without forwarding', async () => {
    node.intakeSummary = { ...BASE_SUMMARY, status: 'promoting' }
    const r = await postOp({
      op: 'intake_messages',
      repo_ref: 'example/alpha',
      intake_id: '7',
      payload: { author: 'alice', text: 'late' },
    })
    assert.equal(r.status, 409)
    assert.equal((r.json as { error?: { code?: string } }).error?.code, 'invalid_state')
    assert.equal(node.lastIntakePath, undefined)
  })

  it('returns 404 for an unknown intake or a repo mismatch, never forwarding', async () => {
    node.intakeSummary = { ...BASE_SUMMARY, status: 'collecting' }
    const missing = await postOp({
      op: 'intake_messages',
      repo_ref: 'example/alpha',
      intake_id: '99',
      payload: { author: 'a', text: 'x' },
    })
    assert.equal(missing.status, 404)
    assert.equal((missing.json as { error?: { code?: string } }).error?.code, 'not_found')
    const mismatch = await postOp({
      op: 'intake_promote',
      repo_ref: 'example/beta',
      intake_id: '7',
      payload: { title: 'x' },
    })
    assert.equal(mismatch.status, 404) // ownership fails closed; no other-repo leak
    assert.equal(node.lastIntakePath, undefined)
  })
})
