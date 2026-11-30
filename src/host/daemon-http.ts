import type { IncomingMessage, ServerResponse } from 'node:http'
import { normalizeRepoRef } from '../config/daemon-nodes.ts'
import { DaemonNodeClient, type DaemonProxy, ownershipHttpStatus, proxyNodeEvents } from './daemon-proxy.ts'
import { handleNodesHttp } from './daemon-nodes-http.ts'
import { handleRepoConfigOp } from './daemon-repo-config-http.ts'
import { checkLegacyWriteGuard, readLegacyHistory, readLegacyWishDetail } from './legacy-wishes.ts'
import {
  type DaemonHttpDeps,
  designatedRepo,
  exactIntakeSummary,
  handleDiagnostics,
  handleModels,
  handleWorkspaceRepo,
  isRecord,
  type IntakeSummaryLike,
  parseUpstreamJson,
  readJson,
  resolveIdempotencyKey,
  safeSegment,
  sanitizeLocalError,
  sendJson,
  type UpstreamParse,
} from './daemon-http-shared.ts'

export const DAEMON_API_PREFIX = '/clickvibe/api'

/**
 * Host HTTP surface (#193): snapshot aggregation, SSE proxy, read-only legacy
 * history, and an op-based validated transport (paths built from validated
 * fields, never arbitrary forwarding). Upstream contract JSON objects
 * round-trip; non-JSON upstream bodies become generic failures.
 *
 * - GET  /clickvibe/api/daemon/snapshot?repo=&limit=
 * - GET  /clickvibe/api/daemon/events?node=<id>&after=<stream_cursor>   (SSE)
 * - GET  /clickvibe/api/daemon/workspace-repo?path=<absolute path>     (#195)
 * - GET  /clickvibe/api/legacy/wishes | /legacy/wishes/detail?wish_id=
 * - GET  /clickvibe/api/models?driver=&refresh=1 | /diagnostics
 * - POST /clickvibe/api/daemon/request  (op-based)
 */
export async function handleDaemonHttp(
  req: IncomingMessage,
  res: ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps = {},
): Promise<void> {
  const method = req.method ?? 'GET'
  const url = new URL(req.url ?? '/', 'http://127.0.0.1')
  const subPath = url.pathname.startsWith(DAEMON_API_PREFIX)
    ? url.pathname.slice(DAEMON_API_PREFIX.length)
    : url.pathname

  try {
    if (method === 'GET' && subPath === '/daemon/snapshot') {
      const repo = url.searchParams.get('repo') ?? undefined
      const limitRaw = Number(url.searchParams.get('limit'))
      const limit = Number.isInteger(limitRaw) && limitRaw > 0 && limitRaw <= 200 ? limitRaw : undefined
      const snapshot = await proxy.aggregateSnapshot({ repo, limit })
      return sendJson(res, 200, snapshot)
    }

    if (method === 'GET' && subPath === '/daemon/events') {
      const nodeId = url.searchParams.get('node')?.trim() ?? ''
      if (!nodeId || !proxy.listNodeIds().includes(nodeId)) {
        return sendJson(res, 400, { error: { code: 'invalid_request', message: 'unknown or missing node id' } })
      }
      const client = proxy.clientFor(nodeId)
      if (!client) return sendJson(res, 404, { error: { code: 'not_found', message: 'node not configured' } })
      const lastEventIdHeader = req.headers['last-event-id']
      const lastEventId = Array.isArray(lastEventIdHeader) ? lastEventIdHeader[0] : lastEventIdHeader
      const after = url.searchParams.get('after') ?? undefined
      return proxyNodeEvents(res, client, { lastEventId: lastEventId ?? undefined, after })
    }

    if (method === 'GET' && subPath === '/legacy/wishes') {
      const history = readLegacyHistory(deps.homeDir)
      return sendJson(res, history.ok ? 200 : 404, history)
    }

    if (method === 'GET' && subPath === '/legacy/wishes/detail') {
      const wishId = url.searchParams.get('wish_id')?.trim() ?? ''
      if (!wishId || !/^[\w:-]+$/.test(wishId)) {
        return sendJson(res, 400, {
          error: { code: 'invalid_request', message: 'wish_id query parameter is required' },
        })
      }
      const history = readLegacyWishDetail(wishId, deps.homeDir)
      return sendJson(res, history.ok ? 200 : 404, history)
    }

    if (method === 'GET' && subPath === '/daemon/workspace-repo') {
      return await handleWorkspaceRepo(res, url, deps)
    }
    if (subPath === '/daemon/nodes') return await handleNodesHttp(req, res, { homeDir: deps.homeDir })

    if (method === 'GET' && subPath === '/models') return await handleModels(res, url, deps)
    if (method === 'GET' && subPath === '/diagnostics') return await handleDiagnostics(res, deps)

    if (method === 'POST' && subPath === '/daemon/request') {
      return await handleForwardedRequest(req, res, proxy, deps)
    }

    return sendJson(res, 404, { error: { code: 'not_found', message: `Unknown endpoint: ${method} ${subPath}` } })
  } catch (error) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: sanitizeLocalError(error) } })
  }
}

const TASK_ACTIONS = new Set(['resume', 'resolve_unmerged', 'approve_merge', 'cancel', 'retry_discovery'])

/** Contract TaskId path param is the global id "{node_id}:{local_id}". */
function splitGlobalTaskId(
  globalTaskId: unknown,
  configuredIds: string[],
): { nodeId: string; localId: string } | undefined {
  if (typeof globalTaskId !== 'string') return undefined
  const idx = globalTaskId.indexOf(':')
  if (idx <= 0 || idx === globalTaskId.length - 1) return undefined
  const nodeId = globalTaskId.slice(0, idx)
  const localId = globalTaskId.slice(idx + 1)
  if (!configuredIds.includes(nodeId)) return undefined
  if (!safeSegment(localId, /^[\w][\w.-]*$/)) return undefined
  return { nodeId, localId }
}

async function handleForwardedRequest(
  req: IncomingMessage,
  res: ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps,
): Promise<void> {
  const body = (await readJson(req)) as Record<string, unknown>
  const op = typeof body.op === 'string' ? body.op : ''
  const idempotency = resolveIdempotencyKey(req, body)
  if (typeof idempotency === 'object') {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: idempotency.message } })
  }
  const idempotencyKey = idempotency ?? undefined

  switch (op) {
    case 'task_get':
    case 'task_reply':
    case 'task_steer':
    case 'task_action':
      return handleTaskOp(res, proxy, deps, op, body, idempotencyKey)
    case 'repo_config_get':
    case 'repo_config_put':
      return handleRepoConfigOp(res, proxy, deps, op, body, idempotencyKey)
    case 'intake_create':
    case 'intake_messages':
    case 'intake_promote':
      return handleIntakeOp(res, proxy, deps, op, body, idempotencyKey)
    case 'issue_tree':
    case 'sub_issues_batch':
      return handleIssueOp(res, proxy, deps, op, body, idempotencyKey)
    case 'stats':
      return handleStatsOp(res, proxy, body)
    default:
      return sendJson(res, 400, { error: { code: 'invalid_request', message: 'unknown operation' } })
  }
}

function taskIdPath(parsed: { nodeId: string; localId: string }): string {
  return encodeURIComponent(`${parsed.nodeId}:${parsed.localId}`)
}

/** Fresh ownership resolution; returns the pinned client built from the resolved config. */
async function resolveOwner(
  res: ServerResponse,
  proxy: DaemonProxy,
  repoRef: string,
): Promise<DaemonNodeClient | undefined> {
  const resolution = await proxy.resolveOwnershipFresh(repoRef)
  if (resolution.kind !== 'single') {
    const { status, body } = ownershipHttpStatus(resolution)
    sendJson(res, status, body)
    return undefined
  }
  return new DaemonNodeClient(resolution.node.config)
}

function guardLegacyInFlight(res: ServerResponse, repoRef: string, deps: DaemonHttpDeps): boolean {
  const guard = checkLegacyWriteGuard(repoRef, deps.homeDir)
  if (guard.status === 'safe') return true
  if (guard.status === 'unknown') {
    sendJson(res, 503, { error: { code: 'legacy_state_unknown', message: guard.reason } })
    return false
  }
  sendJson(res, 409, { error: { code: 'legacy_in_flight', message: guard.reason, legacy_wish_id: guard.wish_id } })
  return false
}

/** Task ops: the global id prefix is authoritative for node selection; mutations verify the actual task. */
async function handleTaskOp(
  res: ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps,
  op: string,
  body: Record<string, unknown>,
  idempotencyKey: string | undefined,
): Promise<void> {
  const parsed = splitGlobalTaskId(body.global_task_id, proxy.listNodeIds())
  if (!parsed) {
    return sendJson(res, 400, {
      error: { code: 'invalid_request', message: 'global_task_id must be <configured-node-id>:<local id>' },
    })
  }
  const designated = designatedRepo(body)
  if (!designated) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: 'owner and repo are required' } })
  }
  if (op !== 'task_get') {
    // Mutations verify the actual upstream task identity + repo before dispatch.
    const client = proxy.clientFor(parsed.nodeId)
    if (!client) return sendJson(res, 503, { error: { code: 'owner_unavailable', message: 'node not routable' } })
    let actualTask: Record<string, unknown>
    try {
      const upstream = await client.forward('GET', `/api/v1/tasks/${taskIdPath(parsed)}`)
      if (upstream.status >= 500) {
        // Upstream 5xx (e.g. offline node) is owner_unavailable: 503, no POST follows.
        return sendJson(res, 503, { error: { code: 'owner_unavailable', message: 'owner node unavailable' } })
      }
      if (upstream.status === 404) {
        return sendJson(res, 404, { error: { code: 'not_found', message: 'task not found on owner node' } })
      }
      const parsedBody: UpstreamParse = await parseUpstreamJson(upstream)
      if (!parsedBody.ok || typeof parsedBody.json.repo !== 'string') {
        return sendJson(res, 502, {
          error: { code: 'upstream_error', message: 'upstream returned unexpected task shape' },
        })
      }
      actualTask = parsedBody.json
    } catch {
      return sendJson(res, 503, { error: { code: 'owner_unreachable', message: 'owner node unreachable' } })
    }
    if (actualTask.global_task_id !== `${parsed.nodeId}:${parsed.localId}` || typeof actualTask.repo !== 'string') {
      return sendJson(res, 502, { error: { code: 'upstream_error', message: 'upstream task identity unverifiable' } })
    }
    if (normalizeRepoRef(actualTask.repo) !== normalizeRepoRef(designated.repoRef)) {
      return sendJson(res, 409, {
        error: { code: 'repo_mismatch', message: 'task belongs to a different repo than the designated one' },
      })
    }
    const owner = await resolveOwner(res, proxy, designated.repoRef)
    if (!owner) return
    if (owner.config.id !== parsed.nodeId) {
      return sendJson(res, 409, {
        error: { code: 'ambiguous_ownership', message: 'task node is not the current repo owner; refusing to write' },
      })
    }
    // Config-reload TOCTOU: the write must go to the same base URL the checks used.
    const currentClient = proxy.clientFor(parsed.nodeId)
    if (!currentClient || currentClient.config.baseUrl !== owner.config.baseUrl) {
      return sendJson(res, 503, {
        error: { code: 'owner_unavailable', message: 'node config changed during routing; retry with fresh state' },
      })
    }
    if (!guardLegacyInFlight(res, designated.repoRef, deps)) return
    const action = op === 'task_action' ? safeSegment(body.action) : undefined
    if (op === 'task_action' && (!action || !TASK_ACTIONS.has(action))) {
      return sendJson(res, 400, { error: { code: 'invalid_action', message: 'unknown action' } })
    }
    const suffix = op === 'task_action' ? `/actions/${action}` : op === 'task_reply' ? '/reply' : '/steer'
    return forwardToNode(
      res,
      owner,
      'POST',
      `/api/v1/tasks/${taskIdPath(parsed)}${suffix}`,
      body.payload ?? {},
      idempotencyKey,
    )
  }
  const client = proxy.clientFor(parsed.nodeId)
  if (!client) return sendJson(res, 503, { error: { code: 'owner_unavailable', message: 'node not routable' } })
  return forwardToNode(res, client, 'GET', `/api/v1/tasks/${taskIdPath(parsed)}`)
}

async function handleIntakeOp(
  res: ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps,
  op: string,
  body: Record<string, unknown>,
  idempotencyKey: string | undefined,
): Promise<void> {
  const designated = designatedRepo(body)
  if (!designated) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: 'owner and repo are required' } })
  }
  const owner = await resolveOwner(res, proxy, designated.repoRef)
  if (!owner) return

  if (op === 'intake_create') {
    const payload = body.payload
    if (
      !isRecord(payload) ||
      typeof payload.repo !== 'string' ||
      normalizeRepoRef(payload.repo) !== normalizeRepoRef(designated.repoRef)
    ) {
      return sendJson(res, 400, {
        error: { code: 'invalid_request', message: 'payload.repo must match the designated repo' },
      })
    }
    if (!guardLegacyInFlight(res, designated.repoRef, deps)) return
    return forwardToNode(res, owner, 'POST', '/api/v1/intakes', payload, idempotencyKey)
  }

  // messages/promote: exact intake_id ownership lookup on the same owner
  // client we forward through (the default collecting-only snapshot cannot
  // see frozen/final intakes, so a retry after 202/restart would otherwise
  // 404). Repo/session mismatches fail closed as generic 404; no leak.
  const intakeId = safeSegment(body.intake_id, /^[1-9][0-9]{0,18}$/)
  if (!intakeId || BigInt(intakeId) > 9223372036854775807n) {
    return sendJson(res, 400, {
      error: {
        code: 'invalid_request',
        message: 'intake_id must be a positive decimal id within the SQLite INTEGER range',
      },
    })
  }
  const session = body.dsh_session_id
  if (session !== undefined && (typeof session !== 'string' || !session.trim())) {
    return sendJson(res, 400, {
      error: { code: 'invalid_request', message: 'dsh_session_id must be a non-blank string' },
    })
  }
  const payload = isRecord(body.payload) ? body.payload : undefined
  if (op === 'intake_promote' && payload?.parent_issue !== undefined) {
    const parent = payload.parent_issue
    if (
      !isRecord(parent) ||
      typeof parent.owner !== 'string' ||
      typeof parent.repo !== 'string' ||
      normalizeRepoRef(`${parent.owner}/${parent.repo}`) !== normalizeRepoRef(designated.repoRef)
    ) {
      return sendJson(res, 400, {
        error: { code: 'invalid_request', message: 'payload.parent_issue must belong to the designated repo' },
      })
    }
  }
  let intake: IntakeSummaryLike | undefined
  try {
    const page = await owner.getTasks({ repo: designated.repoRef, limit: 1, intakeId })
    intake = exactIntakeSummary(page, intakeId)
  } catch {
    return sendJson(res, 503, {
      error: { code: 'owner_unreachable', message: 'owner node unreachable while verifying intake' },
    })
  }
  const intakeStatus = intake?.status
  // Defensive: even if upstream ignored the repo filter, the returned summary
  // must be a DSH intake of the designated repo (and session, when supplied).
  if (
    !intake ||
    !intakeStatus ||
    intake.channel !== 'dsh' ||
    normalizeRepoRef(intake.repo) !== normalizeRepoRef(designated.repoRef) ||
    (session !== undefined && intake.dsh_session_id !== session)
  ) {
    return sendJson(res, 404, { error: { code: 'not_found', message: 'intake not found on owner node for this repo' } })
  }
  // Frozen/final: append refused outright; Promote re-enters
  // collecting/promoting/promoted (the durable attempt reconciles retries).
  if (op === 'intake_messages' && intakeStatus !== 'collecting') {
    return sendJson(res, 409, {
      error: { code: 'invalid_state', message: `intake is ${intakeStatus}; content is frozen` },
    })
  }
  if (op === 'intake_promote' && !['collecting', 'promoting', 'promoted'].includes(intakeStatus)) {
    return sendJson(res, 409, {
      error: { code: 'invalid_state', message: `intake is ${intakeStatus}; promote refused` },
    })
  }
  if (!guardLegacyInFlight(res, designated.repoRef, deps)) return
  const target = `/api/v1/intakes/${encodeURIComponent(intakeId)}${op === 'intake_promote' ? '/promote' : '/messages'}`
  return forwardToNode(res, owner, 'POST', target, payload ?? {}, idempotencyKey)
}

async function handleIssueOp(
  res: ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps,
  op: string,
  body: Record<string, unknown>,
  idempotencyKey: string | undefined,
): Promise<void> {
  const designated = designatedRepo(body)
  if (!designated) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: 'owner and repo are required' } })
  }
  const num = Number(body.number)
  if (!Number.isInteger(num) || num <= 0 || num > 2_147_483_647) {
    return sendJson(res, 400, {
      error: { code: 'invalid_request', message: 'positive integer issue number is required' },
    })
  }
  const owner = await resolveOwner(res, proxy, designated.repoRef)
  if (!owner) return
  if (op === 'sub_issues_batch' && !guardLegacyInFlight(res, designated.repoRef, deps)) return
  const encoded = `${encodeURIComponent(designated.owner)}/${encodeURIComponent(designated.repo)}/${num}`
  const target = op === 'issue_tree' ? `/api/v1/issues/${encoded}/tree` : `/api/v1/issues/${encoded}/sub-issues/batch`
  return forwardToNode(
    res,
    owner,
    op === 'issue_tree' ? 'GET' : 'POST',
    target,
    op === 'issue_tree' ? undefined : (body.payload ?? {}),
    idempotencyKey,
  )
}

async function handleStatsOp(res: ServerResponse, proxy: DaemonProxy, body: Record<string, unknown>): Promise<void> {
  const range = typeof body.range === 'string' && ['7d', '30d'].includes(body.range) ? body.range : '7d'
  const search = new URLSearchParams({ range })
  if (body.repo !== undefined && body.repo !== null && body.repo !== '') {
    const designated = designatedRepo({ repo: body.repo })
    if (!designated) {
      return sendJson(res, 400, { error: { code: 'invalid_request', message: 'invalid repo reference' } })
    }
    const owner = await resolveOwner(res, proxy, designated.repoRef)
    if (!owner) return
    search.set('repo', designated.repoRef)
    return forwardToNode(res, owner, 'GET', `/api/v1/stats?${search.toString()}`)
  }
  // Node stats: explicit node selection (cross-node aggregation is a later issue).
  const nodeId = typeof body.node === 'string' ? body.node : ''
  const client = nodeId ? proxy.clientFor(nodeId) : undefined
  if (!client) {
    return sendJson(res, 400, {
      error: { code: 'invalid_request', message: 'stats requires repo (owner-routed) or an explicit configured node' },
    })
  }
  return forwardToNode(res, client, 'GET', `/api/v1/stats?${search.toString()}`)
}

/** Dispatches to an already-validated, pinned owner client (never re-resolves config). */
async function forwardToNode(
  res: ServerResponse,
  client: DaemonNodeClient,
  method: 'GET' | 'POST' | 'PUT',
  target: string,
  payload?: unknown,
  idempotencyKey?: string,
): Promise<void> {
  try {
    const upstream = await client.forward(method, target, payload, idempotencyKey)
    const replayHeader = upstream.headers.get('idempotent-replay')
    const parsed = await parseUpstreamJson(upstream)
    if (parsed.ok) return sendJson(res, upstream.status, parsed.json, replayHeader ?? undefined)
    return sendJson(res, 502, parsed.errorBody, replayHeader ?? undefined)
  } catch {
    return sendJson(res, 503, { error: { code: 'owner_unreachable', message: 'owner node unreachable' } })
  }
}
