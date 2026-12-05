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
import { createServer } from 'node:http'
import { dirname, extname, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createM2Fixture, repoPath, statsSnapshot } from './m2-fixture.mjs'

const here = dirname(fileURLToPath(import.meta.url))
const DIST_DIR = resolve(process.env.QA_DIST_DIR ?? join(here, '..', '..', 'daemon', 'internal', 'webui', 'dist'))
const QA_DIR = here
const VALID_TOKEN = 'fixture-valid-token'
const BEARER = `Bearer ${VALID_TOKEN}`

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

/** Requests to the fixture API, for exact GET/Bearer assertions. */
const requestLog = []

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
  return header.startsWith('Bearer ') ? header.slice('Bearer '.length) : ''
}

function startEventStream(res) {
  res.writeHead(200, {
    'Content-Type': 'text/event-stream',
    'Cache-Control': 'no-cache',
    'X-Accel-Buffering': 'no',
  })
  res.write('retry: 3000\n\n')
  let id = 0
  const sendEvent = () => {
    id += 1
    res.write(`id: ${id}\nevent: task.updated\ndata: {"task_id":"qa-task-${id}"}\n\n`)
  }
  sendEvent()
  sendEvent()
  const keepAlive = setInterval(() => res.write(': keep-alive\n\n'), 1000)
  res.on('close', () => clearInterval(keepAlive))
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

const handleM2 = process.argv[2] === 'm2' ? createM2Fixture(NODE_INFO, BEARER, sendJSON) : null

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
  if (pathname === '/qa/requests') {
    sendJSON(res, 200, { requests: requestLog })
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
