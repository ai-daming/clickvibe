import { closeSync, existsSync, mkdirSync, openSync, readFileSync, renameSync, unlinkSync, writeSync } from 'node:fs'
import type { IncomingMessage, ServerResponse } from 'node:http'
import path from 'node:path'
import YAML from 'yaml'
import {
  daemonNodesConfigPath,
  loadDaemonNodes,
  normalizeBaseUrl,
  parseDaemonNodesYaml,
  type DaemonNodeConfig,
} from '../config/daemon-nodes.ts'
import { DaemonNodeClient } from './daemon-proxy.ts'
import { isRecord, readJson, sanitizeLocalError, sendJson } from './daemon-http-shared.ts'

/**
 * #196 node registry management over the existing same-origin daemon routes.
 * Tokens are write-only: responses only ever carry `has_token` booleans and
 * generic errors; the YAML file is rewritten atomically, preserving unrelated
 * top-level fields and untouched node entries verbatim.
 *
 * - GET  /clickvibe/api/daemon/nodes
 * - POST /clickvibe/api/daemon/nodes  { action: add | update | remove | test, ... }
 */

export interface NodesHttpDeps {
  homeDir?: string
  /** Test seam: probe a candidate node config (defaults to a real DaemonNodeClient). */
  probeNodeInfo?: (config: DaemonNodeConfig) => Promise<{ healthy: boolean; repos: string[]; backends?: unknown }>
}

const ID_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/
const REPO_REF_PATTERN = /^\w[\w.-]*\/\w[\w.-]*$/

interface NodeEntry {
  id: string
  name: string
  base_url: string
  declared_repos: string[]
  declarations_known: boolean
  has_token: boolean
}

function toEntry(config: DaemonNodeConfig): NodeEntry {
  return {
    id: config.id,
    name: config.name,
    base_url: config.baseUrl,
    declared_repos: config.declaredRepos,
    declarations_known: config.declarationsKnown,
    has_token: Boolean(config.token),
  }
}

export async function handleNodesHttp(
  req: IncomingMessage,
  res: ServerResponse,
  deps: NodesHttpDeps = {},
): Promise<void> {
  const method = req.method ?? 'GET'
  try {
    if (method === 'GET') return sendJson(res, 200, { nodes: listNodes(deps.homeDir) })
    if (method === 'POST') return await handleNodeAction(req, res, deps)
    return sendJson(res, 405, { error: { code: 'invalid_request', message: 'method not allowed' } })
  } catch (error) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: sanitizeLocalError(error) } })
  }
}

function listNodes(homeDir?: string): NodeEntry[] {
  return loadDaemonNodes(homeDir).nodes.map(toEntry)
}

/** Validated field extraction; throws plain Error (sanitized to invalid_request). */
function parseNodeFields(body: Record<string, unknown>, requireBaseUrl: boolean): Partial<DaemonNodeConfig> {
  const out: Partial<DaemonNodeConfig> = {}
  if (body.id !== undefined) {
    if (typeof body.id !== 'string' || !ID_PATTERN.test(body.id)) throw new Error('invalid node id')
    out.id = body.id
  }
  if (body.name !== undefined) {
    if (typeof body.name !== 'string' || body.name.length > 200) throw new Error('invalid node name')
    out.name = body.name.trim() || (out.id ?? '')
  }
  if (body.base_url !== undefined) {
    if (typeof body.base_url !== 'string') throw new Error('invalid base_url')
    out.baseUrl = normalizeBaseUrl(body.base_url)
  } else if (requireBaseUrl) {
    throw new Error('base_url is required')
  }
  if (body.declared_repos !== undefined) {
    if (!Array.isArray(body.declared_repos)) throw new Error('declared_repos must be an array')
    const repos: string[] = []
    for (const r of body.declared_repos) {
      if (typeof r !== 'string' || !REPO_REF_PATTERN.test(r.trim()))
        throw new Error(`invalid declared repo: expected owner/repo`)
      repos.push(r.trim())
    }
    out.declaredRepos = repos
    out.declarationsKnown = true
  }
  return out
}

async function handleNodeAction(req: IncomingMessage, res: ServerResponse, deps: NodesHttpDeps): Promise<void> {
  const body = (await readJson(req)) as Record<string, unknown>
  const action = typeof body.action === 'string' ? body.action : ''
  const configPath = daemonNodesConfigPath(deps.homeDir)

  if (action === 'test') {
    return await testNodeConnectivity(body, res, deps)
  }
  if (action === 'add' || action === 'update') {
    const fields = parseNodeFields(body, true)
    if (!fields.id || !fields.baseUrl) throw new Error('id and base_url are required')
    if (typeof body.token !== 'undefined' && body.token !== null && typeof body.token !== 'string') {
      throw new Error('token must be a string, null, or omitted')
    }
    const tokenField = body.token
    // declarations_known tri-state: provided array = explicit list (may be
    // []), clear_declarations = restore unknown/absent, absent = keep as-is.
    if (body.clear_declarations === true && fields.declaredRepos !== undefined) {
      throw new Error('declared_repos and clear_declarations are mutually exclusive')
    }
    const updated = writeNodesFile(configPath, (rawNodes) => {
      // Match on the loader-trimmed id (older formatting may carry spaces).
      const idx = rawNodes.findIndex((n) => String(n.id ?? '').trim() === fields.id)
      if (action === 'add' && idx >= 0) throw new Error(`node id '${fields.id}' already exists`)
      if (action === 'update' && idx < 0) throw new Error(`node id '${fields.id}' does not exist`)
      const existing = idx >= 0 ? rawNodes[idx] : {}
      const next: Record<string, unknown> = { ...existing, id: fields.id, base_url: fields.baseUrl }
      if (fields.name !== undefined) next.name = fields.name
      if (fields.declaredRepos !== undefined) {
        next.declared_repos = fields.declaredRepos
        delete next.declaredRepos // canonical field only; the loader accepts both aliases
      } else if (body.clear_declarations === true) {
        delete next.declared_repos
        delete next.declaredRepos
      }
      // Keep URL comparison on normalized exact base URLs (never repo-ref
      // normalization, which lowercases paths).
      const existingBase =
        typeof existing.base_url === 'string'
          ? existing.base_url
          : typeof existing.baseUrl === 'string'
            ? existing.baseUrl
            : undefined
      const baseChanged = (() => {
        if (existingBase === undefined) return false
        try {
          return normalizeBaseUrl(existingBase) !== fields.baseUrl
        } catch {
          return true // prior entry unparseable → treat as changed
        }
      })()
      if (baseChanged) {
        delete next.baseUrl // canonical base_url wins; drop stale alias
        // Blank/omitted token on a changed endpoint clears the stored secret
        // so it is never forwarded to the new host by a later refresh.
        if (tokenField === null || tokenField === undefined || tokenField === '') delete next.token
        else next.token = tokenField
      } else if (tokenField === null) {
        delete next.token
      } else if (typeof tokenField === 'string' && tokenField !== '') {
        next.token = tokenField
      }
      // Same endpoint + blank/omitted token preserves the stored secret.
      if (idx >= 0) rawNodes[idx] = next
      else rawNodes.push(next)
      return rawNodes
    })
    const entry = updated.find((n) => n.id === fields.id)
    return sendJson(res, 200, { ok: true, node: entry })
  }
  if (action === 'remove') {
    const id = typeof body.id === 'string' ? body.id : ''
    if (!ID_PATTERN.test(id)) throw new Error('invalid node id')
    const updated = writeNodesFile(configPath, (rawNodes) => {
      const idx = rawNodes.findIndex((n) => String(n.id ?? '').trim() === id)
      if (idx < 0) throw new Error(`node id '${id}' does not exist`)
      rawNodes.splice(idx, 1)
      return rawNodes
    })
    return sendJson(res, 200, { ok: true, nodes: updated })
  }
  return sendJson(res, 400, { error: { code: 'invalid_request', message: 'unknown action' } })
}

async function testNodeConnectivity(body: Record<string, unknown>, res: ServerResponse, deps: NodesHttpDeps) {
  let config: DaemonNodeConfig
  const id = typeof body.id === 'string' && ID_PATTERN.test(body.id) ? body.id : 'draft'
  if (typeof body.base_url === 'string') {
    const fields = parseNodeFields(body, true)
    // Token policy: an explicit token is always used; a blank token uses the
    // saved secret ONLY against the same normalized base URL. A different
    // host never receives the stored secret via probe.
    let token: string | undefined
    if (body.token === null) {
      token = undefined // explicitly cleared: never reuse the saved secret
    } else if (typeof body.token === 'string' && body.token !== '') {
      token = body.token
    } else {
      const saved = loadDaemonNodes(deps.homeDir).nodes.find((n) => n.id === id)
      const sameBase = saved !== undefined && saved.baseUrl === fields.baseUrl // normalized exact URL comparison
      if (sameBase) token = saved.token
    }
    config = {
      id,
      name: fields.name ?? id,
      baseUrl: fields.baseUrl ?? '',
      token,
      declaredRepos: fields.declaredRepos ?? [],
      declarationsKnown: fields.declaredRepos !== undefined,
    }
  } else {
    // Test an already-saved node by id (token stays server-side).
    const saved = loadDaemonNodes(deps.homeDir).nodes.find((n) => n.id === id)
    if (!saved) throw new Error(`node id '${id}' does not exist`)
    config = saved
  }
  try {
    const prober = deps.probeNodeInfo ?? (async (cfg) => await new DaemonNodeClient(cfg).getNodeInfo())
    const info = await prober(config)
    return sendJson(res, 200, { ok: true, online: true, healthy: info.healthy, repos: info.repos })
  } catch {
    // Generic failure only: never echo raw fetch errors (could embed URL/token context).
    return sendJson(res, 200, { ok: true, online: false, error: 'node unreachable or rejected the request' })
  }
}

/**
 * Atomic YAML rewrite: validate the candidate document with the shared loader
 * parsing logic BEFORE touching the original; malformed input stops and
 * preserves the original file. Temp file is created in the same (real)
 * directory with exclusive 'wx' mode, the prior file's mode or 0o600 for new
 * files; only our own temp file is ever cleaned up.
 */
function writeNodesFile(
  configPath: string,
  mutate: (rawNodes: Record<string, unknown>[]) => Record<string, unknown>[],
): NodeEntry[] {
  let doc: Record<string, unknown> = {}
  if (existsSync(configPath)) {
    const parsed: unknown = YAML.parse(readFileSync(configPath, 'utf8'))
    if (!isRecord(parsed)) throw new Error('daemon-nodes.yaml: top level must be a mapping')
    doc = parsed
  }
  const rawList = doc.nodes
  if (rawList !== undefined && (!Array.isArray(rawList) || rawList.some((n) => !isRecord(n)))) {
    throw new Error('daemon-nodes.yaml: nodes must be a list of mappings')
  }
  const rawNodes = Array.isArray(rawList) ? rawList.map((n) => ({ ...(n as Record<string, unknown>) })) : []
  doc.nodes = mutate(rawNodes)
  const serialized = YAML.stringify(doc)
  // Validate through the shared loader logic BEFORE replacing anything, and
  // return the parsed candidate directly (no post-rename re-read path).
  const parsed = parseDaemonNodesYaml(serialized)

  mkdirSync(path.dirname(configPath), { recursive: true })
  // Credentials live here: the temp file is always 0600 (never inherits a
  // broader prior mode), uniquely named in the same real directory, and only
  // our own file is ever cleaned up.
  const tmp = `${configPath}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`
  let fd = -1
  try {
    fd = openSync(tmp, 'wx', 0o600)
    writeSync(fd, serialized)
    closeSync(fd)
    fd = -1
    renameSync(tmp, configPath)
  } catch (error) {
    try {
      if (fd >= 0) closeSync(fd)
    } catch {
      /* own temp cleanup best-effort */
    }
    try {
      if (existsSync(tmp)) unlinkSync(tmp)
    } catch {
      /* own temp cleanup best-effort */
    }
    throw error
  }
  return parsed.map(toEntry)
}
