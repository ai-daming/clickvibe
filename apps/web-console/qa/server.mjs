#!/usr/bin/env node
import { existsSync, readFileSync, renameSync, statSync, writeFileSync } from 'node:fs'
// Loopback fixture service for Browser QA scenarios.
//
// Serves the BUILT web console (apps/daemon/internal/webui/dist) with the
// same SPA fallback behavior as the daemon's embed handler, plus a fixture
// control API under /api/v1 that mirrors the daemon contract (bearer token,
// nested error payloads, SSE stream with keep-alives), and a /qa/* harness
// root. Launched by the Browser QA CLI with HOST=127.0.0.1, PORT=0 and
// BROWSER_QA_PORT_FILE; the chosen port is published atomically.
//
// Task-detail scenario support (see ./task-detail-fixture.mjs):
// - GET  /api/v1/tasks/{id}, /tasks/{id}/actors, /tasks/{id}/runs/{run}/logs
// - POST /tasks/{id}/{reply,steer} and /tasks/{id}/actions/{action} — every
//   legal write is recorded verbatim (headers + body) into /qa/requests
// - /qa/emit?kind=progress|finish|unrelated|drop|updated|signal controls the
//   SSE stream so the harness can assert cursor-based appends, unrelated-
//   event ignores, disconnect resume, and matched-event parking/behaviour.
import { createServer } from 'node:http'
import { dirname, extname, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createM2Fixture, repoPath, statsSnapshot } from './m2-fixture.mjs'
import {
  createTaskFixture,
  TOKEN as FIXTURE_TOKEN,
  MISSING_TASK_ID,
  OTHER_TASK_ID,
  TASK_ID,
} from './task-detail-fixture.mjs'

const here = dirname(fileURLToPath(import.meta.url))
const DIST_DIR = resolve(process.env.QA_DIST_DIR ?? join(here, '..', '..', 'daemon', 'internal', 'webui', 'dist'))
const QA_DIR = here
const VALID_TOKEN = FIXTURE_TOKEN
const BEARER_PREFIX = 'Bearer '

const TASKS_SNAPSHOT = { tasks: [], stream_cursor: '0' }
const REPO_CONFIG_ETAG = '"qa-config-etag-1"'

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.json': 'application/json; charset=utf-8',
}

/** Requests to the fixture API, for exact GET/Bearer/write assertions. */
const requestLog = []

/**
 * Mutable fixture instance. /qa/reset-fixture recreates it (pristine task
 * state, attention, runs and logs) so each action-failure flow starts from
 * the same needs_input snapshot regardless of execution order.
 */
let fixture = createTaskFixture()

/** Connected SSE clients of /api/v1/events/stream (per-connection id cursor). */
const sseClients = new Set()

function writeSseFrame(client, event, data) {
  client.nextId += 1
  try {
    client.res.write(`id: ${client.nextId}\nevent: ${event}\ndata: ${JSON.stringify(data)}\n\n`)
  } catch {
    sseClients.delete(client)
  }
}

function progressFrame(taskId, runId) {
  return {
    run_id: runId,
    task_id: taskId,
    parent_run_id: null,
    role: 'reviewer',
    type: 'log',
    action: 'append',
    ts: '2026-02-10T09:26:00Z',
    elapsed_ms: 1200,
    tokens_in: 12,
    tokens_out: 6,
  }
}

function emitSse(kind, taskId, runId) {
  switch (kind) {
    case 'signal': {
      // A matched run.progress frame WITHOUT a fixture append: a live window
      // must issue one cursor read, a parked/history window must only raise
      // the behind banner, and neither may scan history unprompted.
      for (const client of [...sseClients]) writeSseFrame(client, 'run.progress', progressFrame(taskId, runId))
      return { emitted: kind, task_id: taskId, run_id: runId, clients: sseClients.size }
    }
    case 'progress': {
      fixture.appendProgressLine(runId)
      for (const client of [...sseClients]) writeSseFrame(client, 'run.progress', progressFrame(taskId, runId))
      return { emitted: kind, task_id: taskId, run_id: runId, clients: sseClients.size }
    }
    case 'finish': {
      fixture.appendFinishLine(runId)
      for (const client of [...sseClients]) writeSseFrame(client, 'run.finished', progressFrame(taskId, runId))
      return { emitted: kind, task_id: taskId, run_id: runId, clients: sseClients.size }
    }
    case 'unrelated': {
      for (const client of [...sseClients]) {
        writeSseFrame(client, 'run.progress', progressFrame(OTHER_TASK_ID, 99))
        writeSseFrame(client, 'task.updated', { task_id: OTHER_TASK_ID })
      }
      return { emitted: kind, clients: sseClients.size }
    }
    case 'updated': {
      // A real lifecycle frame for the fixture task: the app must invalidate
      // and refetch the (reset) snapshot without any navigation.
      for (const client of [...sseClients]) writeSseFrame(client, 'task.updated', { task_id: taskId })
      return { emitted: kind, task_id: taskId, clients: sseClients.size }
    }
    case 'drop': {
      // Clean end-of-stream (no transport error frame): the app must treat
      // the premature close as a disconnect and resume with Last-Event-ID.
      for (const client of [...sseClients]) {
        sseClients.delete(client)
        if (client.keepAlive) clearInterval(client.keepAlive)
        try {
          client.res.end()
        } catch {
          client.res.destroy()
        }
      }
      return { emitted: kind, dropped: sseClients.size }
    }
    default:
      return { error: { code: 'bad_kind', message: 'kind must be progress|finish|unrelated|drop|updated|signal' } }
  }
}

const NODE_INFO = {
  node_id: 'qa-node',
  version: '9.9.9-qa',
  healthy: true,
  slots: { used: 1, capacity: 3 },
  draining: false,
  drain_mode: '',
  active_runners: 1,
  unattached_runners: 0,
  repos: ['ai-daming/clickvibe'],
  backends: { codex: true, gemini: false },
}

function sendJSON(res, status, body) {
  const data = JSON.stringify(body)
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    'Content-Length': Buffer.byteLength(data),
  })
  res.end(data)
}

function bearerOf(req) {
  const header = req.headers.authorization ?? ''
  return header.startsWith(BEARER_PREFIX) ? header.slice(BEARER_PREFIX.length) : ''
}

function startEventStream(res) {
  res.writeHead(200, {
    'Content-Type': 'text/event-stream',
    'Cache-Control': 'no-cache',
    'X-Accel-Buffering': 'no',
  })
  res.write('retry: 3000\n\n')
  const client = { res, nextId: 0, keepAlive: null }
  // One unrelated initial frame: the app must not refresh anything for it.
  writeSseFrame(client, 'task.updated', { task_id: OTHER_TASK_ID })
  client.keepAlive = setInterval(() => {
    try {
      res.write(': keep-alive\n\n')
    } catch {
      clearInterval(client.keepAlive)
    }
  }, 1000)
  sseClients.add(client)
  res.on('close', () => {
    if (client.keepAlive) clearInterval(client.keepAlive)
    sseClients.delete(client)
  })
}

const TASK_API = /^\/api\/v1\/tasks\/([^/]+)(\/.*)?$/

function notFound(res, message) {
  sendJSON(res, 404, { error: { code: 'not_found', message } })
}

async function serveTaskApi(req, res, taskId, rest, url) {
  if (bearerOf(req) !== VALID_TOKEN) {
    sendJSON(res, 401, { error: { code: 'unauthorized', message: 'missing or invalid bearer token' } })
    return
  }
  if (req.method === 'GET') {
    requestLog.push({
      path: pathname0(req) + url.search,
      method: 'GET',
      authorization: req.headers.authorization ?? null,
    })
  }
  if (rest === null || rest === '' || rest === '/') {
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (taskId === MISSING_TASK_ID) notFound(res, 'task not found')
    else if (taskId !== TASK_ID) notFound(res, 'task not found')
    else sendJSON(res, 200, fixture.taskDetail())
    return
  }
  if (rest === '/actors') {
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (taskId !== TASK_ID) notFound(res, 'task not found')
    else sendJSON(res, 200, fixture.taskActors())
    return
  }
  const logsMatch = /^\/runs\/(\d+)\/logs$/.exec(rest)
  if (logsMatch) {
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (taskId !== TASK_ID) {
      notFound(res, 'task not found')
      return
    }
    const runId = Number(logsMatch[1])
    if (fixture.logLines(runId).length === 0 && fixture.prompt(runId) === '') {
      notFound(res, 'run not found')
      return
    }
    if (url.searchParams.get('prompt') === 'true') {
      const body = fixture.prompt(runId)
      res.writeHead(200, {
        'Content-Type': 'text/markdown; charset=utf-8',
        'Cache-Control': 'no-store',
        'Content-Length': Buffer.byteLength(body),
      })
      res.end(body)
      return
    }
    const total = fixture.logLines(runId)
    const offset = Math.max(0, Number.parseInt(url.searchParams.get('offset') ?? '0', 10) || 0)
    const limit = Math.min(1000, Math.max(1, Number.parseInt(url.searchParams.get('limit') ?? '200', 10) || 200))
    const lines = total.slice(offset, offset + limit)
    const nextOffset = offset + lines.length
    const hasMore = nextOffset < total.length
    const body = lines.length > 0 ? `${lines.join('\n')}\n` : ''
    res.writeHead(200, {
      'Content-Type': 'application/x-ndjson',
      'Cache-Control': 'no-store',
      'X-Next-Offset': String(nextOffset),
      'X-Has-More': hasMore ? 'true' : 'false',
      'Content-Length': Buffer.byteLength(body),
    })
    res.end(body)
    return
  }
  const writeMatch = /^\/(actions\/)?(reply|steer|approve_merge|resume|resolve_unmerged|cancel)$/.exec(rest)
  if (writeMatch) {
    if (req.method !== 'POST') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'POST only' } })
      return
    }
    if (taskId !== TASK_ID) {
      notFound(res, 'task not found')
      return
    }
    const contentType = req.headers['content-type'] ?? ''
    const idempotencyKey = req.headers['idempotency-key'] ?? ''
    let raw = ''
    for await (const chunk of req) raw += chunk
    let parsed
    try {
      parsed = JSON.parse(raw)
    } catch {
      parsed = undefined
    }
    // Record the observed wire shape for the harness's legality assertions.
    requestLog.push({
      path: pathname0(req) + url.search,
      method: 'POST',
      authorization: req.headers.authorization ?? null,
      contentType,
      idempotencyKey: idempotencyKey === '' ? null : idempotencyKey,
      body: raw,
    })
    if (
      !contentType.startsWith('application/json') ||
      idempotencyKey === '' ||
      typeof parsed !== 'object' ||
      parsed === null
    ) {
      sendJSON(res, 400, {
        error: { code: 'bad_request', message: 'write needs JSON body, Content-Type and Idempotency-Key' },
      })
      return
    }
    const action = writeMatch[2]
    if (action === 'reply') {
      const text = typeof parsed.text === 'string' ? parsed.text : ''
      if (text === '') {
        sendJSON(res, 400, { error: { code: 'bad_request', message: 'reply needs non-empty text' } })
        return
      }
      fixture.applyReply()
    }
    sendJSON(res, 200, { task: fixture.snapshot() })
    return
  }
  notFound(res, 'resource not found')
}

function pathname0(req) {
  return req.url === undefined ? '' : new URL(req.url, 'http://invalid').pathname
}

function serveFile(res, filePath, cacheable) {
  let data
  try {
    data = readFileSync(filePath)
  } catch {
    res.writeHead(404, { 'Content-Type': 'text/plain' })
    res.end('not found')
    return
  }
  const headers = { 'Content-Type': MIME[extname(filePath).toLowerCase()] ?? 'application/octet-stream' }
  if (cacheable) headers['Cache-Control'] = 'public, max-age=31536000, immutable'
  else headers['Cache-Control'] = 'no-cache'
  headers['Content-Length'] = data.length
  res.writeHead(200, headers)
  res.end(data)
}

/** Static assets with SPA fallback, mirroring the daemon's webui handler. */
function serveConsole(res, pathname) {
  if (pathname === '/favicon.ico') {
    serveFile(res, join(DIST_DIR, 'favicon.svg'), false)
    return
  }
  const candidate = resolve(join(DIST_DIR, pathname.slice(1)))
  if (candidate === DIST_DIR || candidate.startsWith(DIST_DIR + sep)) {
    if (existsSync(candidate) && statSync(candidate).isFile()) {
      serveFile(res, candidate, pathname.startsWith('/assets/'))
      return
    }
  }
  serveFile(res, join(DIST_DIR, 'index.html'), false)
}

const handleM2 = process.argv[2] === 'm2' ? createM2Fixture(NODE_INFO, BEARER_PREFIX + VALID_TOKEN, sendJSON) : null

async function handleRequest(req, res) {
  const url = new URL(req.url ?? '/', 'http://invalid')
  const pathname = decodeURIComponent(url.pathname)
  if (handleM2 && (await handleM2(req, res, url))) return

  if (pathname === '/qa/healthz') {
    res.writeHead(200, { 'Content-Type': 'text/plain' })
    res.end('ok')
    return
  }
  if (pathname === '/qa/reset') {
    requestLog.length = 0
    sendJSON(res, 200, { reset: true })
    return
  }
  if (pathname === '/qa/reset-fixture') {
    fixture = createTaskFixture()
    sendJSON(res, 200, { reset: true })
    return
  }
  if (pathname === '/qa/requests') {
    sendJSON(res, 200, { requests: requestLog })
    return
  }
  if (pathname === '/qa/emit') {
    sendJSON(
      res,
      200,
      emitSse(
        url.searchParams.get('kind') ?? '',
        url.searchParams.get('task_id') ?? TASK_ID,
        Number(url.searchParams.get('run_id') ?? '0'),
      ),
    )
    return
  }
  if (pathname.startsWith('/qa/')) {
    const candidate = resolve(join(QA_DIR, pathname.slice('/qa/'.length)))
    if (candidate.startsWith(QA_DIR + sep) && existsSync(candidate) && statSync(candidate).isFile()) {
      serveFile(res, candidate, false)
      return
    }
    res.writeHead(404, { 'Content-Type': 'text/plain' })
    res.end('not found')
    return
  }

  if (pathname === '/api/v1/node/info') {
    requestLog.push({
      path: pathname + url.search,
      method: req.method,
      authorization: req.headers.authorization ?? null,
    })
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (bearerOf(req) !== VALID_TOKEN) {
      sendJSON(res, 401, { error: { code: 'unauthorized', message: 'missing or invalid bearer token' } })
      return
    }
    sendJSON(res, 200, NODE_INFO)
    return
  }
  if (pathname === '/api/v1/events/stream') {
    requestLog.push({
      path: pathname + url.search,
      method: req.method,
      authorization: req.headers.authorization ?? null,
      lastEventId: req.headers['last-event-id'] ?? null,
    })
    if (req.method !== 'GET' || bearerOf(req) !== VALID_TOKEN) {
      sendJSON(res, req.method === 'GET' ? 401 : 405, {
        error: {
          code: req.method === 'GET' ? 'unauthorized' : 'method_not_allowed',
          message: 'missing or invalid bearer token',
        },
      })
      return
    }
    startEventStream(res)
    return
  }
  const taskMatch = TASK_API.exec(pathname)
  if (taskMatch) {
    void serveTaskApi(req, res, decodeURIComponent(taskMatch[1] ?? ''), taskMatch[2] ?? null, url)
    return
  }
  if (['/api/v1/tasks', '/api/v1/stats', repoPath].includes(pathname)) {
    requestLog.push({
      path: pathname + url.search,
      method: req.method,
      authorization: req.headers.authorization ?? null,
    })
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (bearerOf(req) !== VALID_TOKEN) {
      sendJSON(res, 401, { error: { code: 'unauthorized', message: 'missing or invalid bearer token' } })
      return
    }
    if (pathname === '/api/v1/tasks') {
      sendJSON(res, 200, TASKS_SNAPSHOT)
    } else if (pathname === '/api/v1/stats') {
      const range = url.searchParams.get('range')
      if (range === '7d' || range === '30d') sendJSON(res, 200, statsSnapshot(range))
      else sendJSON(res, 400, { error: { code: 'invalid_range', message: 'range must be 7d or 30d' } })
    } else {
      res.setHeader('ETag', REPO_CONFIG_ETAG)
      sendJSON(res, 200, { config: { required_label: 'qa' }, etag: REPO_CONFIG_ETAG })
    }
    return
  }
  if (pathname.startsWith('/api/')) {
    sendJSON(res, 404, { error: { code: 'not_found', message: 'resource not found' } })
    return
  }

  serveConsole(res, pathname)
}

const server = createServer((req, res) => {
  void handleRequest(req, res).catch((error) => {
    if (res.headersSent) res.destroy(error)
    else sendJSON(res, 500, { error: { code: 'fixture_error', message: error.message } })
  })
})

const host = process.env.HOST ?? '127.0.0.1'
const port = Number.parseInt(process.env.PORT ?? '0', 10)
server.listen(port, host, () => {
  const address = server.address()
  const actual = typeof address === 'object' && address !== null ? address.port : port
  const portFile = process.env.BROWSER_QA_PORT_FILE
  if (portFile) {
    const tmp = `${portFile}.tmp-${process.pid}`
    writeFileSync(tmp, String(actual))
    renameSync(tmp, portFile)
  } else {
    console.log(`fixture console listening on http://${host}:${actual}`)
  }
})

process.on('SIGTERM', () => {
  server.close()
  process.exit(0)
})
