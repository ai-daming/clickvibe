import { REDACTION_PROBE } from './auth-helpers.mjs'

// Mutable daemon-shaped API for the M2 scenario. The list snapshot cursor
// models fixture state (the latest committed stream frame id) instead of a
// hardcoded value, so retention resyncs, same-cursor replays and audited
// detail reads are exercisable end to end.
//
// Task detail responses reuse the dedicated task-detail fixture data
// (shared run namespace, actor forest, mailbox, run logs) re-stamped per
// task id, so the real /tasks/:id console renders realistic content when
// the cockpit navigates to a task.
import { createTaskFixture, fixtureActorsFor, fixtureRunsFor, runLogReply } from './task-detail-fixture.mjs'

export const repo = 'ai-daming/clickvibe'
export const repoPath = '/api/v1/repos/' + repo + '/config'
export const managedErrorHeader = 'X-QA-Managed-Status'
const timestamp = '2026-12-05T03:00:00Z'

// Issue #421 multi-repo coverage: the attention-state tasks keep the
// primary repo (the cockpit's detail visit pins the primary issue key)
// while build/done carry a second project. Task count and endpoints stay
// unchanged; the project-filter option contract derives from this snapshot.
const secondaryRepo = 'ai-daming/clickvibe-site'
const tasks = [
  ['input', 'needs_input', 'Review build options', repo],
  ['merge', 'ready_to_merge', 'Ship cockpit', repo],
  ['reconcile', 'reconcile', 'Resolve branch state', repo],
  ['build', 'queued', 'Compile console', secondaryRepo],
  ['done', 'merged', 'Publish notes', secondaryRepo],
].map(([id, state, title, taskRepo], index) => ({
  id,
  issue_key: taskRepo + '#' + (index + 269),
  repo: taskRepo,
  issue_number: index + 269,
  title,
  state,
  branch: 'fixture/' + id,
  depends_on: [],
  review_rounds: 0,
  base_drift_rounds: 0,
  ci_repair_rounds: 0,
  consecutive_design_trips: 0,
  steering: [],
  revision: 1,
  created_at: timestamp,
  updated_at: timestamp,
}))

/**
 * Distinct nonempty task repos in snapshot order — the exact project-filter
 * option contract the M2 harness asserts (issue #421).
 */
export const taskRepos = Object.freeze([...new Set(tasks.map((task) => task.repo).filter((value) => value !== ''))])

export function statsSnapshot(range) {
  return {
    range,
    stats: {
      from: range === '7d' ? '2026-11-28T03:00:00Z' : '2026-11-05T03:00:00Z',
      throughput: 3,
      no_intervention_rate: 0.5,
      human_wait_to_agent_ratio: 0.5,
      human_wait_ms: 500,
      agent_duration_ms: 1000,
      average_review_rounds: 1.5,
      worker_token_share: 1,
      usage: [
        {
          repo,
          role: 'worker',
          backend: 'codex',
          model: 'fixture-model',
          tokens_in: range === '7d' ? 100 : 200,
          tokens_out: range === '7d' ? 20 : 40,
          duration_ms: 1000,
        },
      ],
    },
  }
}

async function readJSON(req) {
  const chunks = []
  for await (const chunk of req) chunks.push(chunk)
  return chunks.length === 0 ? null : JSON.parse(Buffer.concat(chunks).toString())
}

const KIND_BY_STATE = {
  needs_input: 'needs_input',
  ready_to_merge: 'ready_to_merge',
  reconcile: 'reconcile_required',
}

export function createM2Fixture(snapshot, authMetadata, sendJSON) {
  const connections = new Set()
  const requests = []
  let eventId = 10
  let attentionId = 30
  let revision = 1
  let capacity = snapshot.slots.capacity
  let drainMode = ''
  let config = { required_label: 'initial' }
  let configRevision = 1
  let stopped = false
  let holdNodeRead = false
  let holdTasksRead = false
  let holdDetailReads = false
  let holdRepoWrite = false
  let holdNodeWrite = false
  let detail503Left = 0
  let detail503Task = ''
  let tasks503Left = 0
  let retention = null
  const pendingNodeReads = []
  const pendingTasksReads = []
  const pendingDetailReads = []
  const pendingRepoWrites = []
  const pendingNodeWrites = []
  const attentions = new Map()
  // Read-only view over the shared task-detail fixture's run logs/prompts.
  const sharedRunLogs = createTaskFixture()

  const tag = () => '"qa-repo-' + configRevision + '"'
  const response = (res, code, message, status) => sendJSON(res, status, { error: { code, message } })
  const managedError = (res, status, code, message) => {
    // The harness converts only explicitly managed cases to Response errors.
    res.setHeader(managedErrorHeader, String(status))
    response(res, code, message, 200)
  }
  const taskById = (id) => tasks.find((task) => task.id === id)
  const attentionRecord = (task, id, status, prompt) => ({
    id,
    task_id: task.id,
    kind: KIND_BY_STATE[task.state] ?? task.state,
    status,
    prompt_text: prompt,
    revision: task.revision,
    external_refs: null,
    created_at: timestamp,
  })

  function writeFrame(id, name, payload) {
    const event = `id: ${id}\nevent: ${name}\ndata: ${JSON.stringify(payload)}\n\n`
    for (const connection of connections) connection.write(event)
  }

  function emit(name, payload) {
    eventId += 1
    writeFrame(eventId, name, payload)
    return eventId
  }

  // Parked replies stay answerable only while the console keeps the request
  // open: a cancelled GET (resync epoch cancel) must never be answered later
  // on a dead socket.
  function park(queue, res, path, reply) {
    const entry = { path, reply, alive: true }
    res.on('close', () => {
      entry.alive = false
    })
    queue.push(entry)
  }

  function releaseQueue(queue) {
    let released = 0
    for (const entry of queue.splice(0)) {
      if (!entry.alive) continue
      entry.reply()
      released += 1
    }
    return released
  }

  return async function handleM2(req, res, url) {
    const path = url.pathname + url.search
    const method = req.method
    if (path === '/qa/m2/state' && method === 'GET') {
      sendJSON(res, 200, {
        requests,
        config,
        etag: tag(),
        capacity,
        stopped,
        streams: connections.size,
        cursor: String(eventId),
        streamLastEventIds: requests
          .filter((request) => request.path === '/api/v1/events/stream')
          .map((request) => request.lastEventId),
        pendingReads: [...pendingTasksReads, ...pendingDetailReads].map((entry) => entry.path),
        pendingNodeReads: pendingNodeReads.length,
        pendingRepoWrites: pendingRepoWrites.length,
        pendingNodeWrites: pendingNodeWrites.length,
        draining: Boolean(drainMode),
        attentions: Object.fromEntries(
          [...attentions].map(([id, record]) => [id, { status: record.status, prompt_text: record.prompt_text }]),
        ),
      })
      return true
    }
    const controlBody = method === 'POST' && path.startsWith('/qa/m2/') ? await readJSON(req) : null
    if (path === '/qa/m2/release' && method === 'POST') {
      const target = controlBody?.target ?? 'all'
      let released = 0
      const drain = (flag, queue) => {
        if (target !== 'all' && target !== flag) return
        if (flag === 'node') holdNodeRead = false
        if (flag === 'tasks') holdTasksRead = false
        if (flag === 'detail') holdDetailReads = false
        if (flag === 'repoWrite') holdRepoWrite = false
        if (flag === 'nodeWrite') holdNodeWrite = false
        released += releaseQueue(queue)
      }
      drain('node', pendingNodeReads)
      drain('tasks', pendingTasksReads)
      drain('detail', pendingDetailReads)
      drain('repoWrite', pendingRepoWrites)
      drain('nodeWrite', pendingNodeWrites)
      sendJSON(res, 200, { released })
      return true
    }
    if (path === '/qa/m2/gate' && method === 'POST') {
      if (controlBody?.node !== undefined) holdNodeRead = Boolean(controlBody.node)
      if (controlBody?.tasks !== undefined) holdTasksRead = Boolean(controlBody.tasks)
      if (controlBody?.detail !== undefined) holdDetailReads = Boolean(controlBody.detail)
      if (controlBody?.repoWrite !== undefined) holdRepoWrite = Boolean(controlBody.repoWrite)
      if (controlBody?.nodeWrite !== undefined) holdNodeWrite = Boolean(controlBody.nodeWrite)
      sendJSON(res, 200, {
        held: { node: holdNodeRead, tasks: holdTasksRead, detail: holdDetailReads, repoWrite: holdRepoWrite },
      })
      return true
    }
    if (path === '/qa/m2/detail503' && method === 'POST') {
      // Opt-in transient read failures for one task's missing-prompt detail
      // GETs: the managed conversion keeps the network diagnostics empty
      // while the ledger records every real failed read.
      detail503Task = controlBody?.task ?? ''
      detail503Left = Number(controlBody?.count ?? 0)
      sendJSON(res, 200, { task: detail503Task, left: detail503Left })
      return true
    }
    if (path === '/qa/m2/tasks503' && method === 'POST') {
      // Opt-in transient list-read failures with the same managed-status
      // contract as detail503 above: browser diagnostics stay empty and the
      // ledger records every real failed read.
      tasks503Left = Number(controlBody?.count ?? 0)
      sendJSON(res, 200, { left: tasks503Left })
      return true
    }
    if (path === '/qa/m2/drain' && method === 'POST') {
      // Fixture-only drain state (no audited /api write, no stream frames):
      // the explicit capacity check reads the authoritative snapshot, which
      // now reflects this state.
      drainMode = controlBody?.on ? (controlBody.mode ?? 'stage') : ''
      sendJSON(res, 200, { draining: Boolean(drainMode), drain_mode: drainMode })
      return true
    }
    if (path === '/qa/m2/resync' && method === 'POST') {
      const previousCursor = String(eventId)
      // Retention resync: the daemon drops the stream window, ending every
      // live connection. Events the closed window never delivered are lost
      // for good; the fixture models one lost open attention that only the
      // authoritative detail endpoint still knows.
      for (const connection of [...connections]) connection.end()
      connections.clear()
      eventId += 1
      const lostFrame = eventId
      retention = { previousCursor, cursor: String(eventId) }
      const lostPrompt = 'Merge decision ' + lostFrame + ' (lost at resync)'
      const lost = attentionRecord(taskById('merge'), ++attentionId, 'open', lostPrompt)
      attentions.set('merge', lost)
      sendJSON(res, 200, {
        previousCursor,
        resyncCursor: retention.cursor,
        lostFrame,
        lostPrompt,
        lostAttentionId: lost.id,
      })
      return true
    }
    if (path === '/qa/m2/attention' && method === 'POST') {
      const task = taskById(controlBody?.task ?? '')
      if (!task) {
        response(res, 'unknown_task', 'Unknown task ' + (controlBody?.task ?? ''), 400)
        return true
      }
      const status = controlBody.status ?? 'open'
      if (status === 'open') {
        const record = attentionRecord(task, ++attentionId, 'open', controlBody.prompt ?? 'Open attention')
        attentions.set(task.id, record)
        if (controlBody.emit === false) {
          // Reserve the next frame id without delivering it: the harness
          // pins the reserved cursor and delivers it later via the replay.
          eventId += 1
          sendJSON(res, 200, { frame: eventId, attention: record })
          return true
        }
        const frame = emit('attention.changed', record)
        if (controlBody.close === true) {
          for (const connection of connections) connection.end()
        }
        sendJSON(res, 200, { frame, attention: record })
        return true
      }
      if (status === 'resolved') {
        const prior = attentions.get(task.id)
        if (!prior || prior.status !== 'open') {
          response(res, 'no_open_attention', 'No open attention to resolve for ' + task.id, 400)
          return true
        }
        const record = { ...prior, status: 'resolved' }
        attentions.delete(task.id)
        const frame = emit('attention.changed', record)
        sendJSON(res, 200, { frame, attention: record })
        return true
      }
      response(res, 'invalid_status', 'Expected attention status open or resolved', 400)
      return true
    }
    if (path === '/qa/m2/replay' && method === 'POST') {
      const task = taskById(controlBody?.task ?? '')
      const replayId = controlBody?.attentionId
      const prompt = controlBody?.prompt
      if (!task || typeof replayId !== 'number' || typeof prompt !== 'string') {
        response(res, 'invalid_replay', 'Expected task, attentionId and prompt', 400)
        return true
      }
      // An explicit frameId replays history verbatim (id at or below the
      // resume cursor); without one the stale payload rides a fresh frame.
      const historical = typeof controlBody.frameId === 'number'
      const frameId = historical ? controlBody.frameId : eventId + 1
      if (!historical) eventId += 1
      writeFrame(frameId, 'attention.changed', attentionRecord(task, replayId, 'open', prompt))
      sendJSON(res, 200, { frame: frameId })
      return true
    }
    if (path === '/qa/m2/emit' && method === 'POST') {
      if (connections.size === 0) {
        response(res, 'no_stream', 'Expected a connected stream', 400)
        return true
      }
      holdNodeRead = true
      revision += 1
      const changedAt = new Date(Date.parse(timestamp) + revision * 60000).toISOString()
      emit('task.updated', {
        ...tasks[3],
        state: 'running',
        title: 'Live build ' + revision,
        revision,
        updated_at: changedAt,
      })
      emit('attention.changed', {
        id: 100 + revision,
        task_id: 'input',
        kind: 'needs_input',
        status: 'open',
        prompt_text: 'Live prompt ' + revision,
        revision: 1,
        external_refs: null,
        created_at: changedAt,
      })
      // Real heartbeats omit runner counts and the rest of the node snapshot.
      emit('node.heartbeat', {
        node_id: snapshot.node_id,
        healthy: true,
        slots: { used: revision, capacity },
        draining: false,
        drain_mode: '',
        ts: new Date().toISOString(),
      })
      sendJSON(res, 200, { revision })
      return true
    }
    if (!path.startsWith('/api/')) return false

    const idempotencyKey = req.headers['idempotency-key'] ?? null
    const ifMatch = req.headers['if-match'] ?? null
    const lastEventId = req.headers['last-event-id'] ?? null
    const body = method === 'GET' ? null : await readJSON(req)
    requests.push({ method, path, ...authMetadata(req), idempotencyKey, ifMatch, lastEventId, body })
    if (method !== 'GET' && !idempotencyKey) {
      response(res, 'missing_key', 'Expected an Idempotency-Key', 400)
      return true
    }

    // Authenticated, fixture-only flattened detail: task fields inline plus
    // the open attention read in the same store transaction — matching open
    // attention, or an explicit null when the task has none.
    const detailMatch = method === 'GET' ? url.pathname.match(/^\/api\/v1\/tasks\/([^/]+)$/) : null
    if (detailMatch) {
      const id = decodeURIComponent(detailMatch[1])
      if (detail503Left > 0 && id === detail503Task) {
        detail503Left -= 1
        managedError(res, 503, 'unavailable', 'fixture detail temporarily unavailable\n' + 'secret=' + REDACTION_PROBE)
        return true
      }
      const reply = () => {
        const task = taskById(id)
        if (!task) {
          response(res, 'not_found', 'Unknown task ' + id, 404)
          return
        }
        sendJSON(res, 200, { ...task, runs: fixtureRunsFor(id), attention: attentions.get(id) ?? null })
      }
      if (holdDetailReads) park(pendingDetailReads, res, path, reply)
      else reply()
      return true
    }

    // Actor/mailbox snapshot for the detail page's actor panel, projected
    // onto the serving task like the daemon would.
    const actorsMatch = method === 'GET' ? url.pathname.match(/^\/api\/v1\/tasks\/([^/]+)\/actors$/) : null
    if (actorsMatch) {
      const id = decodeURIComponent(actorsMatch[1])
      if (!taskById(id)) {
        response(res, 'not_found', 'Unknown task ' + id, 404)
        return true
      }
      sendJSON(res, 200, fixtureActorsFor(id))
      return true
    }

    // Run log pages/prompts for the detail page's log panel, served from the
    // shared task-detail fixture data under the same paging contract.
    const logsMatch = method === 'GET' ? url.pathname.match(/^\/api\/v1\/tasks\/([^/]+)\/runs\/(\d+)\/logs$/) : null
    if (logsMatch) {
      const id = decodeURIComponent(logsMatch[1])
      const reply = taskById(id) === undefined ? null : runLogReply(sharedRunLogs, Number(logsMatch[2]), url)
      if (reply === null) {
        response(res, 'not_found', 'Unknown task or run', 404)
        return true
      }
      res.writeHead(reply.status, { ...reply.headers, 'Content-Length': Buffer.byteLength(reply.body) })
      res.end(reply.body)
      return true
    }

    switch (method + ' ' + path) {
      case 'GET /api/v1/events/stream': {
        if (retention !== null) {
          if (lastEventId !== retention.previousCursor) {
            response(res, 'unexpected_cursor', 'Expected the previous stream cursor', 400)
            break
          }
          const payload =
            'retry: 3000\n\n' +
            'event: resync\ndata: ' +
            JSON.stringify({ reason: 'cursor_outside_window', stream_cursor: retention.cursor }) +
            '\n\n'
          retention = null
          res.writeHead(200, {
            'Content-Type': 'text/event-stream',
            'Cache-Control': 'no-cache',
            'Content-Length': Buffer.byteLength(payload),
            'X-QA-Retention-Resync': '1',
          })
          res.end(payload)
          break
        }
        res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache' })
        res.write(': connected\n\n')
        connections.add(res)
        const keepAlive = setInterval(() => res.write(': keep-alive\n\n'), 1000)
        res.on('close', () => {
          clearInterval(keepAlive)
          connections.delete(res)
        })
        break
      }
      case 'GET /api/v1/tasks': {
        // The cursor models fixture state so a staged commit cannot hand the
        // console a stale window for free. The actual served cursor is
        // recorded on the request's ledger entry.
        const ledgerIndex = requests.length - 1
        const reply = () => {
          if (tasks503Left > 0) {
            tasks503Left -= 1
            managedError(
              res,
              503,
              'unavailable',
              'fixture tasks read temporarily unavailable\n' + 'secret=' + REDACTION_PROBE,
            )
            return
          }
          const cursor = String(eventId)
          requests[ledgerIndex].streamCursor = cursor
          sendJSON(res, 200, { tasks, stream_cursor: cursor })
        }
        if (holdTasksRead) park(pendingTasksReads, res, path, reply)
        else reply()
        break
      }
      case 'GET /api/v1/node/info': {
        const reply = () =>
          sendJSON(res, 200, {
            ...snapshot,
            unattached_runners: 2,
            slots: { used: 1, capacity: drainMode ? 0 : capacity },
            draining: Boolean(drainMode),
            drain_mode: drainMode,
          })
        // A partial heartbeat intentionally triggers an authoritative GET.
        // Park it so the harness can observe the streamed slots first.
        if (holdNodeRead) park(pendingNodeReads, res, path, reply)
        else reply()
        break
      }
      case 'GET /api/v1/stats?range=7d':
      case 'GET /api/v1/stats?range=30d':
        sendJSON(res, 200, statsSnapshot(url.searchParams.get('range')))
        break
      case 'POST /api/v1/node/drain':
        if (body?.mode !== 'stage' && body?.mode !== 'task') {
          response(res, 'invalid_mode', 'Expected stage or task', 400)
          break
        }
        drainMode = body.mode
        sendJSON(res, 200, { draining: true, drain_mode: drainMode })
        break
      case 'POST /api/v1/node/undrain':
        drainMode = ''
        sendJSON(res, 200, { draining: false, drain_mode: '' })
        break
      case 'POST /api/v1/discovery/scan':
        sendJSON(res, 202, { status: 'queued' })
        break
      case 'POST /api/v1/node/shutdown?kill_runners=true':
        stopped = true
        sendJSON(res, 202, { shutting_down: true })
        break
      case 'PUT /api/v1/node/config': {
        // Parked replies keep the held-write verdict captured at park time:
        // releasing the gate must not turn the answer into a success.
        const parkedFailed = holdNodeWrite
        const respond = () => {
          // The write commits before the simulated lost response: the
          // outcome is ambiguous, the state change is real (parked-500).
          capacity = body.max_concurrent_tasks
          if (parkedFailed) {
            managedError(res, 500, 'internal_error', 'fixture capacity storage failure\n' + 'secret=' + REDACTION_PROBE)
            return
          }
          sendJSON(res, 200, { max_concurrent_tasks: capacity, etag: '"qa-capacity"' })
        }
        if (holdNodeWrite) park(pendingNodeWrites, res, path, respond)
        else respond()
        break
      }
      case 'GET ' + repoPath:
        res.setHeader('ETag', tag())
        sendJSON(res, 200, { repo, config, etag: tag() })
        break
      case 'PUT ' + repoPath: {
        const respond = () => {
          if (body.required_label === 'conflicting-draft' && ifMatch === tag()) {
            config = { required_label: 'external-change' }
            configRevision += 1
          }
          if (ifMatch !== tag()) {
            managedError(res, 409, 'conflict', 'state or configuration changed')
            return
          }
          if (body.required_label === 'bad-draft') {
            managedError(res, 400, 'invalid_request', 'fixture rejected label for ' + 'secret=' + REDACTION_PROBE)
            return
          }
          if (body.required_label === 'uncertain-draft') {
            managedError(res, 500, 'internal_error', 'fixture storage error for ' + 'secret=' + REDACTION_PROBE)
            return
          }
          if (body.required_label === 'parked-500') {
            // The write commits before the simulated lost response: the
            // outcome is ambiguous, the state change is real.
            config = { ...config, ...body }
            configRevision += 1
            managedError(res, 500, 'internal_error', 'fixture storage error for ' + 'secret=' + REDACTION_PROBE)
            return
          }
          config = { ...config, ...body }
          configRevision += 1
          res.setHeader('ETag', tag())
          sendJSON(res, 200, { repo, config, etag: tag() })
        }
        if (holdRepoWrite) park(pendingRepoWrites, res, path, respond)
        else respond()
        break
      }
      default:
        response(res, 'not_found', 'Unexpected M2 request: ' + method + ' ' + path, 404)
    }
    return true
  }
}
