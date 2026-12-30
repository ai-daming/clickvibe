// apiClient is the single wrapped entry for /api/* requests. Every request
// is issued with cache: 'no-store' (the console hot-upgrades with the
// server) and failures surface as a redacted, readable ApiError instead of
// an uncaught exception: no stack traces, no tokens, no server internals.

import type { ModelCapabilityIssueView } from './types'

export class ApiError extends Error {
  readonly status: number
  // The server's additive machine-readable failure phase (#952 contract),
  // when present and well-formed. Never displayed; only compared so a
  // caller can distinguish failure kinds without parsing localized text.
  readonly phase?: string
  // Issue #1082: bounded, validated detail for the opt-in management write
  // routes only (structured 422 capability diagnostics and invalid-path
  // causes). Default reads still never touch an error body.
  readonly detail?: string
  readonly runnerIssues?: ModelCapabilityIssueView[]
  constructor(
    status: number,
    message: string,
    phase?: string,
    detail?: string,
    runnerIssues?: ModelCapabilityIssueView[],
  ) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.phase = phase
    this.detail = detail
    this.runnerIssues = runnerIssues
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
type ErrorReader = (res: Response, status: number, phase?: string) => Promise<ApiError | null>

async function apiFetch<T>(
  path: string,
  init?: RequestInit,
  timeoutMs = TIMEOUT_MS,
  read: (res: Response) => Promise<T> = readJson<T>,
  errorRead?: ErrorReader,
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
      // being awaited. Only the opt-in management write routes ask for a
      // bounded, validated JSON detail; every other reader keeps this rule.
      const phase = headerPhase(res)
      if (errorRead) {
        let custom: ApiError | null = null
        try {
          custom = await errorRead(res, res.status, phase)
        } catch {
          custom = null
        }
        if (custom) {
          void res.body?.cancel().catch(() => {})
          throw custom
        }
      }
      void res.body?.cancel().catch(() => {})
      throw new ApiError(res.status, friendly(res.status), phase)
    }
    return await read(res)
  } finally {
    // The fallback timer must not outlive the response body read.
    if (timer !== null) clearTimeout(timer)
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

export function apiGetNDJSON(path: string): Promise<Blob> {
  return apiFetch(path, { headers: { Accept: 'application/x-ndjson' } }, undefined, async (res) => {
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
  { timeoutMs, ...init }: RequestInit & { timeoutMs?: number } = {},
): Promise<T> {
  // The browser supplies the multipart boundary for FormData.
  const data = body instanceof FormData
    ? { body }
    : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body ?? {}) }
  return apiFetch<T>(path, { method: 'POST', ...data, ...init }, timeoutMs)
}

// Issue #1082: management writes opt into the server's structured failure
// contract (422 capability diagnostics / invalid-path cause). The body read
// is bounded and validates only the known fields; an oversized or malformed
// body falls back to the local status wording, never raw server text.
function boundedDetail(value: string): string | undefined {
  const clean = value.replace(/[\u0000-\u001f\u007f]+/g, ' ').trim()
  if (!clean) return undefined
  if (clean.length <= 1000) return clean
  return `${clean.slice(0, 400)}…${clean.slice(-595)}`
}

async function readManagementError(
  res: Response,
  status: number,
  phase?: string,
): Promise<ApiError | null> {
  const ct = res.headers.get('Content-Type') ?? ''
  if (!ct.includes('json')) return null
  let timer: ReturnType<typeof setTimeout> | null = null
  const parsed = await Promise.race([
    res.json().catch(() => null),
    new Promise<null>((resolve) => {
      timer = setTimeout(() => {
        void res.body?.cancel().catch(() => {})
        resolve(null)
      }, 3000)
    }),
  ]).finally(() => {
    if (timer !== null) clearTimeout(timer)
  })
  if (typeof parsed !== 'object' || parsed === null || Array.isArray(parsed)) return null
  const raw = parsed as Record<string, unknown>
  const detail =
    typeof raw.error === 'string' ? boundedDetail(raw.error) : undefined
  let runnerIssues: ModelCapabilityIssueView[] | undefined
  if (Array.isArray(raw.runners)) {
    const issues: ModelCapabilityIssueView[] = []
    for (const entry of raw.runners.slice(0, 100)) {
      if (typeof entry !== 'object' || entry === null || Array.isArray(entry)) continue
      const e = entry as Record<string, unknown>
      if (
        typeof e.runner !== 'string' ||
        typeof e.state !== 'string' ||
        typeof e.reason !== 'string'
      ) {
        continue
      }
      const runner = boundedDetail(e.runner)
      const state = boundedDetail(e.state)
      const reason = boundedDetail(e.reason)
      if (!runner || !state || !reason) continue
      issues.push({ runner, state, reason })
    }
    if (issues.length) runnerIssues = issues
  }
  if (!detail && !runnerIssues) return null
  return new ApiError(status, friendly(status), phase, detail, runnerIssues)
}

function apiManagementWrite<T>(
  method: 'PUT' | 'DELETE',
  path: string,
  body?: unknown,
): Promise<T> {
  return apiFetch<T>(
    path,
    {
      method,
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body ?? {}),
    },
    TIMEOUT_MS,
    readJson<T>,
    readManagementError,
  )
}

export function apiPut<T>(path: string, body?: unknown): Promise<T> {
  return apiManagementWrite<T>('PUT', path, body)
}

export function apiDelete<T>(path: string): Promise<T> {
  return apiManagementWrite<T>('DELETE', path)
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
