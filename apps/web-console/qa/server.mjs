#!/usr/bin/env node
import { existsSync, readFileSync, renameSync, statSync, writeFileSync } from 'node:fs'
// Loopback fixture service for Browser QA scenarios.
//
// Serves the BUILT web console (apps/daemon/internal/webui/dist) with the
// same SPA fallback behavior as the daemon's embed handler, plus a fixture
// control API under /api/v1 that mirrors the daemon contract (session cookie,
// nested error payloads, SSE stream with keep-alives), and a /qa/* harness
// root. Launched by the Browser QA CLI with HOST=127.0.0.1, PORT=0 and
// BROWSER_QA_PORT_FILE; the chosen port is published atomically.
//
// Task-detail scenario support (see ./task-detail-fixture.mjs):
// - GET  /api/v1/tasks/{id}, /tasks/{id}/actors, /tasks/{id}/runs/{run}/logs
// - POST /tasks/{id}/{reply,steer} and /tasks/{id}/actions/{action} — every
//   legal write is recorded verbatim (safe auth metadata, action headers and body) into /qa/requests
// - /qa/emit?kind=progress|finish|unrelated|drop|updated|signal controls the
//   SSE stream so the harness can assert cursor-based appends, unrelated-
//   event ignores, disconnect resume, and matched-event parking/behaviour.
import { createServer } from 'node:http'
import { dirname, extname, join, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createAuthFixture } from './auth-fixture.mjs'
import { EXTERNAL_MERGE_TASK_ID, externalMergeTaskDetail } from './external-merge-fixture.mjs'
import { EXTERNAL_WAIT_TASK_ID, externalWaitTaskDetail, externalWaitTasks } from './external-wait-fixture.mjs'
import { createM2Fixture, repoPath, statsSnapshot } from './m2-fixture.mjs'
import {
  createMaintenanceFixture,
  installMaintenanceFailure,
  REPO as MAINTENANCE_REPO,
} from './maintenance-fixture.mjs'
import { createReviewTakeoverFixture } from './review-takeover-fixture.mjs'
import {
  ATTENTION_ID,
  createTaskFixture,
  MERGE_TASK_ID,
  MISSING_TASK_ID,
  mergeTaskActors,
  mergeTaskDetail,
  OPEN_ATTENTION_PROMPT,
  OTHER_TASK_ID,
  PROTECTED_FINAL_REVISION,
  PROTECTED_FIRST_REVISION,
  PROTECTED_FULL_PATHS,
  PROTECTED_NEXT_REVISION,
  PROTECTED_REPLACEMENT_PATH,
  PROTECTED_REPLACEMENT_PATHS,
  PROTECTED_TASK_ID,
  protectedTaskDetail,
  runLogReply,
  TASK_ID,
  TASK_REVISION,
} from './task-detail-fixture.mjs'

const here = dirname(fileURLToPath(import.meta.url))
const DIST_DIR = resolve(process.env.QA_DIST_DIR ?? join(here, '..', '..', 'daemon', 'internal', 'webui', 'dist'))
const CONSOLE_INDEX = join(DIST_DIR, 'index.html')
const QA_DIR = here

const TASKS_SNAPSHOT = { tasks: [], stream_cursor: '0' }
const REPO_CONFIG_ETAG = '"qa-config-etag-1"'
let protectedRevision = PROTECTED_FIRST_REVISION
const protectedPathsByRevision = {
  [PROTECTED_FIRST_REVISION]: PROTECTED_FULL_PATHS,
  [PROTECTED_NEXT_REVISION]: PROTECTED_REPLACEMENT_PATHS,
  [PROTECTED_FINAL_REVISION]: [PROTECTED_REPLACEMENT_PATH],
}

// --- Full-console scenario fixtures (strictly opt-in; see /qa/full/*) -----
// The default mode above keeps the empty snapshot every existing scenario
// relies on. Only after the harness posts /qa/full/tasks does /api/v1/tasks
// serve this populated cockpit list, whose qa-task-270 entry mirrors the
// task-detail fixture's needs_input snapshot (revision 11 + open attention).
const FULL_TASK_REVISION = TASK_REVISION
const FULL_TIMESTAMP = '2026-02-10T09:30:00Z'
const FULL_TASKS = [
  {
    id: TASK_ID,
    issue_key: 'ai-daming/clickvibe#270',
    repo: 'ai-daming/clickvibe',
    issue_number: 270,
    title: 'Fixture: implement the task detail route',
    state: 'needs_input',
    branch: 'clickvibe/issue-270',
    pr_number: 299,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/299',
    depends_on: [],
    review_rounds: 1,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    steering: [],
    created_at: '2026-02-10T08:00:00Z',
    updated_at: FULL_TIMESTAMP,
    revision: FULL_TASK_REVISION,
  },
  {
    id: 'qa-build',
    issue_key: 'ai-daming/clickvibe#271',
    repo: 'ai-daming/clickvibe',
    issue_number: 271,
    title: 'Compile console',
    state: 'queued',
    branch: 'fixture/qa-build',
    pr_number: 0,
    pr_url: '',
    depends_on: [],
    review_rounds: 0,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    steering: [],
    created_at: '2026-02-10T08:30:00Z',
    updated_at: '2026-02-10T08:40:00Z',
    revision: 1,
  },
  {
    id: 'qa-live',
    issue_key: 'ai-daming/clickvibe#272',
    repo: 'ai-daming/clickvibe',
    issue_number: 272,
    title: 'Publish release notes',
    state: 'running',
    branch: 'fixture/qa-live',
    pr_number: 0,
    pr_url: '',
    depends_on: [],
    review_rounds: 0,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    steering: [],
    created_at: '2026-02-10T08:45:00Z',
    updated_at: '2026-02-10T08:55:00Z',
    revision: 2,
  },
  {
    id: 'qa-merged',
    issue_key: 'ai-daming/clickvibe#273',
    repo: 'ai-daming/clickvibe',
    issue_number: 273,
    title: 'Archive old threads',
    state: 'merged',
    branch: 'fixture/qa-merged',
    pr_number: 301,
    pr_url: 'https://github.com/ai-daming/clickvibe/pull/301',
    depends_on: [],
    review_rounds: 1,
    base_drift_rounds: 0,
    ci_repair_rounds: 0,
    consecutive_design_trips: 0,
    steering: [],
    created_at: '2026-02-10T07:00:00Z',
    updated_at: '2026-02-10T07:30:00Z',
    revision: 3,
  },
]
/** Open needs_input attention frame data for /qa/full/attention (task 270). */
const FULL_ATTENTION_FRAME = {
  id: ATTENTION_ID,
  task_id: TASK_ID,
  kind: 'needs_input',
  revision: FULL_TASK_REVISION,
  status: 'open',
  prompt_text: OPEN_ATTENTION_PROMPT,
  external_refs: null,
  created_at: '2026-02-10T09:00:00Z',
}
let fullTasksEnabled = false

function branchTargetDetail(malformed = false) {
  const detail = mergeTaskDetail()
  if (malformed) {
    return {
      ...detail,
      id: PROTECTED_TASK_ID,
      title: 'Malformed branch metadata',
      base_branch: { name: 'release/legacy' },
      effective_base_branch: 'integration',
      // Authoritative empty default plus a protected-branch ref that is a
      // glob rule instead of the daemon's persisted branch marker.
      default_base_branch: '',
      attention: {
        ...detail.attention,
        task_id: PROTECTED_TASK_ID,
        external_refs: { protected_branch: 'release/*', pause_cause_v2: 'target branch under protection' },
      },
    }
  }
  return {
    ...detail,
    title: 'Explicit release target',
    base_branch: 'release/v2',
    effective_base_branch: 'release/v2',
    default_base_branch: 'release/v2',
    attention: {
      ...detail.attention,
      prompt_text: 'Saved approval prompt for the release branch.',
      external_refs: { protected_branch: 'release/v2' },
      protected_paths: { paths: ['infra/deploy.yml'], total: 1 },
    },
  }
}

function branchTargetTasks() {
  return {
    tasks: [
      ...[branchTargetDetail(), branchTargetDetail(true)].map(({ attention, runs, ...task }) => task),
      {
        ...FULL_TASKS[1],
        title: 'Ordinary bound target task',
        base_branch: '',
        effective_base_branch: 'integration',
        default_base_branch: 'integration',
      },
      {
        ...FULL_TASKS[1],
        id: 'qa-default',
        issue_number: 274,
        issue_key: 'ai-daming/clickvibe#274',
        branch: 'fixture/qa-default',
        title: 'Unbound default target task',
        base_branch: '',
        default_base_branch: 'release/v2',
      },
      {
        // F6: the declaration names this queued task's own derived head
        // (clickvibe/issue-275) — locally invalid, never an explicit badge.
        ...FULL_TASKS[1],
        id: 'qa-self',
        issue_number: 275,
        issue_key: 'ai-daming/clickvibe#275',
        branch: 'work/275',
        title: 'Issue-number self-target task',
        base_branch: 'clickvibe/issue-275',
        default_base_branch: 'release/v2',
      },
      {
        // F6: the declaration names the bound source branch itself.
        ...FULL_TASKS[1],
        id: 'qa-issued',
        issue_number: 276,
        issue_key: 'ai-daming/clickvibe#276',
        branch: 'fixture/qa-issued',
        title: 'Head-name self-target task',
        base_branch: 'fixture/qa-issued',
        default_base_branch: 'release/v2',
      },
    ],
    stream_cursor: '0',
  }
}

/** Ready-to-merge detail whose declaration self-targets its own head (F6). */
function selfTargetDetail() {
  const detail = mergeTaskDetail()
  return {
    ...detail,
    id: 'qa-self',
    issue_number: 275,
    issue_key: 'ai-daming/clickvibe#275',
    title: 'Issue-number self-target task',
    branch: 'work/275',
    base_branch: 'clickvibe/issue-275',
    effective_base_branch: undefined,
    default_base_branch: 'release/v2',
    attention: {
      ...detail.attention,
      task_id: 'qa-self',
      prompt_text: 'Persisted approval prompt for the projected default.',
      external_refs: { protected_branch: 'release/v2' },
      protected_paths: { paths: ['infra/deploy.yml'], total: 1 },
    },
  }
}

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.webmanifest': 'application/manifest+json',
  '.json': 'application/json; charset=utf-8',
}

/** Requests to the fixture API, for exact GET, cookie and write assertions. */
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

function emitSse(kind, taskId, runId, query = new URLSearchParams()) {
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
      fixture.markRunFinished(runId)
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
    case 'attention': {
      // A real lifecycle frame for the fixture task's open needs_input
      // attention: the cockpit folds it into the attention overlay so the
      // queue renders the exact fixture prompt. In auth mode the frame
      // carries a distinct live-update prompt so the harness can prove the
      // render came from this frame (the original prompt is already
      // recoverable through scoped API reads).
      const frame =
        mode === 'auth'
          ? { ...FULL_ATTENTION_FRAME, id: ATTENTION_ID + 1, prompt_text: OPEN_ATTENTION_PROMPT + ' (live update)' }
          : FULL_ATTENTION_FRAME
      for (const client of [...sseClients]) writeSseFrame(client, 'attention.changed', frame)
      return { emitted: kind, task_id: FULL_ATTENTION_FRAME.task_id, clients: sseClients.size }
    }
    case 'projection': {
      // A full task.updated snapshot for a branch-targets list row, with the
      // repo default projected at send time (mirrors the daemon contract).
      if (mode !== 'branch-targets') {
        return { error: { code: 'bad_kind', message: 'projection requires the branch-targets mode' } }
      }
      const base = branchTargetTasks().tasks.find((task) => task.id === taskId)
      if (base === undefined) return { error: { code: 'unknown_task', message: 'no branch-targets row: ' + taskId } }
      const revision = Number(query.get('revision') ?? '0')
      const frame = { ...base, revision, default_base_branch: query.get('default') ?? '' }
      if (query.has('base')) frame.base_branch = query.get('base')
      for (const client of [...sseClients]) writeSseFrame(client, 'task.updated', frame)
      return {
        emitted: kind,
        task_id: taskId,
        revision,
        default_base_branch: frame.default_base_branch,
        clients: sseClients.size,
      }
    }
    case 'drop': {
      const dropped = sseClients.size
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
      return { emitted: kind, dropped }
    }
    default:
      return {
        error: { code: 'bad_kind', message: 'kind must be progress|finish|unrelated|drop|updated|signal|attention' },
      }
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

function startEventStream(req, res) {
  res.writeHead(200, {
    'Content-Type': 'text/event-stream',
    'Cache-Control': 'no-cache',
    'X-Accel-Buffering': 'no',
  })
  res.write('retry: 3000\n\n')
  const cursor = Number(req.headers['last-event-id'] ?? 0)
  const client = { res, nextId: Number.isSafeInteger(cursor) && cursor >= 0 ? cursor : 0, keepAlive: null }
  // One unrelated initial frame: the app must not refresh anything for it.
  writeSseFrame(client, 'task.updated', { task_id: OTHER_TASK_ID })
  if (mode === 'shell' || mode === 'maintenance' || reviewTakeover) {
    res.end()
    return
  }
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
  if (req.method === 'GET') {
    requestLog.push({
      path: pathname0(req) + url.search,
      method: 'GET',
      ...auth.metadata(req),
    })
  }
  if (rest === null || rest === '' || rest === '/') {
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (taskId === MISSING_TASK_ID) notFound(res, 'task not found')
    else if (mode === 'branch-targets' && (taskId === MERGE_TASK_ID || taskId === PROTECTED_TASK_ID)) {
      sendJSON(res, 200, branchTargetDetail(taskId === PROTECTED_TASK_ID))
    } else if (mode === 'branch-targets' && taskId === 'qa-self') sendJSON(res, 200, selfTargetDetail())
    else if (taskId === MERGE_TASK_ID) sendJSON(res, 200, mergeTaskDetail())
    else if (taskId === EXTERNAL_MERGE_TASK_ID) sendJSON(res, 200, externalMergeTaskDetail())
    else if (taskId === EXTERNAL_WAIT_TASK_ID) sendJSON(res, 200, externalWaitTaskDetail())
    else if (taskId === PROTECTED_TASK_ID) {
      const paths = protectedPathsByRevision[protectedRevision]
      const previewSize = protectedRevision === PROTECTED_FIRST_REVISION ? 0 : 1
      sendJSON(
        res,
        200,
        protectedTaskDetail(protectedRevision, { paths: paths.slice(0, previewSize), total: paths.length }),
      )
    } else if (taskId !== TASK_ID) notFound(res, 'task not found')
    else sendJSON(res, 200, reviewTakeover?.detail(fixture.taskDetail()) ?? fixture.taskDetail())
    return
  }
  if (rest === '/actors') {
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (taskId === MERGE_TASK_ID) sendJSON(res, 200, mergeTaskActors())
    else if (
      taskId === PROTECTED_TASK_ID ||
      taskId === EXTERNAL_MERGE_TASK_ID ||
      taskId === EXTERNAL_WAIT_TASK_ID ||
      (mode === 'branch-targets' && taskId === 'qa-self')
    )
      sendJSON(res, 200, { ...mergeTaskActors(), task_id: taskId })
    else if (taskId !== TASK_ID) notFound(res, 'task not found')
    else sendJSON(res, 200, fixture.taskActors())
    return
  }
  const approvalMatch = /^\/approval-paths\/(\d+)$/.exec(rest)
  if (taskId === PROTECTED_TASK_ID && approvalMatch && req.method === 'GET') {
    const paths = protectedPathsByRevision[Number(approvalMatch[1])]
    if (paths === undefined) notFound(res, 'approval evidence not found')
    else sendJSON(res, 200, { paths, total: paths.length })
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
    const reply = runLogReply(fixture, Number(logsMatch[1]), url)
    if (reply === null) {
      notFound(res, 'run not found')
      return
    }
    res.writeHead(reply.status, { ...reply.headers, 'Content-Length': Buffer.byteLength(reply.body) })
    res.end(reply.body)
    return
  }
  const writeMatch = /^\/(actions\/)?(reply|steer|approve_merge|resume|resolve_unmerged|cancel|review_takeover)$/.exec(
    rest,
  )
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
      ...auth.metadata(req),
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
    if (action === 'review_takeover') {
      if (!reviewTakeover) {
        notFound(res, 'fixture action not found')
        return
      }
      const [status, error] = reviewTakeover.submit(parsed, idempotencyKey, mode === 'review-takeover-stale')
      sendJSON(res, status, error ?? { task: reviewTakeover.detail(fixture.taskDetail()) })
      return
    }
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

// Serialized into the shell fixture document before the app modules run.
function installShellStreamFixture() {
  const nativeFetch = window.fetch.bind(window)
  window.fetch = async (input, init) => {
    const url = new URL(input instanceof Request ? input.url : input, window.location.href)
    if (url.origin !== window.location.origin || url.pathname !== '/api/v1/events/stream') {
      return nativeFetch(input, init)
    }

    // Synchronous effect cleanup can cancel a connection before it reaches the wire.
    await Promise.resolve()
    const signal = init?.signal === undefined && input instanceof Request ? input.signal : init?.signal
    signal?.throwIfAborted()
    const response = await nativeFetch(input, init)
    if (!response.ok) return response

    // Complete the credentialed HTTP exchange before the app sees Live. Navigation
    // and logout can then cancel the local reader after the HTTP response has ended.
    const bytes = new Uint8Array(await response.arrayBuffer())
    const body = new ReadableStream({
      start(controller) {
        controller.enqueue(bytes)
      },
    })
    return new Response(body, { status: response.status, headers: response.headers })
  }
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
  if ((mode === 'shell' || mode === 'maintenance' || reviewTakeover) && filePath === CONSOLE_INDEX) {
    const charset = '<meta charset="UTF-8" />'
    const index = data.toString('utf8')
    if (!index.includes(charset)) {
      sendJSON(res, 500, { error: { code: 'fixture_error', message: 'index.html has no charset meta marker' } })
      return
    }
    const failureFixture = mode === 'maintenance' ? `(${installMaintenanceFailure})();` : ''
    data = Buffer.from(
      index.replace(charset, () => `${charset}<script>(${installShellStreamFixture})();${failureFixture}</script>`),
    )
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
  serveFile(res, CONSOLE_INDEX, false)
}

const mode = process.argv[2]
const reviewTakeover = mode?.startsWith('review-takeover')
  ? createReviewTakeoverFixture({ freeText: mode === 'review-takeover-free-text' })
  : null
const auth = createAuthFixture({ blank: mode === 'auth', sendJSON })
const handleM2 = mode === 'm2' ? createM2Fixture(NODE_INFO, auth.metadata, sendJSON) : null

const handleMaintenance = mode === 'maintenance' ? createMaintenanceFixture(auth.metadata, sendJSON) : null

async function handleRequest(req, res) {
  const url = new URL(req.url ?? '/', 'http://invalid')
  const pathname = decodeURIComponent(url.pathname)
  if (await auth.handle(req, res, url)) return
  if (pathname.startsWith('/api/')) {
    const metadata = auth.metadata(req)
    if (metadata.authorizationPresent || !metadata.sessionValid || !auth.writeAllowed(req)) {
      requestLog.push({
        path: pathname + url.search,
        method: req.method,
        ...metadata,
        ...(pathname === '/api/v1/events/stream' && { lastEventId: req.headers['last-event-id'] ?? null }),
      })
      if (metadata.authorizationPresent) {
        auth.reject(res, 400, 'unexpected_authorization', 'Fixture requires cookie authentication')
      } else if (!metadata.sessionValid) {
        auth.reject(res, 401, 'unauthorized', 'missing or invalid web session')
      } else {
        auth.reject(res, 403, 'csrf_rejected', 'same-origin request required')
      }
      return
    }
  }
  if (handleMaintenance && (await handleMaintenance(req, res, url))) return
  if (handleM2 && (await handleM2(req, res, url))) return

  if (pathname === '/qa/healthz') {
    res.writeHead(200, { 'Content-Type': 'text/plain' })
    res.end('ok')
    return
  }
  if (pathname === '/qa/reset') {
    requestLog.length = 0
    fullTasksEnabled = false
    sendJSON(res, 200, { reset: true })
    return
  }
  if (pathname === '/qa/full/tasks' && req.method === 'POST') {
    // Opt-in populated cockpit list for the full-console scenario only.
    fullTasksEnabled = true
    sendJSON(res, 200, { tasks: FULL_TASKS.length })
    return
  }
  if (pathname === '/qa/full/attention' && req.method === 'POST') {
    sendJSON(res, 200, emitSse('attention', TASK_ID, 0))
    return
  }
  if (pathname === '/qa/full/boot-throwing' && req.method === 'GET') {
    // The built app served with a throwing window.localStorage getter
    // installed BEFORE the inline theme bootstrap and every module: the
    // app must boot gracefully (system theme, no crash, memory-only
    // writes). Never a production response — this path exists only under
    // /qa/full/.
    try {
      const index = readFileSync(join(DIST_DIR, 'index.html'), 'utf8')
      const charset = '<meta charset="UTF-8" />'
      const injected = index.replace(
        charset,
        charset +
          "<script>/* clickvibe:qa-throwing-storage */Object.defineProperty(window, 'localStorage', {" +
          'configurable: false,' +
          'get() { throw new TypeError("Blocked: storage is unavailable") }})' +
          '/* clickvibe:qa-throwing-storage-end */</script>',
      )
      if (injected === index) throw new Error('index.html has no charset meta marker')
      const body = Buffer.from(injected)
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Cache-Control': 'no-store',
        'Content-Length': body.length,
      })
      res.end(body)
    } catch (error) {
      sendJSON(res, 500, { error: { code: 'fixture_error', message: error.message } })
    }
    return
  }
  if (pathname === '/qa/reset-fixture') {
    fixture = createTaskFixture()
    sendJSON(res, 200, { reset: true })
    return
  }
  if (pathname === '/qa/protected-approval/advance' && req.method === 'POST') {
    protectedRevision = Math.min(protectedRevision + 1, PROTECTED_FINAL_REVISION)
    sendJSON(res, 200, emitSse('updated', PROTECTED_TASK_ID, 0))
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
        url.searchParams,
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
      ...auth.metadata(req),
    })
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    sendJSON(res, 200, mode === 'maintenance' ? { ...NODE_INFO, repos: [MAINTENANCE_REPO] } : NODE_INFO)
    return
  }
  if (pathname === '/api/v1/events/stream') {
    requestLog.push({
      path: pathname + url.search,
      method: req.method,
      ...auth.metadata(req),
      lastEventId: req.headers['last-event-id'] ?? null,
    })
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    startEventStream(req, res)
    return
  }
  const taskMatch = TASK_API.exec(pathname)
  if (taskMatch) {
    await serveTaskApi(req, res, decodeURIComponent(taskMatch[1] ?? ''), taskMatch[2] ?? null, url)
    return
  }
  if (['/api/v1/tasks', '/api/v1/stats', repoPath].includes(pathname)) {
    requestLog.push({
      path: pathname + url.search,
      method: req.method,
      ...auth.metadata(req),
    })
    if (req.method !== 'GET') {
      sendJSON(res, 405, { error: { code: 'method_not_allowed', message: 'GET only' } })
      return
    }
    if (pathname === '/api/v1/tasks') {
      if (mode === 'branch-targets') sendJSON(res, 200, branchTargetTasks())
      else if (mode === 'external-wait') sendJSON(res, 200, externalWaitTasks())
      else sendJSON(res, 200, fullTasksEnabled ? { tasks: FULL_TASKS, stream_cursor: '0' } : TASKS_SNAPSHOT)
    } else if (pathname === '/api/v1/stats') {
      const range = url.searchParams.get('range')
      if (range === '7d' || range === '30d') sendJSON(res, 200, statsSnapshot(range))
      else sendJSON(res, 400, { error: { code: 'invalid_range', message: 'range must be 7d or 30d' } })
    } else {
      res.setHeader('ETag', REPO_CONFIG_ETAG)
      const config = { required_label: 'qa' }
      if (mode === 'branch-targets') {
        Object.assign(config, { base_branch: 'release/v2', protected_branches: ['release/**', 'main'] })
      }
      sendJSON(res, 200, { config, etag: REPO_CONFIG_ETAG })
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
    else sendJSON(res, 500, { error: { code: 'fixture_error', message: 'Unexpected fixture request failure' } })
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
