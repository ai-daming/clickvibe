import type { IncomingMessage, ServerResponse } from 'node:http'
import path from 'node:path'
import { normalizeRepoRef } from '../config/daemon-nodes.ts'
import type { DshLlmServiceLike } from '../config/models.ts'

export interface DaemonHttpDeps {
  homeDir?: string
  getDshLlm?: () => DshLlmServiceLike | undefined
  hasDshSubagents?: () => boolean
  /** Test seam for the #195 workspace-repo lookup. */
  inspectWorkspaceFn?: (workspacePath: string) => Promise<{
    canonicalPath?: string
    isGitRepo?: boolean
    github?: { repoKey?: string } | null
  }>
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

export type UpstreamParse =
  | { ok: true; json: Record<string, unknown> }
  | { ok: false; errorBody: Record<string, unknown> }

/** Contract JSON objects round-trip; non-JSON becomes a generic failure. */
export async function parseUpstreamJson(upstream: Response): Promise<UpstreamParse> {
  const text = await upstream.text()
  try {
    const json: unknown = text ? JSON.parse(text) : {}
    if (isRecord(json)) return { ok: true, json }
    return {
      ok: false,
      errorBody: { error: { code: 'upstream_error', message: `upstream returned status ${upstream.status}` } },
    }
  } catch {
    return {
      ok: false,
      errorBody: {
        error: { code: 'upstream_error', message: `upstream returned non-JSON response (status ${upstream.status})` },
      },
    }
  }
}

export function sanitizeLocalError(error: unknown): string {
  if (error instanceof SyntaxError) return 'request body is not valid JSON'
  return 'request could not be processed'
}

/** Header or body idempotency key; malformed or conflicting keys are invalid_request. */
export function resolveIdempotencyKey(
  req: IncomingMessage,
  body: Record<string, unknown>,
): string | undefined | { message: string } {
  const headerRaw = req.headers['idempotency-key']
  const header = Array.isArray(headerRaw) ? headerRaw[0] : headerRaw
  const bodyKey = body.idempotency_key
  const keyPattern = /^[\w.-]{1,128}$/
  if (header !== undefined && !keyPattern.test(header)) {
    return { message: 'malformed Idempotency-Key header' }
  }
  if (bodyKey !== undefined) {
    if (typeof bodyKey !== 'string' || !keyPattern.test(bodyKey)) {
      return { message: 'malformed idempotency_key in body' }
    }
    if (header !== undefined && header !== bodyKey) {
      return { message: 'Idempotency-Key header and body idempotency_key conflict' }
    }
    return bodyKey
  }
  return header
}

/** Exact IntakeSummary row from a TaskList page; undefined unless well-formed. */
export interface IntakeSummaryLike {
  id: string
  repo: string
  status: string
  channel?: unknown
  dsh_session_id?: unknown
}

export function exactIntakeSummary(page: { intakes?: unknown[] }, intakeId: string): IntakeSummaryLike | undefined {
  const list = Array.isArray(page?.intakes) ? page.intakes : []
  const found = list.find(
    (i) => isRecord(i) && i.id === intakeId && typeof i.repo === 'string' && typeof i.status === 'string',
  )
  return found === undefined ? undefined : (found as IntakeSummaryLike)
}

export async function readJson(req: IncomingMessage): Promise<unknown> {
  const chunks: Buffer[] = []
  for await (const chunk of req) {
    chunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk))
  }
  const raw = Buffer.concat(chunks).toString('utf8').trim()
  return raw ? JSON.parse(raw) : {}
}

export function sendJson(
  res: ServerResponse,
  status: number,
  payload: unknown,
  replayHeader?: string,
  etag?: string,
): void {
  if (res.writableEnded) return
  const body = JSON.stringify(payload)
  const headers: Record<string, string | number> = {
    'content-type': 'application/json; charset=utf-8',
    'content-length': Buffer.byteLength(body),
  }
  if (replayHeader) headers['idempotent-replay'] = replayHeader
  if (etag) headers.etag = etag
  res.writeHead(status, headers)
  res.end(body)
}

// ---------------------------------------------------------------------------
// Diagnostics (probe + model discovery reused for #196; injected, no service)
// ---------------------------------------------------------------------------

export async function handleModels(res: ServerResponse, url: URL, deps: DaemonHttpDeps): Promise<void> {
  const { discoverDriverModels } = await import('../config/models.ts')
  const driverId = url.searchParams.get('driver')?.trim() ?? ''
  if (!driverId || !/^[\w:-]+$/.test(driverId)) {
    return sendJson(res, 400, { error: { code: 'invalid_request', message: 'driver query parameter is required' } })
  }
  try {
    const catalog = await discoverDriverModels(driverId, { dshLlm: deps.getDshLlm?.() })
    return sendJson(res, 200, { ok: true, catalog })
  } catch (error) {
    return sendJson(res, 502, { error: { code: 'discovery_failed', message: sanitizeLocalError(error) } })
  }
}

export async function handleDiagnostics(res: ServerResponse, deps: DaemonHttpDeps): Promise<void> {
  if (!deps.hasDshSubagents) {
    return sendJson(res, 503, { error: { code: 'diagnostics_unavailable', message: 'diagnostics not injected' } })
  }
  const { probeEnvironment } = await import('../config/probe.ts')
  const probe = probeEnvironment({ hasDshSubagents: deps.hasDshSubagents() })
  return sendJson(res, 200, { ok: true, probe })
}

// ---------------------------------------------------------------------------
// ---------------------------------------------------------------------------
// #195: scoped read-only workspace → GitHub repo resolution (no fallback)
// ---------------------------------------------------------------------------

/**
 * GET /daemon/workspace-repo?path=<absolute workspace path>
 * Resolves the exact GitHub repoKey of one local workspace. Returns only
 * `{ repo }`; anything else (non-absolute path, not a git repo, no GitHub
 * remote, or probe failure) is a useful 400/404 — never a guessed repo.
 */
export async function handleWorkspaceRepo(res: ServerResponse, url: URL, deps: DaemonHttpDeps): Promise<void> {
  const raw = url.searchParams.get('path')?.trim() ?? ''
  if (!raw || !path.isAbsolute(raw)) {
    return sendJson(res, 400, {
      error: { code: 'invalid_request', message: 'path query parameter must be an absolute workspace path' },
    })
  }
  const inspect = deps.inspectWorkspaceFn ?? (await import('./github-carrier.ts')).inspectWorkspace
  let info: { isGitRepo?: boolean; github?: { repoKey?: string } | null }
  try {
    info = await inspect(raw)
  } catch (error) {
    return sendJson(res, 404, {
      error: {
        code: 'workspace_unavailable',
        message: `无法读取工作区：${error instanceof Error ? error.message : String(error)}`,
      },
    })
  }
  if (!info.isGitRepo || !info.github?.repoKey) {
    return sendJson(res, 404, {
      error: {
        code: 'no_github_repo',
        message: '该工作区不是 git 仓库或未关联 GitHub 远端，无法确定目标仓库（不做降级猜测）',
      },
    })
  }
  return sendJson(res, 200, { repo: info.github.repoKey })
}

// ---------------------------------------------------------------------------
// Validated request field extraction (shared by daemon-http + repo-config ops)
// ---------------------------------------------------------------------------

/** Safe path segment: no slashes, no dot traversal, no encoded tricks. */
export function safeSegment(value: unknown, pattern = /^[A-Za-z0-9][A-Za-z0-9_.-]*$/): string | undefined {
  if (typeof value !== 'string') return undefined
  const decoded = value
  if (decoded.includes('%') || decoded.includes('/') || decoded === '.' || decoded === '..') return undefined
  return pattern.test(decoded) ? decoded : undefined
}

/** `owner`+`repo` and full `repo_ref` may be combined but must agree; the validated ref is authoritative. */
export function designatedRepo(
  body: Record<string, unknown>,
): { owner: string; repo: string; repoRef: string } | undefined {
  const owner = safeSegment(body.owner)
  const repo = safeSegment(body.repo)
  const refRaw = typeof body.repo_ref === 'string' ? body.repo_ref : undefined
  if (owner && repo) {
    if (refRaw !== undefined && normalizeRepoRef(refRaw) !== normalizeRepoRef(`${owner}/${repo}`)) {
      return undefined
    }
    return { owner, repo, repoRef: `${owner}/${repo}` }
  }
  if (refRaw === undefined) return undefined
  if (!/^\w[\w.-]*\/\w[\w.-]*$/.test(refRaw)) return undefined
  const [o, r] = refRaw.split('/')
  const vo = safeSegment(o)
  const vr = safeSegment(r)
  if (!vo || !vr) return undefined
  return { owner: vo, repo: vr, repoRef: `${vo}/${vr}` }
}
