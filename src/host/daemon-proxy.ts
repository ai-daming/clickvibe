import { Readable } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import type { ServerResponse } from 'node:http'
import {
  type DaemonNodeConfig,
  loadDaemonNodes,
  nodeConfigFingerprint,
  normalizeRepoRef,
  repoRefMatches,
} from '../config/daemon-nodes.ts'

const REQUEST_TIMEOUT_MS = 10_000
const SSE_HANDSHAKE_TIMEOUT_MS = 10_000

export interface NodeInfo {
  node_id: string
  version?: string
  healthy: boolean
  slots?: { used: number; capacity: number }
  repos: string[]
  backends?: Array<{ name: string; models: string[]; available: boolean }>
}

export interface NodeSnapshot {
  node_id: string
  name: string
  /** Current base_url, lets the client replace SSE connections when settings change for the same id. */
  endpoint: string
  ok: boolean
  error?: string
  node_info?: NodeInfo
  tasks?: unknown[]
  intakes?: unknown[]
  attention?: unknown[]
  next_cursor?: string | null
  snapshot_revision?: number
  stream_cursor?: string
  /** Set when bounded pagination stopped before the node's pages were exhausted. */
  incomplete?: boolean
}

export interface AggregatedSnapshot {
  nodes: NodeSnapshot[]
  stream_cursors: Record<string, string>
  generated_at: string
}

export type OwnershipResolution =
  | { kind: 'single'; node: { config: DaemonNodeConfig; info: NodeInfo } }
  | { kind: 'ambiguous'; nodes: string[]; reason: string }
  | { kind: 'unavailable'; node: { config: DaemonNodeConfig }; reason: string }
  | { kind: 'unknown'; reason: string }

interface NodeObservation {
  fingerprint: string
  info?: NodeInfo
  /** True only when the last probe against this exact config fingerprint succeeded. */
  online: boolean
}

/** Client for one daemon node. Bounded timeouts, no token ever logged or returned. */
export class DaemonNodeClient {
  readonly config: DaemonNodeConfig

  constructor(config: DaemonNodeConfig) {
    this.config = config
  }

  private async fetchJson(pathWithQuery: string, init?: RequestInit): Promise<Response> {
    const headers = new Headers(init?.headers)
    if (this.config.token) headers.set('authorization', `Bearer ${this.config.token}`)
    headers.set('accept', 'application/json')
    // AbortSignal.timeout bounds the entire exchange (headers + body read).
    return fetch(`${this.config.baseUrl}${pathWithQuery}`, {
      ...init,
      headers,
      redirect: 'error',
      signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
    })
  }

  /** SSE to /api/v1/events/stream; only the handshake is timed (TimeoutError), caller abort cancels. */
  openEventStream(streamAbort: AbortController, after?: string, lastEventId?: string): Promise<Response> {
    const headers: Record<string, string> = { accept: 'text/event-stream' }
    if (this.config.token) headers.authorization = `Bearer ${this.config.token}`
    if (lastEventId) headers['last-event-id'] = lastEventId
    const suffix = after && !lastEventId ? `?after=${encodeURIComponent(after)}` : ''
    if (streamAbort.signal.aborted) {
      return Promise.reject(streamAbort.signal.reason ?? new Error('aborted'))
    }
    // Handshake timeout aborts the SAME controller the fetch listens on; a
    // later caller abort (downstream close) therefore always reaches it.
    const timer = setTimeout(
      () => streamAbort.abort(new DOMException('SSE handshake timed out', 'TimeoutError')),
      SSE_HANDSHAKE_TIMEOUT_MS,
    )
    return fetch(`${this.config.baseUrl}/api/v1/events/stream${suffix}`, {
      headers,
      redirect: 'error',
      signal: streamAbort.signal,
    }).finally(() => {
      // Headers have resolved: the stream may live arbitrarily long; only the
      // handshake was bounded. Caller aborts still cancel the fetch body.
      clearTimeout(timer)
    })
  }

  async getNodeInfo(): Promise<NodeInfo> {
    const res = await this.fetchJson('/api/v1/node/info')
    if (!res.ok) throw new Error(`node/info failed with status ${res.status}`)
    const body = (await res.json()) as Record<string, unknown>
    if (typeof body.node_id !== 'string' || typeof body.healthy !== 'boolean' || !Array.isArray(body.repos)) {
      throw new Error('node info shape invalid')
    }
    if (body.node_id !== this.config.id) {
      throw new Error('node identity mismatch: configured node reports a different id')
    }
    const repos: string[] = []
    for (const repo of body.repos) {
      if (typeof repo !== 'string') throw new Error('node info shape invalid')
      repos.push(repo)
    }
    const slotsRaw = body.slots
    const slots =
      slotsRaw &&
      typeof slotsRaw === 'object' &&
      typeof (slotsRaw as Record<string, unknown>).used === 'number' &&
      typeof (slotsRaw as Record<string, unknown>).capacity === 'number'
        ? {
            used: (slotsRaw as Record<string, unknown>).used as number,
            capacity: (slotsRaw as Record<string, unknown>).capacity as number,
          }
        : undefined
    // Only verified public backends records round-trip; unknown extra fields are dropped.
    let backends: NodeInfo['backends']
    if (Array.isArray(body.backends)) {
      backends = []
      for (const raw of body.backends) {
        if (
          raw &&
          typeof raw === 'object' &&
          !Array.isArray(raw) &&
          typeof (raw as Record<string, unknown>).name === 'string' &&
          Array.isArray((raw as Record<string, unknown>).models) &&
          ((raw as Record<string, unknown>).models as unknown[]).every((m) => typeof m === 'string') &&
          typeof (raw as Record<string, unknown>).available === 'boolean'
        ) {
          const entry = raw as Record<string, unknown>
          backends.push({
            name: entry.name as string,
            models: entry.models as string[],
            available: entry.available as boolean,
          })
        }
      }
    }
    return {
      node_id: body.node_id,
      version: typeof body.version === 'string' ? body.version : undefined,
      healthy: body.healthy,
      slots,
      repos,
      backends,
    }
  }

  async getTasks(params: { repo?: string; limit?: number; cursor?: string; intakeId?: string }): Promise<{
    tasks: unknown[]
    intakes: unknown[]
    attention: unknown[]
    next_cursor: string | null
    snapshot_revision: number
    stream_cursor: string
  }> {
    const search = new URLSearchParams()
    if (params.repo) search.set('repo', params.repo)
    if (params.limit) search.set('limit', String(params.limit))
    if (params.cursor) search.set('cursor', params.cursor)
    if (params.intakeId) search.set('intake_id', params.intakeId)
    const qs = search.toString()
    const res = await this.fetchJson(`/api/v1/tasks${qs ? `?${qs}` : ''}`)
    if (!res.ok) throw new Error(`tasks failed with status ${res.status}`)
    return (await res.json()) as never
  }

  /**
   * Forwards an allowlisted, pre-validated daemon API call. The caller (host
   * HTTP layer) owns method/path validation and ownership checks; this method
   * only transports. Extra headers carry contract-approved values only.
   */
  async forward(
    method: string,
    pathWithQuery: string,
    body?: unknown,
    idempotencyKey?: string,
    extraHeaders?: Record<string, string>,
  ): Promise<Response> {
    const headers: Record<string, string> = { accept: 'application/json', ...(extraHeaders ?? {}) }
    if (this.config.token) headers.authorization = `Bearer ${this.config.token}`
    if (body !== undefined) headers['content-type'] = 'application/json'
    if (idempotencyKey) headers['idempotency-key'] = idempotencyKey
    return fetch(`${this.config.baseUrl}${pathWithQuery}`, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      redirect: 'error',
      signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
    })
  }
}

const MAX_AGGREGATE_PAGES = 10

export class DaemonProxy {
  private readonly homeDir: string | undefined
  private observed = new Map<string, NodeObservation>()

  constructor(homeDir?: string) {
    this.homeDir = homeDir
  }

  loadConfigs(): DaemonNodeConfig[] {
    // Reloaded per call so config edits take effect; cheap YAML read, no service.
    return loadDaemonNodes(this.homeDir).nodes
  }

  clientFor(nodeId: string): DaemonNodeClient | undefined {
    const config = this.loadConfigs().find((n) => n.id === nodeId)
    return config ? new DaemonNodeClient(config) : undefined
  }

  listNodeIds(): string[] {
    return this.loadConfigs().map((n) => n.id)
  }

  private lastKnown(config: DaemonNodeConfig): NodeObservation | undefined {
    const entry = this.observed.get(config.id)
    // Cache is valid only for the exact same id+baseUrl fingerprint; config
    // edits (id or baseUrl change) must never reuse stale metadata.
    if (!entry || entry.fingerprint !== nodeConfigFingerprint(config)) return undefined
    return entry
  }

  private remember(config: DaemonNodeConfig, info: NodeInfo | undefined, online: boolean): void {
    this.observed.set(config.id, { fingerprint: nodeConfigFingerprint(config), info, online })
  }

  async probeNode(
    nodeId: string,
  ): Promise<{ config: DaemonNodeConfig; info?: NodeInfo; online: boolean; error?: string }> {
    const config = this.loadConfigs().find((n) => n.id === nodeId)
    if (!config) {
      return {
        config: { id: nodeId, name: nodeId, baseUrl: '', declaredRepos: [], declarationsKnown: false },
        online: false,
        error: 'unknown node id',
      }
    }
    const client = new DaemonNodeClient(config)
    try {
      const info = await client.getNodeInfo()
      this.remember(config, info, true)
      return { config, info, online: true }
    } catch (err) {
      const previous = this.lastKnown(config)
      this.remember(config, previous?.info, false)
      return {
        config,
        info: previous?.info,
        online: false,
        error: sanitizeError(err),
      }
    }
  }

  /** Aggregates node info + full (bounded) tasks pagination across nodes. */
  async aggregateSnapshot(params: { repo?: string; limit?: number }): Promise<AggregatedSnapshot> {
    const configs = this.loadConfigs()
    const nodes = await Promise.all(
      configs.map(async (config): Promise<NodeSnapshot> => {
        const base: NodeSnapshot = { node_id: config.id, name: config.name, endpoint: config.baseUrl, ok: false }
        const client = new DaemonNodeClient(config)
        try {
          const info = await client.getNodeInfo()
          this.remember(config, info, true)
          const tasks: unknown[] = []
          let intakes: unknown[] = []
          let attention: unknown[] = []
          let nextCursor: string | null = null
          // Snapshot/stream boundary comes from the FIRST page so SSE started
          // from it replays updates during subsequent page fetches.
          let snapshotRevision: number | undefined
          let streamCursor: string | undefined
          let incomplete = false
          const seenCursors = new Set<string>()
          for (let page = 0; page < MAX_AGGREGATE_PAGES; page++) {
            const pageData = await client.getTasks({
              repo: params.repo,
              limit: params.limit,
              cursor: nextCursor ?? undefined,
            })
            tasks.push(...(Array.isArray(pageData.tasks) ? pageData.tasks : []))
            if (Array.isArray(pageData.intakes) && pageData.intakes.length > 0) intakes = pageData.intakes
            if (Array.isArray(pageData.attention) && pageData.attention.length > 0) attention = pageData.attention
            if (snapshotRevision === undefined) snapshotRevision = pageData.snapshot_revision
            if (streamCursor === undefined) streamCursor = pageData.stream_cursor
            nextCursor = pageData.next_cursor
            if (!nextCursor) break
            if (page === MAX_AGGREGATE_PAGES - 1 || seenCursors.has(nextCursor)) {
              incomplete = true
              break
            }
            seenCursors.add(nextCursor)
          }
          return {
            ...base,
            ok: true,
            node_info: info,
            tasks,
            intakes,
            attention,
            next_cursor: nextCursor,
            snapshot_revision: snapshotRevision,
            stream_cursor: streamCursor,
            incomplete: incomplete || undefined,
          }
        } catch (err) {
          const previous = this.lastKnown(config)
          this.remember(config, previous?.info, false)
          return { ...base, error: sanitizeError(err), node_info: previous?.info }
        }
      }),
    )
    const streamCursors: Record<string, string> = {}
    for (const node of nodes) {
      if (node.ok && node.stream_cursor !== undefined) streamCursors[node.node_id] = node.stream_cursor
    }
    return { nodes, stream_cursors: streamCursors, generated_at: new Date().toISOString() }
  }

  /** Fresh write-path ownership: probes all nodes, combines online + declared + last-known claims, fails closed. */
  async resolveOwnershipFresh(repo: string): Promise<OwnershipResolution> {
    const repoKey = normalizeRepoRef(repo)
    const probes = await Promise.all(this.loadConfigs().map((config) => this.probeNode(config.id)))
    const claims: Array<{ nodeId: string; online: boolean; healthy: boolean; config: DaemonNodeConfig }> = []
    const conflicts: string[] = []

    for (const probe of probes) {
      const { config, info, online } = probe
      if (info === undefined && !config.declarationsKnown) {
        // Never observed and nothing declared: ownership unknowable → fail closed.
        return {
          kind: 'unknown',
          reason: `node '${config.id}' has no verified ownership and no declared repos; refusing write`,
        }
      }
      const declaredClaim = config.declarationsKnown && config.declaredRepos.some((r) => repoRefMatches(r, repoKey))
      const observedClaim = info !== undefined && info.repos.some((r) => repoRefMatches(r, repoKey))
      if (config.declarationsKnown && info !== undefined && declaredClaim !== observedClaim) {
        // Authoritative declaration contradicts live NodeInfo: fail closed, never overwrite authority.
        conflicts.push(
          `node '${config.id}' declares ${declaredClaim ? 'ownership' : 'no ownership'} but its NodeInfo claims ${observedClaim ? 'ownership' : 'none'}`,
        )
        continue
      }
      if (declaredClaim || observedClaim) {
        claims.push({ nodeId: config.id, online, healthy: info?.healthy !== false, config })
      }
    }

    if (conflicts.length > 0) {
      return { kind: 'unknown', reason: `ownership conflict: ${conflicts.join('; ')}; refusing write` }
    }
    if (claims.length > 1) {
      // Includes offline claimant + online claimant on the same repo.
      return {
        kind: 'ambiguous',
        nodes: claims.map((c) => c.nodeId),
        reason: `multiple configured nodes claim repo '${repoKey}'`,
      }
    }
    if (claims.length === 0) {
      return {
        kind: 'unknown',
        reason: `no configured node claims repo '${repoKey}'; refusing write to avoid duplicate execution`,
      }
    }
    const claim = claims[0]
    if (!claim.online || !claim.healthy) {
      return {
        kind: 'unavailable',
        node: { config: claim.config },
        reason: `sole repo owner '${claim.nodeId}' is ${claim.online ? 'unhealthy' : 'offline'}; no failover to avoid duplicate execution`,
      }
    }
    const info = this.lastKnown(claim.config)?.info
    if (!info) {
      return { kind: 'unknown', reason: `owner '${claim.nodeId}' has no verified NodeInfo; refusing write` }
    }
    return { kind: 'single', node: { config: claim.config, info } }
  }
}

export function ownershipHttpStatus(resolution: OwnershipResolution): {
  status: number
  body: Record<string, unknown>
} {
  if (resolution.kind === 'single') return { status: 200, body: {} }
  if (resolution.kind === 'ambiguous') {
    return {
      status: 409,
      body: { error: { code: 'ambiguous_ownership', message: resolution.reason } },
    }
  }
  if (resolution.kind === 'unavailable') {
    return { status: 503, body: { error: { code: 'owner_unavailable', message: resolution.reason } } }
  }
  return { status: 503, body: { error: { code: 'ownership_unknown', message: resolution.reason } } }
}

/** Generic message only; never echoes raw upstream errors or config values. */
function sanitizeError(err: unknown): string {
  if (err instanceof Error) {
    if (err.name === 'TimeoutError' || err.name === 'AbortError') return 'request timed out'
    if (err.message.includes('identity mismatch')) return err.message
    return 'node request failed'
  }
  return 'node request failed'
}

/**
 * Proxies a node SSE stream to a same-origin browser response: handshake timed,
 * downstream close aborts upstream, backpressure via stream pipeline,
 * Last-Event-ID over `after` preserved.
 */
export function proxyNodeEvents(
  res: ServerResponse,
  client: DaemonNodeClient,
  cursor: { lastEventId?: string; after?: string },
): void {
  const streamAbort = new AbortController()
  let settled = false
  const closeOnce = (): void => {
    if (settled) return
    settled = true
    streamAbort.abort()
    if (!res.writableEnded) res.destroy()
  }
  res.once('close', closeOnce)

  void client
    .openEventStream(streamAbort, cursor.after, cursor.lastEventId)
    .then((response) => {
      if (settled) return
      if (!response.ok || !response.body) {
        settled = true
        res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' })
        res.end(
          JSON.stringify({
            error: { code: 'upstream_error', message: `upstream SSE failed with status ${response.status}` },
          }),
        )
        return
      }
      res.writeHead(200, {
        'content-type': 'text/event-stream; charset=utf-8',
        'cache-control': 'no-cache',
        connection: 'keep-alive',
      })
      // pipeline propagates backpressure and destroys both sides on failure.
      void pipeline(Readable.fromWeb(response.body as import('node:stream/web').ReadableStream), res).catch(() => {
        if (!settled) {
          settled = true
          streamAbort.abort()
          if (!res.writableEnded) res.destroy()
        }
      })
    })
    .catch((err) => {
      if (settled) return
      settled = true
      // TimeoutError is only produced by the handshake timer on this same
      // controller; a downstream close aborts with no TimeoutError reason.
      const timedOut = err instanceof Error && err.name === 'TimeoutError'
      res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' })
      res.end(
        JSON.stringify({
          error: {
            code: timedOut ? 'upstream_timeout' : 'upstream_error',
            message: 'could not open upstream event stream',
          },
        }),
      )
    })
}
