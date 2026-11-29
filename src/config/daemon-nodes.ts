import { existsSync, readFileSync } from 'node:fs'
import path from 'node:path'
import YAML from 'yaml'
import { resolveClickVibeHome } from './store.ts'

/**
 * Multi-node daemon registry (#193).
 *
 * Loaded from `<clickvibe-home>/daemon-nodes.yaml`. This file is separate from
 * config.yaml on purpose: #196 owns its management UI, and credentials (tokens)
 * live here and must never be logged or returned by any HTTP surface.
 *
 * ```yaml
 * nodes:
 *   - id: fusion-node-a
 *     name: Node A
 *     base_url: https://10.0.0.1:8787
 *     token: secret-a
 *     declared_repos: ["clickvibe/fusion"]   # authoritative claim hint, used when offline
 * ```
 */
export interface DaemonNodeConfig {
  id: string
  name: string
  baseUrl: string
  token?: string
  /** Repos this node is explicitly declared to own (authoritative claim hint). */
  declaredRepos: string[]
  /** True when declared_repos was present in config (an explicit empty list is meaningful). */
  declarationsKnown: boolean
}

export interface DaemonNodesConfig {
  nodes: DaemonNodeConfig[]
}

export function daemonNodesConfigPath(homeDir?: string): string {
  return path.join(resolveClickVibeHome(homeDir), 'daemon-nodes.yaml')
}

export function normalizeBaseUrl(raw: string): string {
  const trimmed = raw.trim().replace(/\/+$/, '')
  let url: URL
  try {
    url = new URL(trimmed)
  } catch {
    throw new Error(`Invalid daemon node base_url`)
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') {
    throw new Error(`Daemon node base_url must be http(s)`)
  }
  if (url.username || url.password || url.search || url.hash) {
    throw new Error(`Daemon node base_url must not embed credentials, query, or fragment`)
  }
  return url.origin + (url.pathname.replace(/\/+$/, '') || '')
}

/** Fingerprint used to invalidate cached node observations when config changes. */
export function nodeConfigFingerprint(config: DaemonNodeConfig): string {
  return `${config.id}|${config.baseUrl}`
}

export function normalizeRepoRef(raw: string): string {
  return raw
    .trim()
    .toLowerCase()
    .replace(/\.git$/, '')
}

export function repoRefMatches(a: string, b: string): boolean {
  return normalizeRepoRef(a) === normalizeRepoRef(b)
}

export function loadDaemonNodes(homeDir?: string): DaemonNodesConfig {
  const configPath = daemonNodesConfigPath(homeDir)
  if (!existsSync(configPath)) return { nodes: [] }
  return { nodes: parseDaemonNodesYaml(readFileSync(configPath, 'utf8')) }
}

/**
 * Shared loader/registry parsing logic (#196): strict, never silently drops
 * malformed rows. Raw node entries must be objects; unknown extra fields are
 * preserved by registry writers, unknown shape fails the whole document.
 */
export function parseDaemonNodesYaml(text: string): DaemonNodeConfig[] {
  const parsed = YAML.parse(text) as { nodes?: unknown } | null
  const rawNodes = parsed?.nodes
  if (rawNodes !== undefined && !Array.isArray(rawNodes)) {
    throw new Error('daemon-nodes.yaml: nodes must be a list')
  }
  const nodes: DaemonNodeConfig[] = []
  const seenIds = new Set<string>()
  for (const raw of Array.isArray(rawNodes) ? rawNodes : []) {
    if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) {
      throw new Error('daemon-nodes.yaml: each node entry must be a mapping')
    }
    const record = raw as Record<string, unknown>
    const id = String(record.id ?? '').trim()
    const baseUrlRaw = String(record.base_url ?? record.baseUrl ?? '').trim()
    if (!id || !baseUrlRaw) {
      throw new Error('daemon-nodes.yaml: each node requires non-empty id and base_url')
    }
    if (seenIds.has(id)) {
      throw new Error(`daemon-nodes.yaml: duplicate node id '${id}'`)
    }
    seenIds.add(id)
    const declaredRaw = record.declared_repos ?? record.declaredRepos
    if (declaredRaw !== undefined && !Array.isArray(declaredRaw)) {
      throw new Error(`daemon-nodes.yaml: node '${id}' declared_repos must be a list`)
    }
    nodes.push({
      id,
      name: String(record.name ?? id).trim() || id,
      baseUrl: normalizeBaseUrl(baseUrlRaw),
      token: record.token ? String(record.token) : undefined,
      declaredRepos: Array.isArray(declaredRaw) ? (declaredRaw as unknown[]).map((r) => String(r)) : [],
      declarationsKnown: declaredRaw !== undefined,
    })
  }
  return nodes
}
