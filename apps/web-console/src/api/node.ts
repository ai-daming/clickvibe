import type { ApiFailure } from '@/lib/api-error'
import { getJson, NODE_INFO_PATH } from '@/lib/http'

/** `GET /api/v1/node/info` payload (docs/contracts/daemon-api.openapi.yaml). */
export interface NodeInfo {
  node_id: string
  version: string
  healthy: boolean
  slots: { used: number; capacity: number }
  draining: boolean
  drain_mode: string
  active_runners: number
  unattached_runners: number
  repos: string[]
  backends: Record<string, boolean>
}

export const NODE_INFO_KEY = ['node', 'info'] as const

function isNodeInfo(value: unknown): value is NodeInfo {
  if (typeof value !== 'object' || value === null) return false
  const info = value as Partial<NodeInfo>
  return (
    typeof info.node_id === 'string' &&
    typeof info.version === 'string' &&
    typeof info.healthy === 'boolean' &&
    typeof info.draining === 'boolean' &&
    typeof info.slots?.used === 'number' &&
    typeof info.slots.capacity === 'number' &&
    typeof info.active_runners === 'number' &&
    Array.isArray(info.repos) &&
    typeof info.backends === 'object' &&
    info.backends !== null
  )
}

/**
 * Verify a token by fetching node info. Returns the parsed snapshot or a
 * structured failure; the caller decides between login/session phases.
 */
export async function fetchNodeInfo(
  token: string,
  fetchImpl?: typeof fetch | undefined,
  signal?: AbortSignal | undefined,
): Promise<NodeInfo> {
  const info = await getJson<unknown>({ token, path: NODE_INFO_PATH, fetchImpl, signal })
  if (!isNodeInfo(info)) {
    throw {
      kind: 'malformed',
      status: 200,
      message: 'The node snapshot was missing required status fields.',
    } satisfies ApiFailure
  }
  return info
}
