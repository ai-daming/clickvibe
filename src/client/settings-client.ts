/**
 * #196 settings transport: node registry, per-repo config (with expected-node
 * pinning and raw `overrides`), and per-node stats. Independent of server
 * imports; talks only to the same-origin /clickvibe/api/* routes. Node tokens
 * never reach the browser. Split out of daemon-client.ts to keep the #194
 * watcher module small; #195 imports are untouched.
 */

import { daemonFetch } from './daemon-client.ts'

// ---------------------------------------------------------------------------
// Node registry
// ---------------------------------------------------------------------------

export interface DaemonNodeEntry {
  id: string
  name: string
  base_url: string
  declared_repos: string[]
  declarations_known: boolean
  has_token: boolean
}

export type DaemonNodeTestResult =
  | { online: true; healthy: boolean; repos: string[] }
  | { online: false; error: string }

export async function apiDaemonNodes(): Promise<DaemonNodeEntry[]> {
  const data = await daemonFetch<{ nodes?: DaemonNodeEntry[] }>('/daemon/nodes')
  return data.nodes ?? []
}

async function postJson(path: string, body: Record<string, unknown>): Promise<Record<string, unknown>> {
  return daemonFetch<Record<string, unknown>>(path, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  })
}

export async function apiDaemonNodeAction(
  action: 'add' | 'update' | 'remove' | 'test',
  fields: Record<string, unknown>,
): Promise<Record<string, unknown>> {
  return postJson('/daemon/nodes', { action, ...fields })
}

// ---------------------------------------------------------------------------
// Per-repo config: effective values + raw overrides (expected-node pinned)
// ---------------------------------------------------------------------------

/** Raw exact repo-tier partial fields (parse_upsert document); absence = inherit. */
export interface RawOverrides {
  role_models?: Record<string, RawRoleOverride | null>
  merge_policy?: string
  auto_discovery?: { enabled?: boolean; poll_seconds?: number }
  concurrency?: { slots?: number }
}

/** Raw role entry: any nonempty subset of backend/model/thinking; model "" = backend default. */
export interface RawRoleOverride {
  backend?: string
  model?: string
  thinking?: string
}

export interface RepoRoleEntry {
  backend?: string
  model?: string
  thinking?: string
  source?: string
}

export interface RepoConfigData {
  role_models?: Record<string, RepoRoleEntry | null>
  merge_policy?: string | null
  auto_discovery?: { enabled?: boolean; poll_seconds?: number }
  concurrency?: { slots?: number }
  overrides?: RawOverrides
}

async function daemonRequestOpRaw<T>(
  op: string,
  fields: Record<string, unknown>,
  onResponseHeaders?: (status: number, getHeader: (name: string) => string | null) => void,
): Promise<T> {
  return daemonFetch<T>(
    '/daemon/request',
    {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ op, ...fields }),
    },
    onResponseHeaders,
  )
}

/** Effective config + raw overrides for one repo via the allowlisted owner-routed op. */
export interface RepoConfigResult {
  config: RepoConfigData
  /** Strong ETag of the raw overrides document (same pinned read), when upstream advertises it. */
  etag?: string
}

export function apiRepoConfigGet(
  repoRef: string,
  opts: { expectedNode: string; expectedEndpoint?: string; ifMatch?: string },
): Promise<RepoConfigResult> {
  const [owner, repo] = repoRef.split('/')
  let etag: string | undefined
  const config = daemonRequestOpRaw<RepoConfigData>(
    'repo_config_get',
    {
      owner,
      repo,
      expected_node: opts.expectedNode,
      ...(opts.expectedEndpoint !== undefined ? { expected_endpoint: opts.expectedEndpoint } : {}),
      ...(opts.ifMatch !== undefined ? { if_match: opts.ifMatch } : {}),
    },
    (_status, getHeader) => {
      etag = getHeader('etag') ?? undefined
    },
  )
  // Latest raw and ETag arrive from the same pinned read.
  return config.then((value) => ({ config: value, etag }))
}

/** PUT body is exactly the raw overrides document; optional If-Match for optimistic concurrency. */
export function apiRepoConfigPut(
  repoRef: string,
  opts: { expectedNode: string; expectedEndpoint?: string },
  payload: Record<string, unknown>,
  ifMatch?: string,
): Promise<RepoConfigResult> {
  const [owner, repo] = repoRef.split('/')
  let etag: string | undefined
  const config = daemonRequestOpRaw<RepoConfigData>(
    'repo_config_put',
    {
      owner,
      repo,
      payload,
      expected_node: opts.expectedNode,
      ...(opts.expectedEndpoint !== undefined ? { expected_endpoint: opts.expectedEndpoint } : {}),
      ...(ifMatch !== undefined ? { if_match: ifMatch } : {}),
    },
    (_status, getHeader) => {
      etag = getHeader('etag') ?? undefined
    },
  )
  return config.then((value) => ({ config: value, etag }))
}

// ---------------------------------------------------------------------------
// Stats
// ---------------------------------------------------------------------------

export function apiNodeStats(nodeId: string, range: '7d' | '30d'): Promise<unknown> {
  return daemonRequestOpRaw<unknown>('stats', { node: nodeId, range })
}
