import assert from 'node:assert/strict'
import type { IncomingMessage, ServerResponse } from 'node:http'
import http from 'node:http'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { after, before, describe, it } from 'node:test'
import YAML from 'yaml'
import { handleDaemonHttp } from '../src/host/daemon-http.ts'
import { DaemonProxy } from '../src/host/daemon-proxy.ts'

/**
 * #196 host repo_config op regressions: raw `overrides` round-trip (actual
 * raw GET shape, e.g. a single thinking-only entry), expected-node/endpoint
 * pinning (no cross-node/cross-endpoint replay), old-caller `payload ?? {}`
 * behavior, exact PUT forwarding (the daemon parse_upsert is the strict
 * validator — the host does not duplicate it), If-Match forwarding and ETag
 * relay for two-tab optimistic concurrency, and no token echo.
 */

const ETAG = `"${'a'.repeat(64)}"`

let home: string
let server: http.Server

const RAW_GET = {
  role_models: {
    intake: { backend: 'pi', model: 'pi-1-large', thinking: 'high', source: 'repo' },
    orchestrator: { backend: 'codex', model: 'gpt-5.1-codex', thinking: 'medium', source: 'node' },
    worker: { thinking: 'low', source: 'global' },
    reviewer: { backend: 'claude', model: 'claude-sonnet-4-5', thinking: 'high', source: 'repo' },
  },
  merge_policy: 'auto-if-green',
  auto_discovery: { enabled: true, poll_seconds: 60 },
  concurrency: { slots: 4 },
  // Raw repo-tier partial fields: single-field override incl. absence semantics.
  overrides: {
    role_models: { intake: { thinking: 'high' }, worker: { backend: 'codex', model: '' } },
    auto_discovery: { enabled: true, poll_seconds: 60 },
  },
}

let lastPutPayload: unknown
let lastIfMatch: string | undefined

function mockReq(method: string, urlPath: string, body?: unknown): IncomingMessage {
  const chunks = body === undefined ? [] : [Buffer.from(JSON.stringify(body))]
  return {
    method,
    url: urlPath,
    headers: {},
    [Symbol.asyncIterator]: async function* () {
      yield* chunks
    },
  } as unknown as IncomingMessage
}

function mockRes(): {
  res: ServerResponse
  captured: Promise<{ status: number; body: Record<string, unknown>; headers: Record<string, string> }>
} {
  let resolve!: (r: { status: number; body: Record<string, unknown>; headers: Record<string, string> }) => void
  const captured = new Promise<{ status: number; body: Record<string, unknown>; headers: Record<string, string> }>(
    (r) => {
      resolve = r
    },
  )
  let status = 0
  let headers: Record<string, string> = {}
  const res = {
    writableEnded: false,
    writeHead(s: number, h?: Record<string, string>) {
      status = s
      headers = h ?? {}
    },
    end(payload?: string) {
      res.writableEnded = true
      resolve({ status, body: payload ? (JSON.parse(payload) as Record<string, unknown>) : {}, headers })
    },
  } as unknown as ServerResponse
  return { res, captured }
}

async function requestOp(body: Record<string, unknown>): Promise<{
  status: number
  body: Record<string, unknown>
  headers: Record<string, string>
}> {
  const proxy = new DaemonProxy(home)
  const { res, captured } = mockRes()
  await handleDaemonHttp(mockReq('POST', '/clickvibe/api/daemon/request', body), res, proxy)
  return captured
}

before(async () => {
  home = mkdtempSync(path.join(tmpdir(), 'cv-repoconfig-'))
  server = http.createServer((req, res) => {
    const auth = req.headers.authorization
    if (req.url === '/api/v1/node/info') {
      res.writeHead(200, { 'content-type': 'application/json' })
      res.end(JSON.stringify({ node_id: 'cfg-node', healthy: true, repos: ['clickvibe/fusion'] }))
      return
    }
    if (auth !== 'Bearer node-secret') {
      res.writeHead(401)
      res.end(JSON.stringify({ error: { code: 'unauthorized', message: 'bad token' } }))
      return
    }
    if (req.url === '/api/v1/repos/clickvibe/fusion/config') {
      if ((req.method ?? '') === 'PUT') {
        lastIfMatch = req.headers['if-match']
        const chunks: Buffer[] = []
        req.on('data', (c) => chunks.push(c as Buffer))
        req.on('end', () => {
          lastPutPayload = JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')
          if (lastIfMatch !== undefined && lastIfMatch !== ETAG) {
            res.writeHead(412, { 'content-type': 'application/json' })
            res.end(JSON.stringify({ error: { code: 'conflict', message: 'stale document' } }))
            return
          }
          res.writeHead(200, { 'content-type': 'application/json', etag: ETAG })
          res.end(JSON.stringify({ ...RAW_GET, merge_policy: 'manual' }))
        })
        return
      }
      res.writeHead(200, { 'content-type': 'application/json', etag: ETAG })
      res.end(JSON.stringify(RAW_GET))
      return
    }
    res.writeHead(404)
    res.end('{}')
  })
  await new Promise<void>((done) => server.listen(0, '127.0.0.1', done))
  const addr = server.address() as { port: number }
  writeFileSync(
    path.join(home, 'daemon-nodes.yaml'),
    YAML.stringify({
      nodes: [{ id: 'cfg-node', name: 'Cfg', base_url: `http://127.0.0.1:${addr.port}`, token: 'node-secret' }],
    }),
  )
})

after(async () => {
  await new Promise<void>((done) => server.close(() => done()))
  rmSync(home, { recursive: true, force: true })
})

describe('repo_config host op: pinning, raw overrides, ETag relay (#196)', () => {
  it('GET round-trips the actual raw overrides document and relays the ETag from the same pinned read', async () => {
    const result = await requestOp({
      op: 'repo_config_get',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'cfg-node',
    })
    assert.equal(result.status, 200)
    assert.deepEqual(result.body.overrides, RAW_GET.overrides)
    assert.deepEqual((result.body.overrides as Record<string, unknown>).role_models, {
      intake: { thinking: 'high' },
      worker: { backend: 'codex', model: '' },
    })
    assert.equal(result.headers.etag, ETAG)
    assert.ok(!JSON.stringify(result.body).includes('node-secret')) // token never echoed
  })

  it('rejects wrong expected_node (409) and wrong expected_endpoint (409); accepts the exact pinned endpoint', async () => {
    const wrongNode = await requestOp({
      op: 'repo_config_get',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'other-node',
    })
    assert.equal(wrongNode.status, 409)
    const nodeUrl = (
      YAML.parse(readFileSync(path.join(home, 'daemon-nodes.yaml'), 'utf8')) as { nodes: Array<{ base_url: string }> }
    ).nodes[0].base_url
    const wrongEndpoint = await requestOp({
      op: 'repo_config_get',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'cfg-node',
      expected_endpoint: 'http://127.0.0.1:1',
    })
    assert.equal(wrongEndpoint.status, 409)
    const ok = await requestOp({
      op: 'repo_config_get',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'cfg-node',
      expected_endpoint: nodeUrl,
    })
    assert.equal(ok.status, 200)
  })

  it('old callers: omitted/null payload forwards as {}; arrays/primitives pass through to the daemon', async () => {
    lastPutPayload = undefined
    const omitted = await requestOp({
      op: 'repo_config_put',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'cfg-node',
    })
    assert.equal(omitted.status, 200)
    assert.deepEqual(lastPutPayload, {})
    const primitive = await requestOp({ op: 'repo_config_put', owner: 'clickvibe', repo: 'fusion', payload: 'legacy' })
    assert.equal(primitive.status, 200)
    assert.equal(lastPutPayload, 'legacy')
  })

  it('PUT forwards the raw document verbatim (no host-side duplicate validation of unapproved shapes)', async () => {
    lastPutPayload = undefined
    const payload = {
      role_models: { intake: null, worker: { backend: 'codex', model: '' } },
      merge_policy: 'manual',
      auto_discovery: { enabled: true, poll_seconds: 120 },
      concurrency: { slots: 2 },
    }
    const result = await requestOp({
      op: 'repo_config_put',
      owner: 'clickvibe',
      repo: 'fusion',
      expected_node: 'cfg-node',
      payload,
    })
    assert.equal(result.status, 200)
    assert.deepEqual(lastPutPayload, payload) // exact forward: nothing dropped, nothing invented
    assert.equal(result.headers.etag, ETAG)
  })

  it('forwards If-Match once as a header and relays upstream 412 (conflict) untouched', async () => {
    lastPutPayload = undefined
    const ok = await requestOp({
      op: 'repo_config_put',
      owner: 'clickvibe',
      repo: 'fusion',
      payload: { role_models: {} },
      if_match: ETAG,
    })
    assert.equal(ok.status, 200)
    assert.equal(lastIfMatch, ETAG)
    const stale = await requestOp({
      op: 'repo_config_put',
      owner: 'clickvibe',
      repo: 'fusion',
      payload: { role_models: {} },
      if_match: `"${'b'.repeat(64)}"`,
    })
    assert.equal(stale.status, 412)
    assert.equal((stale.body.error as Record<string, unknown>).code, 'conflict')
    // Malformed tag → 400 without an upstream write.
    const bad = await requestOp({
      op: 'repo_config_put',
      owner: 'clickvibe',
      repo: 'fusion',
      payload: {},
      if_match: 'W/"abc"',
    })
    assert.equal(bad.status, 400)
  })
})
