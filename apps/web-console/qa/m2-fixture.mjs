// Mutable daemon-shaped API for the M2 scenario. Snapshots stay at the
// original task cursor so a visible live update cannot come from a GET.
export const repo = 'ai-daming/clickvibe'
export const repoPath = '/api/v1/repos/' + repo + '/config'
export const managedErrorHeader = 'X-QA-Managed-Status'
const timestamp = '2026-12-05T03:00:00Z'

const tasks = [
  ['input', 'needs_input', 'Review build options'],
  ['merge', 'ready_to_merge', 'Ship cockpit'],
  ['reconcile', 'reconcile', 'Resolve branch state'],
  ['build', 'queued', 'Compile console'],
  ['done', 'merged', 'Publish notes'],
].map(([id, state, title], index) => ({
  id,
  issue_key: repo + '#' + (index + 269),
  repo,
  issue_number: index + 269,
  title,
  state,
  branch: 'fixture/' + id,
  depends_on: null,
  review_rounds: 0,
  base_drift_rounds: 0,
  ci_repair_rounds: 0,
  consecutive_design_trips: 0,
  steering: null,
  revision: 1,
  created_at: timestamp,
  updated_at: timestamp,
}))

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

export function createM2Fixture(snapshot, bearer, sendJSON) {
  const connections = new Set()
  const requests = []
  let eventId = 10
  let revision = 1
  let capacity = snapshot.slots.capacity
  let drainMode = ''
  let config = { required_label: 'initial' }
  let configRevision = 1
  let stopped = false
  let holdNodeRead = false
  const pendingNodeReads = []

  const tag = () => '"qa-repo-' + configRevision + '"'
  const response = (res, code, message, status) => sendJSON(res, status, { error: { code, message } })
  const managedError = (res, status, code, message) => {
    // The harness converts only explicitly managed cases to Response errors.
    res.setHeader(managedErrorHeader, String(status))
    response(res, code, message, 200)
  }

  function emit(name, payload) {
    eventId += 1
    const event = `id: ${eventId}\nevent: ${name}\ndata: ${JSON.stringify(payload)}\n\n`
    for (const connection of connections) connection.write(event)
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
        pendingNodeReads: pendingNodeReads.length,
      })
      return true
    }
    if (path === '/qa/m2/release' && method === 'POST') {
      holdNodeRead = false
      for (const reply of pendingNodeReads.splice(0)) reply()
      sendJSON(res, 200, { released: true })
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

    const authorization = req.headers.authorization ?? null
    const idempotencyKey = req.headers['idempotency-key'] ?? null
    const ifMatch = req.headers['if-match'] ?? null
    const body = method === 'GET' ? null : await readJSON(req)
    requests.push({ method, path, authorization, idempotencyKey, ifMatch, body })
    if (authorization !== bearer) {
      response(res, 'unauthorized', 'Expected the fixture Bearer token', 401)
      return true
    }
    if (method !== 'GET' && !idempotencyKey) {
      response(res, 'missing_key', 'Expected an Idempotency-Key', 400)
      return true
    }

    switch (method + ' ' + path) {
      case 'GET /api/v1/events/stream': {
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
      case 'GET /api/v1/tasks':
        sendJSON(res, 200, { tasks, stream_cursor: '10' })
        break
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
        if (holdNodeRead) pendingNodeReads.push(reply)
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
      case 'PUT /api/v1/node/config':
        capacity = body.max_concurrent_tasks
        sendJSON(res, 200, { max_concurrent_tasks: capacity, etag: '"qa-capacity"' })
        break
      case 'GET ' + repoPath:
        res.setHeader('ETag', tag())
        sendJSON(res, 200, { repo, config, etag: tag() })
        break
      case 'PUT ' + repoPath:
        if (body.required_label === 'conflicting-draft' && ifMatch === tag()) {
          config = { required_label: 'external-change' }
          configRevision += 1
        }
        if (ifMatch !== tag()) {
          managedError(res, 409, 'conflict', 'state or configuration changed')
          break
        }
        if (body.required_label === 'bad-draft') {
          managedError(res, 400, 'invalid_request', 'fixture rejected label for ' + bearer)
          break
        }
        if (body.required_label === 'uncertain-draft') {
          managedError(res, 500, 'internal_error', 'fixture storage error for ' + bearer)
          break
        }
        config = { ...config, ...body }
        configRevision += 1
        res.setHeader('ETag', tag())
        sendJSON(res, 200, { repo, config, etag: tag() })
        break
      default:
        response(res, 'not_found', 'Unexpected M2 request: ' + method + ' ' + path, 404)
    }
    return true
  }
}
