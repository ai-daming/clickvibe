import assert from 'node:assert/strict'
import http from 'node:http'
import { mkdtempSync, writeFileSync, rmSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { after, before, describe, it } from 'node:test'
import { DatabaseSync } from 'node:sqlite'
import { DaemonProxy } from '../src/host/daemon-proxy.ts'
import { handleDaemonHttp } from '../src/host/daemon-http.ts'
import { checkLegacyWriteGuard, readLegacyHistory } from '../src/host/legacy-wishes.ts'
import type { DaemonSnapshot } from '../src/client/daemon-client.ts'

interface MockNodeOptions {
  nodeId: string
  token: string
  repos: string[]
  tasks: Array<Record<string, unknown>>
  taskById: Record<string, unknown>
  /** Exact URL prefix to strip before matching /api paths (path-mounted daemon). */
  mountPrefix?: string
}

interface MockNodeState {
  url: string
  server: http.Server
  sse: { lastEventId?: string; after?: string; closed: boolean }
  lastAuth?: string
  lastIdempotencyKey?: string
}

function closeServerBounded(server: http.Server, ms = 2000): Promise<void> {
  return new Promise((done) => {
    const timer = setTimeout(done, ms)
    server.close(() => {
      clearTimeout(timer)
      done()
    })
  })
}

function startMockNode(options: MockNodeOptions): Promise<MockNodeState> {
  const state: MockNodeState = {
    url: '',
    server: http.createServer(() => {}),
    sse: { closed: false },
  }
  const prefix = options.mountPrefix ?? ''
  state.server = http.createServer((req, res) => {
    const auth = req.headers.authorization
    state.lastAuth = auth
    if (auth !== `Bearer ${options.token}`) {
      res.writeHead(401, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }))
      return
    }
    const rawUrl = req.url ?? '/'
    const url = prefix && rawUrl.startsWith(prefix) ? rawUrl.slice(prefix.length) : rawUrl
    if (url === '/api/v1/node/info') {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(
        JSON.stringify({
          node_id: options.nodeId,
          version: 'test',
          healthy: true,
          repos: options.repos,
          slots: { used: 0, capacity: 2 },
        }),
      )
      return
    }
    if (url.startsWith('/api/v1/tasks') && !url.slice('/api/v1/tasks'.length).includes('/')) {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(
        JSON.stringify({
          tasks: options.tasks,
          intakes: [],
          attention: [],
          next_cursor: null,
          snapshot_revision: 1,
          stream_cursor: '5',
        }),
      )
      return
    }
    if (url.startsWith('/api/v1/tasks/') && (req.method ?? 'GET') === 'GET') {
      const id = decodeURIComponent(url.slice('/api/v1/tasks/'.length))
      if (id.endsWith(':flaky')) {
        res.writeHead(503, { 'content-type': 'application/json' })
        res.end(JSON.stringify({ error: { code: 'unavailable', message: 'node overloaded' } }))
        return
      }
      const task = options.taskById[id]
      if (!task) {
        res.writeHead(404, { 'content-type': 'application/json' })
        res.end(JSON.stringify({ error: { code: 'not_found', message: 'no such task' } }))
        return
      }
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify(task))
      return
    }
    if (url.includes('/reply') && req.method === 'POST') {
      state.lastIdempotencyKey =
        typeof req.headers['idempotency-key'] === 'string' ? req.headers['idempotency-key'] : undefined
      res.writeHead(200, { 'content-type': 'application/json', 'idempotent-replay': 'true' })
      res.end(JSON.stringify({ ok: true, replied: options.nodeId }))
      return
    }
    if (url.startsWith('/api/v1/events/stream')) {
      const parsed = new URL(url, 'http://mock')
      state.sse.lastEventId =
        typeof req.headers['last-event-id'] === 'string' ? req.headers['last-event-id'] : undefined
      state.sse.after = parsed.searchParams.get('after') ?? undefined
      res.writeHead(200, { 'content-type': 'text/event-stream' })
      res.write('id: 6\nevent: task.updated\ndata: {"revision": 2}\n\n')
      res.on('close', () => {
        state.sse.closed = true
      })
      return
    }
    res.writeHead(404, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { code: 'not_found', message: 'no route' } }))
  })
  return new Promise((resolve) => {
    state.server.listen(0, '127.0.0.1', () => {
      const addr = state.server.address() as { port: number }
      state.url = `http://127.0.0.1:${addr.port}`
      resolve(state)
    })
  })
}

function writeNodesConfig(home: string, yamlText: string): void {
  writeFileSync(path.join(home, 'daemon-nodes.yaml'), yamlText, 'utf8')
}

function createLegacyDb(home: string): void {
  const db = new DatabaseSync(path.join(home, 'state.sqlite'))
  db.exec(`
    CREATE TABLE wishes (id TEXT PRIMARY KEY, data TEXT, updated_at TEXT);
    CREATE TABLE wish_events (seq INTEGER PRIMARY KEY AUTOINCREMENT, wish_id TEXT, type TEXT, payload TEXT, created_at TEXT);
    CREATE TABLE stage_runs (id TEXT PRIMARY KEY, wish_id TEXT, status TEXT, data TEXT, started_at TEXT);
  `)
  const wish = {
    id: 'w-1',
    title: 'legacy wish',
    prompt: 'x',
    workspace: '/tmp',
    packId: 'p',
    source: { channel: 'github', ref: 'example/alpha#7' },
    status: 'executing',
    reviewVerdicts: [],
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-02T00:00:00Z',
  }
  db.prepare('INSERT INTO wishes (id, data, updated_at) VALUES (?, ?, ?)').run(
    wish.id,
    JSON.stringify(wish),
    wish.updatedAt,
  )
  const run = {
    id: 'r-1',
    wishId: 'w-1',
    stage: 'execute',
    role: 'executor',
    driver: 'pi',
    status: 'running',
    startedAt: '2026-01-02T01:00:00Z',
  }
  db.prepare('INSERT INTO stage_runs (id, wish_id, status, data, started_at) VALUES (?, ?, ?, ?, ?)').run(
    run.id,
    run.wishId,
    'running',
    JSON.stringify(run),
    run.startedAt,
  )
  db.close()
}

function startHostServer(proxy: DaemonProxy, home: string): Promise<{ url: string; close: () => Promise<void> }> {
  const server = http.createServer((req, res) => {
    void handleDaemonHttp(req, res, proxy, { homeDir: home })
  })
  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const addr = server.address() as { port: number }
      resolve({
        url: `http://127.0.0.1:${addr.port}`,
        close: () => closeServerBounded(server),
      })
    })
  })
}

async function postOp(
  hostUrl: string,
  body: Record<string, unknown>,
  headers?: Record<string, string>,
): Promise<{ status: number; json: Record<string, unknown>; replay?: string }> {
  const res = await fetch(`${hostUrl}/clickvibe/api/daemon/request`, {
    method: 'POST',
    headers: { 'content-type': 'application/json', ...headers },
    body: JSON.stringify(body),
  })
  const json = (await res.json()) as Record<string, unknown>
  return { status: res.status, json, replay: res.headers.get('idempotent-replay') ?? undefined }
}

const nodeATask = {
  node_id: 'node-a',
  local_id: 't-1',
  global_task_id: 'node-a:t-1',
  repo: 'example/alpha',
  status: 'running',
  issue: { owner: 'example', repo: 'alpha', number: 7 },
  updated_at: '2026-02-14T08:12:00Z',
}
const nodeBTask = {
  node_id: 'node-b',
  local_id: 't-1',
  global_task_id: 'node-b:t-1',
  repo: 'example/beta',
  status: 'running',
  updated_at: '2026-02-14T08:13:00Z',
}

describe('daemon multinode host', () => {
  let home = ''
  let nodeA: MockNodeState
  let nodeB: MockNodeState
  let host: { url: string; close: () => Promise<void> }
  let proxy: DaemonProxy

  before(async () => {
    home = mkdtempSync(path.join(tmpdir(), 'cv-daemon-test-'))
    nodeA = await startMockNode({
      nodeId: 'node-a',
      token: 'tok-a',
      repos: ['example/alpha'],
      tasks: [nodeATask],
      taskById: { 'node-a:t-1': nodeATask },
      mountPrefix: '/prefix',
    })
    nodeB = await startMockNode({
      nodeId: 'node-b',
      token: 'tok-b',
      repos: ['example/beta'],
      tasks: [nodeBTask],
      taskById: { 'node-b:t-1': nodeBTask },
    })
    writeNodesConfig(
      home,
      [
        'nodes:',
        '  - id: node-a',
        `    base_url: ${nodeA.url}/prefix`, // path-mounted daemon
        '    token: tok-a',
        '    declared_repos: ["example/alpha"]',
        '  - id: node-b',
        `    base_url: ${nodeB.url}`,
        '    token: tok-b',
        '    declared_repos: ["example/beta"]',
        '  - id: node-c',
        '    base_url: http://127.0.0.1:9', // never listening: offline
        '    token: tok-c',
        '    declared_repos: ["example/gamma"]',
      ].join('\n'),
    )
    createLegacyDb(home)
    proxy = new DaemonProxy(home)
    host = await startHostServer(proxy, home)
  })

  after(async () => {
    await host.close()
    await closeServerBounded(nodeA.server)
    await closeServerBounded(nodeB.server)
    rmSync(home, { recursive: true, force: true })
  })

  it('aggregates snapshots with globally unique task ids and offline node state', async () => {
    const res = await fetch(`${host.url}/clickvibe/api/daemon/snapshot`)
    const body = JSON.parse(await res.text()) as DaemonSnapshot & {
      nodes: Array<{ node_id: string; ok: boolean; stream_cursor?: string }>
    }
    assert.equal(res.status, 200)
    const byId = new Map(body.nodes.map((n) => [n.node_id, n]))
    assert.equal(byId.get('node-a')?.ok, true)
    assert.equal(byId.get('node-c')?.ok, false)
    const text = JSON.stringify(body)
    assert.ok(!text.includes('tok-a') && !text.includes('tok-b') && !text.includes('tok-c'), 'tokens must never leak')
    const globals = body.nodes.flatMap((n) => (n.tasks ?? []).map((t) => t.global_task_id))
    assert.ok(globals.includes('node-a:t-1') && globals.includes('node-b:t-1'))
    assert.equal(new Set(globals).size, globals.length, 'global ids must be unique across nodes sharing local ids')
    // Path-mounted daemon: node-a served the request behind /prefix.
    assert.equal(byId.get('node-a')?.stream_cursor, '5')
  })

  it('forwards a mutation to the authoritative task node, sends the key, and preserves Idempotent-Replay', async () => {
    const r = await postOp(host.url, {
      op: 'task_reply',
      global_task_id: 'node-b:t-1',
      repo_ref: 'example/beta',
      idempotency_key: 'key-1',
      payload: { text: 'hi' },
    })
    assert.equal(r.status, 200)
    assert.equal((r.json as { replied?: string }).replied, 'node-b')
    assert.equal(nodeB.lastIdempotencyKey, 'key-1', 'forwarded Idempotency-Key header')
    assert.equal(r.replay, 'true', 'upstream Idempotent-Replay must round-trip')
    assert.equal(nodeB.lastAuth, 'Bearer tok-b')
  })

  it('rejects unknown ops, malformed keys, and conflicting header/body keys', async () => {
    await Promise.all([
      postOp(host.url, { op: 'unknown_op_xyz' }).then((r) => {
        assert.equal(r.status, 400)
      }),
      postOp(host.url, { op: 'stats', idempotency_key: 'bad key with spaces' }).then((r) => {
        assert.equal(r.status, 400)
      }),
      postOp(host.url, { op: 'stats', idempotency_key: 'abc' }, { 'idempotency-key': 'xyz' }).then((r) => {
        assert.equal(r.status, 400)
      }),
    ])
  })

  it('maps upstream 5xx on task lookup to owner_unavailable and dispatches no write', async () => {
    const r = await postOp(host.url, {
      op: 'task_reply',
      global_task_id: 'node-a:flaky',
      repo_ref: 'example/alpha',
      payload: { text: 'x' },
    })
    assert.equal(r.status, 503)
    assert.equal((r.json as { error?: { code?: string } }).error?.code, 'owner_unavailable')
  })

  it('refuses mutations when the actual upstream task repo differs from the designated repo', async () => {
    const r = await postOp(host.url, {
      op: 'task_reply',
      global_task_id: 'node-a:t-1',
      repo_ref: 'example/other',
      payload: { text: 'x' },
    })
    assert.equal(r.status, 409)
    assert.equal((r.json as { error?: { code?: string } }).error?.code, 'repo_mismatch')
  })

  it('fails closed on online/offline ownership overlap, offline sole owner, and unknown ownership', async () => {
    // Overlap: offline node-c additionally declared for beta → ambiguous.
    writeNodesConfig(
      home,
      [
        'nodes:',
        '  - id: node-a',
        `    base_url: ${nodeA.url}/prefix`,
        '    token: tok-a',
        '    declared_repos: ["example/alpha"]',
        '  - id: node-b',
        `    base_url: ${nodeB.url}`,
        '    token: tok-b',
        '    declared_repos: ["example/beta"]',
        '  - id: node-c',
        '    base_url: http://127.0.0.1:9',
        '    token: tok-c',
        '    declared_repos: ["example/gamma", "example/beta"]',
      ].join('\n'),
    )
    const overlap = await postOp(host.url, {
      op: 'task_reply',
      global_task_id: 'node-b:t-1',
      repo_ref: 'example/beta',
      payload: {},
    })
    assert.equal(overlap.status, 409)
    assert.equal((overlap.json as { error?: { code?: string } }).error?.code, 'ambiguous_ownership')

    // Sole offline owner (gamma only on offline node-c) → 503, no fallback.
    const offline = await postOp(host.url, { op: 'repo_config_put', owner: 'example', repo: 'gamma', payload: {} })
    assert.equal(offline.status, 503)

    // Unclaimed repo → fail closed.
    const unknownRepo = await postOp(host.url, { op: 'repo_config_put', owner: 'example', repo: 'zeta', payload: {} })
    assert.equal(unknownRepo.status, 503)
  })

  it('blocks writes on legacy in-flight GitHub repos and keeps legacy reads isolated', () => {
    const guard = checkLegacyWriteGuard('example/alpha', home)
    assert.equal(guard.status, 'blocked')
    const history = readLegacyHistory(home)
    assert.equal(history.ok, true)
    assert.equal(history.wishes?.[0]?.potentially_in_flight, true)
  })

  it('treats missing legacy DB as safe and never creates it via read paths', () => {
    const emptyHome = mkdtempSync(path.join(tmpdir(), 'cv-daemon-empty-'))
    try {
      const guard = checkLegacyWriteGuard('example/alpha', emptyHome)
      assert.equal(guard.status, 'safe')
      assert.equal(readLegacyHistory(emptyHome).ok, false)
      assert.equal(existsSync(path.join(emptyHome, 'state.sqlite')), false)
    } finally {
      rmSync(emptyHome, { recursive: true, force: true })
    }
  })

  it('proxies SSE with Last-Event-ID precedence and cancels upstream on disconnect', async () => {
    const res = await fetch(`${host.url}/clickvibe/api/daemon/events?node=node-a&after=3`, {
      headers: { 'last-event-id': '9' },
    })
    assert.equal(res.status, 200)
    const reader = res.body?.getReader()
    try {
      assert.ok(reader)
      const first = await reader.read()
      assert.ok(new TextDecoder().decode(first.value ?? new Uint8Array()).includes('task.updated'))
      assert.equal(nodeA.sse.lastEventId, '9', 'Last-Event-ID header must win over after query')
    } finally {
      await reader?.cancel().catch(() => {})
    }
    // Give the host a beat to propagate the downstream close upstream.
    await new Promise((resolve) => setTimeout(resolve, 100))
    assert.ok(nodeA.sse.closed, 'upstream must be cancelled when downstream disconnects')
  })
})
