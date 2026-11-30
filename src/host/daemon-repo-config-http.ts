import { DaemonNodeClient, type DaemonProxy, ownershipHttpStatus } from './daemon-proxy.ts'
import { checkLegacyWriteGuard } from './legacy-wishes.ts'
import {
  type DaemonHttpDeps,
  designatedRepo,
  parseUpstreamJson,
  sanitizeLocalError,
  sendJson,
} from './daemon-http-shared.ts'

/**
 * #196 repo_config host ops with expected-node/endpoint pinning.
 *
 * - `expected_node` (optional, old callers compatible) must match the freshly
 *   pinned owner's real DaemonNodeClient config id, else 409.
 * - `expected_endpoint` (optional, sent by the settings UI when the snapshot
 *   has an endpoint) must strictly equal the pinned client's base URL.
 * - Optional `if_match` (validated quoted strong tag) is forwarded once as an
 *   HTTP If-Match header; a successful GET/PUT relays the upstream ETag
 *   response header. 412 (conflict) passes through unchanged — the backend
 *   parse_upsert validates the PUT body, no host-side duplicate validation.
 * - Old callers' PUT semantics preserved: omitted/null payload forwards as {}.
 */

const IF_MATCH_PATTERN = /^"[0-9a-fA-F]{64}"$/ // quoted strong SHA-256 tag

export async function handleRepoConfigOp(
  res: import('node:http').ServerResponse,
  proxy: DaemonProxy,
  deps: DaemonHttpDeps,
  op: string,
  body: Record<string, unknown>,
  idempotencyKey: string | undefined,
): Promise<void> {
  try {
    const designated = designatedRepo(body)
    if (!designated) {
      return sendJson(res, 400, { error: { code: 'invalid_request', message: 'owner and repo are required' } })
    }
    const resolution = await proxy.resolveOwnershipFresh(designated.repoRef)
    if (resolution.kind !== 'single') {
      const { status, body: errBody } = ownershipHttpStatus(resolution)
      return sendJson(res, status, errBody)
    }
    // Freshly pinned owner client: its public config id / base URL are authoritative.
    const owner = new DaemonNodeClient(resolution.node.config)
    if (body.expected_node !== undefined && body.expected_node !== owner.config.id) {
      return sendJson(res, 409, {
        error: {
          code: 'expected_node_mismatch',
          message: `repo is now owned by '${owner.config.id}', not the expected node; refusing to continue`,
        },
      })
    }
    if (body.expected_endpoint !== undefined && body.expected_endpoint !== owner.config.baseUrl) {
      return sendJson(res, 409, {
        error: {
          code: 'expected_node_mismatch',
          message: 'node endpoint changed; refusing to continue with a stale pinned target',
        },
      })
    }
    let ifMatch: string | undefined
    if (body.if_match !== undefined) {
      if (typeof body.if_match !== 'string' || !IF_MATCH_PATTERN.test(body.if_match)) {
        return sendJson(res, 400, {
          error: { code: 'invalid_request', message: 'if_match must be a quoted strong etag' },
        })
      }
      ifMatch = body.if_match
    }
    let payload: unknown
    if (op === 'repo_config_put') {
      // Old callers: omitted/null payload forwarded as {}; the daemon
      // parse_upsert is the strict validator (no host-side duplicate).
      payload = body.payload ?? {}
      const guard = checkLegacyWriteGuard(designated.repoRef, deps.homeDir)
      if (guard.status === 'unknown') {
        return sendJson(res, 503, { error: { code: 'legacy_state_unknown', message: guard.reason } })
      }
      if (guard.status !== 'safe') {
        return sendJson(res, 409, {
          error: { code: 'legacy_in_flight', message: guard.reason, legacy_wish_id: guard.wish_id },
        })
      }
    }
    const target = `/api/v1/repos/${encodeURIComponent(designated.owner)}/${encodeURIComponent(designated.repo)}/config`
    return await forwardToNode(
      res,
      owner,
      op === 'repo_config_put' ? 'PUT' : 'GET',
      target,
      payload,
      idempotencyKey,
      ifMatch,
    )
  } catch (error) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: sanitizeLocalError(error) } })
  }
}

/** Dispatches to an already-validated, pinned owner client (never re-resolves config). */
async function forwardToNode(
  res: import('node:http').ServerResponse,
  client: DaemonNodeClient,
  method: 'GET' | 'PUT',
  target: string,
  payload?: unknown,
  idempotencyKey?: string,
  ifMatch?: string,
): Promise<void> {
  try {
    const upstream = await client.forward(
      method,
      target,
      payload,
      idempotencyKey,
      ifMatch ? { 'if-match': ifMatch } : undefined,
    )
    const replayHeader = upstream.headers.get('idempotent-replay')
    const etag = upstream.headers.get('etag')
    const parsed = await parseUpstreamJson(upstream)
    if (parsed.ok) {
      // Relay the strong ETag on successful GET/PUT for optimistic concurrency.
      return sendJson(res, upstream.status, parsed.json, replayHeader ?? undefined, etag ?? undefined)
    }
    return sendJson(res, 502, parsed.errorBody, replayHeader ?? undefined)
  } catch {
    return sendJson(res, 503, { error: { code: 'owner_unreachable', message: 'owner node unreachable' } })
  }
}
