// apiClient is the single wrapped entry for /api/* requests. Every request
// is issued with cache: 'no-store' (the console hot-upgrades with the
// server) and failures surface as a redacted, readable ApiError instead of
// an uncaught exception: no stack traces, no tokens, no server internals.

import { parseCapabilityFailure, type CapabilityFailure } from './capabilityFailure'

export class ApiError extends Error {
  readonly status: number
  // The server's additive machine-readable failure phase (#952 contract),
  // when present and well-formed. Never displayed; only compared so a
  // caller can distinguish failure kinds without parsing localized text.
  readonly phase?: string
  // The structured #1082 capability-gate refusal attached only to a 422
  // JSON response matching the documented {error, runners} contract. The
  // UI displays these bounded fields explicitly; other error bodies are
  // still cancelled without being read.
  readonly capability?: CapabilityFailure
  constructor(status: number, message: string, phase?: string, capability?: CapabilityFailure) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.phase = phase
    this.capability = capability
  }
}

const TIMEOUT_MS = 30_000

const FRIENDLY: Record<number, string> = {
  401: '登录状态已失效，请重新认证后再试',
  403: '没有执行此操作的权限',
  404: '请求的资源不存在',
  405: '请求方式不被允许',
  410: '资源已过期',
  500: '服务出现内部错误，请稍后重试',
  502: '服务暂时不可用，请稍后重试',
  503: '服务暂时不可用，请稍后重试',
  504: '服务响应超时，请稍后重试',
}

function friendly(status: number): string {
  // Local readable wording only: the error response body is never read or
  // shown, so nothing from the server (paths, internals, credentials in a
  // non-contractual body) can reach the UI. The server's own {error}
  // contract, if any, is surfaced through server-side logging instead.
  return FRIENDLY[status] ?? `请求失败（${status}）`
}

function timeoutError(): ApiError {
  return new ApiError(0, '请求超时，请检查网络后重试')
}

function networkError(): ApiError {
  return new ApiError(0, '网络异常，请检查网络连接后重试')
}

// Extracts the error response's machine-readable phase synchronously from a
// dedicated header: a short lowercase token, never prose. The header is
// emitted by the server only for the applying-body refusal, whose error
// body must not be awaited (a hanging or interrupted body read must never
// delay an already-known HTTP failure or erase the 409 classification).
// Anything malformed or oversized is ignored so a caller falls back to
// status-based handling. The JSON {phase} body field stays for older or
// non-browser clients.
function headerPhase(res: Response): string | undefined {
  const phase = res.headers.get('X-Error-Phase')
  if (phase && /^[a-z0-9_-]{1,40}$/.test(phase)) return phase
  return undefined
}

// Every request stays bounded even on engines without AbortSignal.timeout
// (old Safari): the helper falls back to AbortController + setTimeout with
// the same duration, so the first request can never hang forever and a
// timeout stays distinguishable from a plain network failure.
async function apiFetch<T>(
  path: string,
  init?: RequestInit,
  timeoutMs = TIMEOUT_MS,
  read: (res: Response) => Promise<T> = readJson<T>,
  capability422 = false,
): Promise<T> {
  const nativeTimeout = typeof AbortSignal.timeout === 'function'
  const ctrl = nativeTimeout ? null : new AbortController()
  const timer = ctrl
    ? setTimeout(() => {
        ctrl.abort(new DOMException('The operation timed out.', 'TimeoutError'))
      }, timeoutMs)
    : null
  try {
    let res: Response
    try {
      res = await fetch(path, {
        ...init,
        cache: 'no-store',
        headers: { Accept: 'application/json', ...init?.headers },
        signal: nativeTimeout ? AbortSignal.timeout(timeoutMs) : ctrl!.signal,
      })
    } catch (err) {
      if (err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
        throw timeoutError()
      }
      throw networkError()
    }
    if (!res.ok) {
      // Error bodies can contain private diagnostics and may never complete:
      // the classification comes from the bounded header synchronously, the
      // wording from the local status map, and the body is cancelled without
      // being awaited. The one exception is the model-bearing writes that
      // run the #1082 capability gate (identity create/update/overlay and
      // the project fallback PUT/DELETE): their 422 publishes the bounded
      // {error, runners} contract, so only those opt-in requests read a
      // bounded JSON body and extract the documented fields. Every other
      // 422 keeps the generic immediate-cancel behaviour.
      const phase = headerPhase(res)
      const capability = capability422 && res.status === 422 ? await readCapabilityFailure(res) : undefined
      if (!capability) void res.body?.cancel().catch(() => {})
      throw new ApiError(res.status, friendly(res.status), phase, capability)
    }
    return await read(res)
  } finally {
    // The fallback timer must not outlive the response body read.
    if (timer !== null) clearTimeout(timer)
  }
}

// The 422 capability body is documented as a tiny {error, runners} object;
// the read is byte-bounded so a broken or oversized stream can neither grow
// the read without end nor hold the error classification hostage: once the
// limit is crossed the stream is cancelled and the local 422 wording wins.
const CAPABILITY_BODY_LIMIT = 64 * 1024

async function readCapabilityFailure(res: Response): Promise<CapabilityFailure | undefined> {
  const ct = res.headers.get('Content-Type') ?? ''
  if (!ct.includes('json')) return undefined
  const body = res.body
  if (!body || typeof body.getReader !== 'function') return undefined
  const reader = body.getReader()
  try {
    const decoder = new TextDecoder()
    let total = 0
    let text = ''
    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      total += value.byteLength
      if (total > CAPABILITY_BODY_LIMIT) {
        // Over limit: stop consuming immediately and cancel the rest of
        // the stream without waiting for further chunks or completion.
        void reader.cancel().catch(() => {})
        return undefined
      }
      text += decoder.decode(value, { stream: true })
    }
    text += decoder.decode()
    return parseCapabilityFailure(JSON.parse(text))
  } catch {
    return undefined
  }
}

async function readJson<T>(res: Response): Promise<T> {
  const ct = res.headers.get('Content-Type') ?? ''
  if (!ct.includes('json')) {
    void res.body?.cancel().catch(() => {})
    throw new ApiError(res.status, '服务返回了无法解析的数据格式')
  }
  try {
    return (await res.json()) as T
  } catch (err) {
    // A timeout that fires while the body is still streaming surfaces from
    // res.json(), not from fetch itself; report it as a timeout, not a
    // parse failure.
    if (err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
      throw timeoutError()
    }
    throw new ApiError(res.status, '服务返回了无法解析的数据内容')
  }
}

export async function apiGet<T>(path: string, init?: RequestInit): Promise<T> {
  return apiFetch<T>(path, init)
}

// The one issue-discussion read every host reuses (待我处理 detail,
// 关联工单待办's original-comment lookup). Nothing copies discussion facts
// onto the Item: each entry reads the authoritative comments when it needs
// them.
export function discussionQuery(project: string, issue: string): string {
  return `/api/issues/discussion?project=${encodeURIComponent(project)}&issue=${encodeURIComponent(issue)}`
}

// Generic JSON write helpers for the management APIs (#1087): PUT replaces
// a resource, DELETE removes one. They reuse apiFetch so the ApiError
// contract (status, phase, friendly wording) stays identical everywhere.
// `capability422` opts a write into the #1082 capability-gate diagnostics:
// only the model-bearing management writes pass true; every other caller
// keeps the generic contract (error body cancelled without being read).
export async function apiPut<T>(path: string, body: unknown, capability422 = false): Promise<T> {
  return apiFetch<T>(path, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body ?? {}),
  }, undefined, undefined, capability422)
}

export async function apiDelete<T>(path: string, capability422 = false): Promise<T> {
  return apiFetch<T>(path, { method: 'DELETE' }, undefined, undefined, capability422)
}

export function apiGetNDJSON(path: string): Promise<Blob> {  return apiFetch(path, { headers: { Accept: 'application/x-ndjson' } }, undefined, async (res) => {
    const type = res.headers.get('Content-Type')?.split(';')[0].trim().toLowerCase()
    if (type !== 'application/x-ndjson') {
      void res.body?.cancel().catch(() => {})
      throw new ApiError(res.status, '服务返回了无法下载的数据格式')
    }
    try {
      return await res.blob()
    } catch (err) {
      if (err instanceof DOMException && (err.name === 'TimeoutError' || err.name === 'AbortError')) {
        throw timeoutError()
      }
      throw networkError()
    }
  })
}

export async function apiPost<T>(
  path: string,
  body?: unknown,
  { timeoutMs, capability422, ...init }: RequestInit & { timeoutMs?: number; capability422?: boolean } = {},
): Promise<T> {
  // The browser supplies the multipart boundary for FormData.
  const data = body instanceof FormData
    ? { body }
    : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body ?? {}) }
  return apiFetch<T>(path, { method: 'POST', ...data, ...init }, timeoutMs, undefined, capability422 ?? false)
}

// The server reads uploads for up to 60s before starting the round.
// Keep the normal network allowance for the response. Older servers do
// not advertise the budget, so use a finite fallback for long discussions.
export function discussionTimeout(roundMs?: number): number {
  return roundMs && roundMs > 0 ? roundMs + 60_000 + TIMEOUT_MS : 15 * 60_000
}

export function apiTalk<T>(payload: Record<string, unknown>, files: File[], roundMs?: number) {
  const timeoutMs = payload.issue ? undefined : discussionTimeout(roundMs)
  const path = '/api/conversations/talk'
  if (!files.length) return apiPost<T>(path, payload, { timeoutMs })
  const form = new FormData()
  form.append('payload', JSON.stringify(payload))
  for (const file of files) form.append('files', file)
  return apiPost<T>(path, form, { timeoutMs })
}
